// Package props loads application configuration into plain Go structs.
//
// A configuration is any struct. Its fields hold default values, YAML files
// and environment variables override them, Derive methods compute further values, and
// Validate methods check the result:
//
//	var cfg Config
//	report, err := props.Load(&cfg, props.File("config.yaml"), props.Env("APP"))
//
// Fields are annotated with the props struct tag:
//
//	required   the user must set the field via file or environment, and
//	           not to an empty string, slice or map, or nil
//	secret     the value is masked in [Report.String] unless empty
//	derived    the user cannot set the field, or anything nested in it: it
//	           keeps its initial value, or the one a Derive method assigns
//	env=NAME   the field reads environment variable NAME, also without [Env]
//	env=-      the field, and everything nested in it, is never read from the
//	           environment, not even a nested env=NAME
//	-          the field is not a configuration property at all
//
// YAML keys match field names case-insensitively, or the name given in a yaml
// tag. With [Env], every field also reads PREFIX_PATH_TO_FIELD, the field path
// upper-cased with an underscore for each nesting level, for example
// APP_SERVICEDISCOVERY_URL. Later files override earlier ones, and
// environment variables override the files.
//
// The configuration struct, and any nested struct, may implement
//
//	Derive(s *props.Setter) error
//
// to compute values from other fields: it assigns fields tagged derived, and
// sets defaults that the user may override with [Setter.Default]. It runs
// after all sources are loaded, as ordinary code from top to bottom. A struct's
// Derive runs before those of the structs nested in it, so a parent does not
// see values derived by a child. Any struct or struct field that implements
//
//	Validate() error
//
// is validated afterwards, including structs in maps and slices. On a struct,
// both methods need a pointer receiver. [Check] ties a problem to one field.
// Errors are reported as [FieldError] with the field path, and name the file
// and line or the environment variable that the offending value came from.
//
// Structs are composed of named fields: embedded fields and yaml inlining are
// rejected, a map of structs holds pointers, as in map[string]*Endpoint, and a
// map or slice holds structs only as its own elements. A struct with an
// UnmarshalYAML method is rejected, unless it implements
// [encoding.TextUnmarshaler] and so is a single value. The names of a struct's
// fields, as given by their yaml tags, must differ in more than case and hold
// no dot, so that a field path names one field.
package props

import (
	"bytes"
	"cmp"
	"encoding"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"maps"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Source tells where a field's value came from.
type Source int

const (
	SourceInitial  Source = iota // the value the struct had before Load
	SourceFile                   // a YAML file
	SourceEnv                    // an environment variable
	SourceDerived                // the field is tagged derived
	SourceComputed               // Setter.Default, as the user did not set the field
)

func (s Source) String() string {
	names := [...]string{"initial", "file", "env", "derived", "computed"}
	if uint(s) < uint(len(names)) {
		return names[s]
	}
	return "unknown"
}

// FieldError reports a problem with one field. Path is the dotted field path
// as shown by [Report.String].
type FieldError struct {
	Path string
	Err  error
}

func (e *FieldError) Error() string { return e.Path + ": " + e.Err.Error() }
func (e *FieldError) Unwrap() error { return e.Err }

func fieldErr(path, format string, args ...any) error {
	return &FieldError{path, fmt.Errorf(format, args...)}
}

// Option configures [Load].
type Option func(*loader)

// File loads values from the YAML file at path. The file must exist, and every
// key in it must name a field. Files are applied in the order given, each
// overriding the values of the files before it, down to individual fields of
// nested structs and map values. Anything but a mapping replaces the earlier
// value. A null deletes a map entry; a field cannot be null.
func File(path string) Option {
	return func(l *loader) { l.files = append(l.files, file{path, false}) }
}

// OptionalFile is like [File], but a file that does not exist is skipped, as
// is an empty path, so that an override given by a flag may be left out. Any
// other problem with the file is still an error.
func OptionalFile(path string) Option {
	return func(l *loader) { l.files = append(l.files, file{path, true}) }
}

// Env loads values from environment variables named PREFIX_PATH_TO_FIELD: the
// field path upper-cased with dots replaced by underscores. Underscores mark
// nesting only, so field names are never split into words. An empty prefix
// uses the bare field path. Two fields reading the same variable is an error.
// Variables that no field reads are ignored. Fields inside maps and slices of
// structs are not read, so that every name follows from the types alone.
func Env(prefix string) Option { return func(l *loader) { l.envPrefix = new(prefix) } }

// Setter sets computed defaults. It is passed to the Derive method of the
// configuration struct, or of any struct nested in it, which assigns fields
// tagged derived directly:
//
//	func (c *Config) Derive(s *props.Setter) error {
//		s.Default(&c.Discovery.URL, "https://"+c.Environment+".example.com")
//		c.Heartbeat = time.Minute
//		if c.DevMode {
//			c.Heartbeat = time.Second
//		}
//		return nil
//	}
//
// Assigning any other field directly would replace what the user set, and the
// report would still name the user's file or variable.
//
// Derive methods run after all sources are loaded, as ordinary code: a line
// sees the values assigned by the lines before it. A struct's Derive runs
// before those of the structs nested in it, which run in field order. An
// error returned fails the load, and no further Derive method runs. Derive is
// not called on a nil pointer, so rules for an optional struct belong on its
// own type.
type Setter struct {
	l  *loader
	ix index
}

// Default sets *ptr to v unless the user set the field via file or
// environment. It expresses a default computed from other fields, and its
// value is reported as [SourceComputed]. A later call replaces an earlier one.
// It panics if ptr does not point to a single value (not a struct or collection
// of structs) inside the configuration, or points into a new struct that a
// Derive method assigned directly. Only the own Derive of a struct in a
// derived field can set defaults in one.
func (s *Setter) Default[T any](ptr *T, v T) {
	e, ok := s.ix.lookup(ptr)
	if !ok {
		panic("props: pointer does not point into the configuration, or points into a struct that Derive assigned directly")
	}
	if holdsStruct(reflect.TypeFor[T]()) {
		panic("props: Setter.Default only sets single values, not structs or collections of structs")
	}
	if src := s.l.states[e.path].source; src == SourceFile || src == SourceEnv {
		return
	}
	*ptr = v
	s.l.record(e.path, SourceComputed, "")
}

// Check returns nil if ok, and otherwise an error about the field that ptr
// points to. Returned from a Validate or Derive method, it is reported under
// the field's own path, followed by the offending value, masked if secret, and
// where that value came from:
//
//	func (d *Database) Validate() error {
//		return errors.Join(
//			props.Check(&d.Port, d.Port > 0, "must be positive"),
//			props.Check(&d.Mode, slices.Contains(modes, d.Mode), "must be one of %v", modes),
//		)
//	}
//
// Outside a struct, as in the Validate method of a list element that is a
// single value, the error is reported under the path of that value.
func Check[T any](ptr *T, ok bool, format string, args ...any) error {
	if ok {
		return nil
	}
	return &checkError{ptr, fmt.Sprintf(format, args...)}
}

type checkError struct {
	ptr any
	msg string
}

func (e *checkError) Error() string { return e.msg }

// Report describes a loaded configuration: where each value came from, and a
// printable form with secrets masked. It is a snapshot taken by [Load], so
// later changes to the configuration do not show in it, and it is safe for
// concurrent use.
type Report struct {
	name   string
	fields []reportField
	paths  index
	states map[string]fieldState // by field path
}

// fieldState is what loading found out about the value at one path. The zero
// value is that of a field nothing has set.
type fieldState struct {
	source    Source
	origin    string // the file and line, or variable, that set it
	envVar    string // the variable it reads, kept only until a variable sets it
	envFailed bool   // its variable, or one under it, could not be parsed
}

type reportField struct {
	path   string
	quoted string // the value as shown by String
	Field
}

// index maps the address of a field to its path.
type index map[ptrKey]indexed

type indexed struct {
	path string
	tags tags
}

// ptrKey includes the type because a struct and its first field share an address.
type ptrKey struct {
	addr uintptr
	typ  reflect.Type
}

func (ix index) add(path string, t tags, v reflect.Value, overwrite bool) {
	put := func(k ptrKey) {
		if _, known := ix[k]; overwrite || !known {
			ix[k] = indexed{path, t}
		}
	}
	if v.CanAddr() {
		put(ptrKey{v.Addr().Pointer(), v.Type()})
	}
	// A struct in a map is not addressable, so the pointer the map holds is
	// the only way to point at it.
	if v.Kind() == reflect.Pointer && !v.IsNil() && isStruct(v.Type()) {
		put(ptrKey{v.Pointer(), v.Type().Elem()})
	}
}

func (ix index) lookup(ptr any) (indexed, bool) {
	v := reflect.ValueOf(ptr)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return indexed{}, false
	}
	e, ok := ix[ptrKey{v.Pointer(), v.Type().Elem()}]
	return e, ok
}

// Field returns the [Field] that ptr points to. For a struct, or a map or slice
// of structs, which [Report.All] lists by its fields, Value is empty. It
// panics if ptr does not point into the loaded configuration.
func (r *Report) Field[T any](ptr *T) Field {
	e, ok := r.paths.lookup(ptr)
	if !ok {
		panic("props: pointer does not point into the loaded configuration")
	}
	f := r.field(e.path, e.tags)
	if i := slices.IndexFunc(r.fields, func(l reportField) bool { return l.path == e.path }); i >= 0 {
		f.Value = r.fields[i].Value
	}
	return f
}

// field returns what is known about the field at path, tagged t, without its
// value. The tag alone makes a field derived, as no source can set it and
// Derive assigns it directly.
func (r *Report) field(path string, t tags) Field {
	if t.derived {
		return Field{Source: SourceDerived, Secret: t.secret}
	}
	s := r.states[path]
	return Field{Source: s.source, Origin: s.origin, Secret: t.secret}
}

// origin describes where the field at path got its value, as shown in the
// report and in errors: "file config.yaml:12", "env APP_PORT" or "initial".
func (r *Report) origin(path string, t tags) string { return r.field(path, t).from() }

// String lists every field with its value, source and origin, one per line,
// in declaration order. Secret values are masked.
func (r *Report) String() string {
	var sb strings.Builder
	sb.WriteString(r.name + " {\n")
	for _, f := range r.fields {
		fmt.Fprintf(&sb, "  %s: %s (%s)\n", f.path, f.quoted, f.from())
	}
	sb.WriteString("}")
	return sb.String()
}

// Field is a field's value and where it came from, as returned by
// [Report.Field] and yielded by [Report.All].
type Field struct {
	// Value is the value as text, masked if secret. Unlike in [Report.String],
	// strings are not quoted, as structured log handlers quote them anyway.
	Value  string
	Source Source
	// Origin is the file and line that set the value, as in "config.yaml:12",
	// or the environment variable. It is empty for initial, derived and
	// computed values.
	Origin string
	// Secret tells whether the field, or one holding it, is tagged secret. It
	// is set for an empty value too, which is not masked.
	Secret bool
}

func (f Field) from() string {
	if f.Origin == "" {
		return f.Source.String()
	}
	return f.Source.String() + " " + f.Origin
}

// All yields the path and [Field] of every field listed by [Report.String],
// in the same order, for a rule over many fields:
//
//	for path, f := range report.All() {
//		if f.Secret && f.Source == props.SourceFile {
//			errs = append(errs, fmt.Errorf("%s must not be set in a file, but is in %s", path, f.Origin))
//		}
//	}
func (r *Report) All() iter.Seq2[string, Field] {
	return func(yield func(string, Field) bool) {
		for _, f := range r.fields {
			if !yield(f.path, f.Field) {
				return
			}
		}
	}
}

// snapshot records the value and source of every field for the report.
func (l *loader) snapshot() error {
	l.name = cmp.Or(l.cfg.Type().Elem().Name(), "config")
	return walk("", l.cfg, tags{}, func(path string, t tags, v reflect.Value) error {
		if path != "" && isLeaf(v) {
			f := l.field(path, t)
			f.Value = format(v, t.secret, false)
			l.fields = append(l.fields, reportField{path, format(v, t.secret, true), f})
		}
		return nil
	})
}

func format(v reflect.Value, secret, quote bool) string {
	// Whether a secret is set is no secret, and is what an operator needs to
	// know; numbers and booleans stay masked, as zero may be a real value.
	if secret && !isEmpty(v) {
		return "********"
	}
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return "<nil>"
		}
		v = v.Elem()
	}
	if v.Kind() == reflect.String && quote {
		return strconv.Quote(v.String())
	}
	if v.Kind() == reflect.String {
		return v.String()
	}
	if !v.CanAddr() { // a map value
		c := reflect.New(v.Type()).Elem()
		c.Set(v)
		v = c
	}
	if x, ok := v.Addr().Interface().(fmt.Stringer); ok {
		return x.String()
	}
	return fmt.Sprint(v.Interface())
}

type loader struct {
	Report
	cfg       reflect.Value
	files     []file
	envPrefix *string
	where     map[*yaml.Node]string // node to its file and line
}

type file struct {
	path     string
	optional bool
}

// Load fills the struct cfg from the given sources, runs its Derive methods
// and validates it. Environment variables override the files, which override
// the initial field values. If Load fails, cfg is left partly loaded.
func Load[T any](cfg *T, opts ...Option) (*Report, error) {
	v := reflect.ValueOf(cfg)
	if v.IsNil() || v.Elem().Kind() != reflect.Struct {
		return nil, fmt.Errorf("props: cfg must be a non-nil pointer to a struct, got %T", cfg)
	}
	if err := unsupportedMethod(v.Type()); err != nil {
		return nil, fmt.Errorf("props: %T: %w", cfg, err)
	}
	l := &loader{cfg: v, where: map[*yaml.Node]string{}}
	l.paths, l.states = index{}, map[string]fieldState{}
	for _, opt := range opts {
		opt(l)
	}
	if err := l.load(); err != nil {
		var errs []error
		for _, e := range split(err) {
			errs = append(errs, fmt.Errorf("props: %w", e))
		}
		return nil, errors.Join(errs...)
	}
	r := l.Report // a copy, as &l.Report would keep the loader and the configuration alive
	return &r, nil
}

// split returns the errors joined in err, at any depth, or err itself, so
// that each can be prefixed and shown on its own line.
func split(err error) []error {
	j, ok := err.(interface{ Unwrap() []error })
	switch {
	case err == nil:
		return nil
	case !ok:
		return []error{err}
	}
	var errs []error
	for _, e := range j.Unwrap() {
		errs = append(errs, split(e)...)
	}
	return errs
}

func (l *loader) load() error {
	// Report every problem with the user's input at once, rather than one
	// per attempt. Missing values are only known once every file was read,
	// and deriving and validating need a complete configuration.
	fileErr := l.loadFiles()
	envErrs, err := l.loadEnv()
	if err != nil {
		// The struct itself is at fault, which the next walk would repeat.
		return errors.Join(fileErr, err)
	}
	errs := append([]error{fileErr}, envErrs...)
	if fileErr == nil {
		errs = append(errs, l.checkRequired())
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if err := l.derive(); err != nil {
		return err
	}
	if err := l.validate(); err != nil {
		return err
	}
	return l.snapshot()
}

// loadFiles merges the files into one YAML tree, later files overriding
// earlier ones, and decodes it into the configuration. It reports the
// problems of every file, each prefixed with the file's path.
func (l *loader) loadFiles() error {
	var merged *yaml.Node
	var errs []error
	for _, f := range l.files {
		root, err := l.readFile(f)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", f.path, err))
		}
		if root != nil {
			merged = merge(merged, root, l.cfg.Type().Elem(), l.where)
		}
	}
	if merged != nil {
		errs = append(errs, l.decode(merged, l.cfg.Elem(), tags{}, ""))
	}
	return errors.Join(errs...)
}

// readFile returns the root node of file f, or nil if the file is empty or
// optional and missing.
func (l *loader) readFile(f file) (*yaml.Node, error) {
	data, err := os.ReadFile(f.path)
	if f.optional && errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		return nil, pe.Err // the path is added by the caller
	}
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc, next yaml.Node
	switch err := dec.Decode(&doc); {
	case errors.Is(err, io.EOF):
		return nil, nil
	case err != nil:
		return nil, err
	}
	// A trailing empty document, as after a final ---, holds nothing to lose.
	for {
		switch err := dec.Decode(&next); {
		case errors.Is(err, io.EOF):
		case err != nil:
			return nil, err
		case len(next.Content) > 0 && !isNull(next.Content[0]):
			return nil, fmt.Errorf("only one YAML document is allowed, found another at line %d", next.Line)
		default:
			continue
		}
		break
	}
	if isNull(doc.Content[0]) {
		return nil, nil
	}
	// decode follows aliases, so first let yaml.v3 reject an anchor that
	// contains itself, or excessive aliasing, which would make it run forever
	// or for minutes with a recursive type. It rejects repeated keys as well.
	var probe any
	if err := doc.Decode(&probe); err != nil {
		return nil, err
	}
	l.locate(doc.Content[0], f.path)
	return doc.Content[0], nil
}

// locate records the file and line of n and of every node under it.
func (l *loader) locate(n *yaml.Node, file string) {
	l.where[n] = file + ":" + strconv.Itoa(n.Line)
	for _, c := range n.Content {
		l.locate(c, file)
	}
}

// merge returns base with the mappings in over merged into it, key by key,
// for a value of type t (nil if unknown). Any other value in over replaces
// the one in base. Keys match as decode matches them, so that a later file
// overrides a field whatever the case of its key; a field that over sets
// twice keeps both keys, for decode to report. The input trees are not
// modified, so nodes shared through anchors stay intact. A merged mapping is
// a new node, located in where at the position of the one from over.
func merge(base, over *yaml.Node, t reflect.Type, where map[*yaml.Node]string) *yaml.Node {
	base, over = resolve(base), resolve(over)
	if base == nil || base.Kind != yaml.MappingNode || over.Kind != yaml.MappingNode {
		return over
	}
	match, elem := keys(t)
	out := *base
	where[&out] = where[over]
	out.Content = slices.Clone(base.Content)
	fromOver := map[int]bool{} // entries of out that over set
	for i := 0; i+1 < len(over.Content); i += 2 {
		key, val := over.Content[i], over.Content[i+1]
		j := -1
		for k := 0; k+1 < len(out.Content) && j < 0; k += 2 {
			if match(out.Content[k].Value) == match(key.Value) {
				j = k
			}
		}
		if j < 0 || fromOver[j] {
			j = len(out.Content)
			out.Content = append(out.Content, key, val)
		} else {
			out.Content[j], out.Content[j+1] = key, merge(out.Content[j+1], val, elem(key.Value), where)
		}
		fromOver[j] = true
	}
	return &out
}

// keys returns how decode matches the mapping keys of a value of type t, and
// the type of the value under a key, nil if unknown.
func keys(t reflect.Type) (match func(string) string, elem func(string) reflect.Type) {
	exact := func(key string) string { return key }
	if t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case t != nil && isStruct(t):
		fields := structFields(t)
		match = func(key string) string {
			if f := fieldByKey(fields, key); f != nil {
				return f.seg
			}
			return key
		}
		return match, func(key string) reflect.Type {
			if f := fieldByKey(fields, key); f != nil {
				return t.Field(f.index).Type
			}
			return nil
		}
	case t != nil && decodesEntries(t):
		return exact, func(string) reflect.Type { return t.Elem() }
	}
	return exact, func(string) reflect.Type { return nil }
}

// decodesEntries reports whether decode sets the entries of map type t itself.
func decodesEntries(t reflect.Type) bool {
	return t.Kind() == reflect.Map && t.Key().Kind() == reflect.String
}

func resolve(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

func isNull(n *yaml.Node) bool {
	n = resolve(n)
	return n.Kind == yaml.ScalarNode && n.ShortTag() == "!!null"
}

// decode sets v, the value at path, from node n. It matches mapping keys to
// struct fields and map entries itself, recording each as set by its file and
// line, and leaves single values to yaml.v3. Mappings merge into what v
// already holds, and anything else replaces it. A null deletes a map entry,
// is an error for a struct field, and leaves a list element zero.
func (l *loader) decode(n *yaml.Node, v reflect.Value, t tags, path string) error {
	n = resolve(n)
	if path != "" {
		l.record(path, SourceFile, l.where[n])
	}
	fail := func(at *yaml.Node, path string, err error) error {
		if path != "" {
			err = &FieldError{path, err}
		}
		return fmt.Errorf("%s: %w", l.where[at], err)
	}
	if isNull(n) {
		v.SetZero()
		return nil
	}
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			v.Set(reflect.New(v.Type().Elem()))
		}
		v = v.Elem()
	}
	var errs []error
	switch vt := v.Type(); {
	case isStruct(vt) && n.Kind == yaml.MappingNode:
		fields := structFields(vt)
		seen := map[string]bool{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			key, val := n.Content[i], n.Content[i+1]
			f := fieldByKey(fields, key.Value)
			switch {
			case key.ShortTag() == mergeTag:
				errs = append(errs, fail(key, join(path, key.Value), errMergeKey))
				continue
			case f == nil:
				errs = append(errs, fail(key, join(path, key.Value), errors.New("unknown key")))
				continue
			case f.err != nil:
				continue // walk reports it; its tags may lack secret
			case f.tags.derived:
				errs = append(errs, fail(key, join(path, f.seg), errDerived))
				continue
			case isNull(val):
				errs = append(errs, fail(val, join(path, f.seg), errors.New("has no value, remove the key or give it one")))
				continue
			case seen[f.seg]:
				// merge keeps one key per field across files, so the same
				// key in another case is a second one in one file.
				errs = append(errs, fail(key, join(path, f.seg), fmt.Errorf("key %q sets a field that is already set in this file", key.Value)))
				continue
			}
			seen[f.seg] = true
			errs = append(errs, l.decode(val, v.Field(f.index), f.tags.inherit(t), join(path, f.seg)))
		}
	case decodesEntries(vt) && n.Kind == yaml.MappingNode:
		if v.IsNil() {
			v.Set(reflect.MakeMap(vt))
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			key, val := n.Content[i], n.Content[i+1]
			p := join(path, key.Value)
			if key.ShortTag() == mergeTag {
				errs = append(errs, fail(key, p, errMergeKey))
				continue
			}
			k := reflect.ValueOf(key.Value).Convert(vt.Key())
			if isNull(val) {
				v.SetMapIndex(k, reflect.Value{})
				continue
			}
			e := reflect.New(vt.Elem()).Elem()
			if old := v.MapIndex(k); old.IsValid() {
				e.Set(old)
			}
			errs = append(errs, l.decode(val, e, t.inheritable(), p))
			v.SetMapIndex(k, e)
		}
	case vt.Kind() == reflect.Slice && n.Kind == yaml.SequenceNode:
		out := reflect.MakeSlice(vt, len(n.Content), len(n.Content))
		for i, c := range n.Content {
			errs = append(errs, l.decode(c, out.Index(i), t.inheritable(), join(path, strconv.Itoa(i))))
		}
		v.Set(out)
	default:
		err := n.Decode(v.Addr().Interface())
		te, typed := errors.AsType[*yaml.TypeError](err)
		switch {
		case err == nil:
		case t.secret:
			errs = append(errs, fail(n, path, concealed(t, vt, err)))
		case typed:
			for _, msg := range te.Errors {
				if _, rest, ok := strings.Cut(msg, ": "); ok && strings.HasPrefix(msg, "line ") {
					msg = rest // the line is part of the position
				}
				errs = append(errs, fail(n, path, errors.New(msg)))
			}
		default:
			errs = append(errs, fail(n, path, err))
		}
	}
	return errors.Join(errs...)
}

const mergeTag = "!!merge"

var (
	errMergeKey = errors.New("YAML merge keys are not supported")
	errDerived  = errors.New("cannot be set, its value is derived")
)

// concealed returns err, from parsing the value of a field of type t, without
// its text if the field is secret, as the text may quote the value.
func concealed(tg tags, t reflect.Type, err error) error {
	if !tg.secret {
		return err
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return fmt.Errorf("cannot parse the secret value as %s", t)
}

// record notes that source set the value at path.
func (l *loader) record(path string, source Source, origin string) {
	l.update(path, func(s *fieldState) { s.source, s.origin = source, origin })
}

func (l *loader) update(path string, change func(*fieldState)) {
	s := l.states[path]
	change(&s)
	l.states[path] = s
}

// forget drops what is recorded about everything under path, and about path
// itself, as the value there is about to be replaced.
func (l *loader) forget(path string) {
	maps.DeleteFunc(l.states, func(p string, _ fieldState) bool { return p == path || strings.HasPrefix(p, path+".") })
}

// structField describes a field of a struct that props walks into.
type structField struct {
	index  int    // for reflect.Value.Field
	seg    string // its name in field paths and, if inFile, its YAML key
	inFile bool   // whether a file can set it
	tags   tags   // its own, incomplete if err is set
	err    error  // a malformed tag, unsupported shape or ambiguous name, which walk reports
}

// structFields returns the fields of struct type t in declaration order,
// without those that are unexported or tagged props:"-". An embedded field is
// always included, for its error.
func structFields(t reflect.Type) []structField {
	var fields []structField
	for sf := range t.Fields() {
		ft, err := parseTags(sf)
		if ft.skip || !sf.IsExported() && !sf.Anonymous {
			continue
		}
		name, opts, _ := strings.Cut(sf.Tag.Get("yaml"), ",")
		f := structField{index: sf.Index[0], seg: name, inFile: sf.IsExported() && name != "-", tags: ft}
		if name == "" || name == "-" {
			f.seg = sf.Name
		}
		f.err = cmp.Or(err, unsupported(sf, opts))
		if strings.Contains(f.seg, ".") {
			f.err = cmp.Or(f.err, errors.New("a name cannot contain a dot, which separates the names in a field path"))
		}
		for i := range fields {
			if other := &fields[i]; strings.EqualFold(other.seg, f.seg) {
				// Both get the error, as either may be the secret one.
				err := fmt.Errorf("fields %s and %s have the same name, ignoring case", t.Field(other.index).Name, sf.Name)
				other.err, f.err = cmp.Or(other.err, err), cmp.Or(f.err, err)
			}
		}
		fields = append(fields, f)
	}
	return fields
}

// fieldByKey returns the field that key names in a file, in any case, or nil
// if there is none.
func fieldByKey(fields []structField, key string) *structField {
	i := slices.IndexFunc(fields, func(f structField) bool { return f.inFile && strings.EqualFold(f.seg, key) })
	if i < 0 {
		return nil
	}
	return &fields[i]
}

func (l *loader) loadEnv() ([]error, error) {
	bound := map[string]string{}       // variable name to the field path reading it
	read := 0                          // number of variables read
	probing := map[reflect.Type]bool{} // struct pointer types being probed, which a recursive type would probe forever
	var errs []error
	var visit func(path string, t tags, v reflect.Value) error
	visit = func(path string, t tags, v reflect.Value) error {
		if t.env != "" && t.env != "-" && !parsable(v.Type()) {
			return fieldErr(path, "cannot read environment variable %s, as %s cannot be parsed from text", t.env, v.Type())
		}
		if t.env != "-" && v.Kind() == reflect.Pointer && v.IsNil() && isStruct(v.Type()) && v.CanSet() {
			if probing[v.Type()] {
				return errSkip
			}
			probing[v.Type()] = true
			defer delete(probing, v.Type())
			// Read the struct's variables into a new value, and keep it only
			// if one of them was set.
			p, before := reflect.New(v.Type().Elem()), read
			if err := walk(path, p, t, visit); err != nil {
				return err
			}
			if read > before {
				v.Set(p) // its source was recorded with the first variable read
			}
			return errSkip
		}
		if m := deref(v); m.IsValid() && (m.Kind() == reflect.Map || m.Kind() == reflect.Slice) && isStruct(m.Type().Elem()) {
			return errSkip
		}
		name := t.env
		if name == "" && l.envPrefix != nil && path != "" && parsable(v.Type()) {
			name = envName(path)
			if *l.envPrefix != "" {
				name = *l.envPrefix + "_" + name
			}
		}
		if name == "" || name == "-" {
			return nil
		}
		if other, ok := bound[name]; ok {
			errs = append(errs, fieldErr(path, "environment variable %s is already read by %s", name, other))
			return nil
		}
		bound[name] = path
		l.update(path, func(s *fieldState) { s.envVar = name })
		s, ok := os.LookupEnv(name)
		if !ok {
			return nil
		}
		if t.derived {
			errs = append(errs, fieldErr(path, "%w (env %s)", errDerived, name))
			return nil
		}
		if err := parse(v, s); err != nil {
			errs = append(errs, fieldErr(path, "environment variable %s: %w", name, concealed(t, v.Type(), err)))
			// The structs holding the field are not missing either.
			for p, ok := path, true; ok; p, _, ok = strings.CutLast(p, ".") {
				l.update(p, func(s *fieldState) { s.envFailed = true })
			}
			return nil
		}
		l.forget(path) // the elements of a list set by a file are gone
		l.record(path, SourceEnv, name)
		// The structs holding the field are set as well, for required and
		// Setter.Default, by the first variable read under them.
		for p, _, ok := strings.CutLast(path, "."); ok; p, _, ok = strings.CutLast(p, ".") {
			if l.states[p].source == SourceInitial {
				l.record(p, SourceEnv, name)
			}
		}
		read++
		return nil
	}
	return errs, walk("", l.cfg, tags{}, visit)
}

func (l *loader) checkRequired() error {
	var errs []error
	err := walk("", l.cfg, tags{}, func(path string, t tags, v reflect.Value) error {
		switch s := l.states[path]; {
		case !t.required || s.envFailed:
		case s.source == SourceInitial && s.envVar != "":
			errs = append(errs, fieldErr(path, "required, set it in a file or environment variable %s", s.envVar))
		case s.source == SourceInitial:
			errs = append(errs, fieldErr(path, "required"))
		case !isEmpty(v):
		default:
			errs = append(errs, fieldErr(path, "required, but empty (%s)", l.origin(path, t)))
		}
		return nil
	})
	return errors.Join(append(errs, err)...)
}

// survey walks the configuration and returns every value in walk order, with
// an index of their addresses.
func (l *loader) survey() (index, []surveyed, error) {
	ix := index{}
	var found []surveyed
	err := walk("", l.cfg, tags{}, func(path string, t tags, v reflect.Value) error {
		ix.add(path, t, v, true)
		found = append(found, surveyed{path, t, v})
		return nil
	})
	return ix, found, err
}

type surveyed struct {
	path string
	tags tags
	v    reflect.Value
}

var (
	validator = reflect.TypeFor[interface{ Validate() error }]()
	deriver   = reflect.TypeFor[interface{ Derive(*Setter) error }]()
)

// method returns the value at s as a T if it implements T, as a pointer so
// that methods with pointer receivers count.
func method[T any](s surveyed) (T, bool) {
	if d := deref(s.v); d.IsValid() && d.CanAddr() {
		m, ok := d.Addr().Interface().(T)
		return m, ok
	}
	var zero T
	return zero, false
}

// derive calls the Derive method of every struct in walk order.
func (l *loader) derive() error {
	ix, found, err := l.survey()
	if err != nil {
		return err
	}
	s := &Setter{l: l, ix: ix}
	for _, f := range found {
		d, ok := method[interface{ Derive(*Setter) error }](f)
		if !ok {
			continue
		}
		if f.tags.derived {
			// A Derive that ran before may have assigned a new struct here.
			// Index its fields without overwriting an already-known shared struct.
			_ = walk(f.path, f.v, f.tags, func(p string, t tags, v reflect.Value) error {
				ix.add(p, t, v, false)
				return nil
			})
		}
		if err := d.Derive(s); err != nil {
			// The error may be about a field of a struct that Derive assigned
			// directly, which only a new index has. A problem with the type of
			// that struct does not matter, as the load fails anyway.
			now, _, _ := l.survey()
			maps.Copy(now, ix)
			return errors.Join(l.problems(now, f, err)...) // later methods may depend on this one
		}
	}
	return nil
}

// validate calls every Validate method in walk order. Its index is taken
// after Derive ran, so it also serves [Report.Field].
func (l *loader) validate() error {
	ix, found, err := l.survey()
	l.paths = ix
	var errs []error
	for _, f := range found {
		val, ok := method[interface{ Validate() error }](f)
		if !ok {
			continue
		}
		errs = append(errs, l.problems(ix, f, val.Validate())...)
	}
	return errors.Join(append(errs, err)...)
}

// problems returns the errors joined in err, as returned by the Validate or
// Derive method of f, each under the path of the field it is about and
// followed by the origin of that field's value.
func (l *loader) problems(ix index, f surveyed, err error) []error {
	var errs []error
	for _, e := range split(err) {
		path := f.path
		if c, ok := errors.AsType[*checkError](e); ok {
			if at, ok := ix.lookup(c.ptr); ok {
				path = at.path
				if v := reflect.ValueOf(c.ptr).Elem(); isLeaf(v) {
					e = fmt.Errorf("%w, got %s", e, format(v, at.tags.secret, true))
				}
				e = fmt.Errorf("%w (%s)", e, l.origin(path, at.tags))
			}
		} else if path != "" && isLeaf(f.v) {
			e = fmt.Errorf("%w (%s)", e, l.origin(path, f.tags))
		}
		if path != "" {
			e = &FieldError{path, e}
		}
		errs = append(errs, e)
	}
	return errs
}

type tags struct {
	required, secret bool
	derived          bool   // the user cannot set it
	skip             bool   // props:"-": not a property, ignored like an unexported field
	env              string // variable name, or "-" for none
}

// inheritable returns the tags a value passes on to its children: secrecy,
// being derived and exclusion from the environment.
func (t tags) inheritable() tags {
	var c tags
	c.secret, c.derived = t.secret, t.derived
	if t.env == "-" {
		c.env = "-"
	}
	return c
}

// inherit combines the field's own tags with those of its parent.
func (t tags) inherit(parent tags) tags {
	p := parent.inheritable()
	t.secret = t.secret || p.secret
	t.derived = t.derived || p.derived
	t.required = t.required && !t.derived // the user could not set it
	if p.env == "-" {
		t.env = "-" // also for a field that names a variable
	}
	return t
}

func parseTags(sf reflect.StructField) (tags, error) {
	var t tags
	for part := range strings.SplitSeq(sf.Tag.Get("props"), ",") {
		part = strings.TrimSpace(part)
		switch name, ok := strings.CutPrefix(part, "env="); {
		case ok && strings.TrimSpace(name) == "":
			return t, errors.New("env= needs a variable name, or - for none")
		case ok:
			t.env = strings.TrimSpace(name)
		case part == "-":
			t.skip = true
		case part == "required":
			t.required = true
		case part == "secret":
			t.secret = true
		case part == "derived":
			t.derived = true
		case part != "":
			return t, fmt.Errorf("unknown props tag %q", part)
		}
	}
	if t.derived && (t.required || t.env != "" && t.env != "-") {
		return t, errors.New("a derived field cannot be required or read a variable, as the user cannot set it")
	}
	return t, nil
}

// unsupported reports a field of a shape that props refuses, as it would need
// rules of its own: methods promoted from an embedded field would run twice,
// a struct held by value in a map cannot be pointed into by a [Setter],
// [Check] or [Report.Field], walk descends into a struct held by a map or
// slice, but not by an array or a map or slice inside one, and
// unsupportedMethod says what is wrong with some methods. Opts are the options
// of the field's yaml tag.
func unsupported(sf reflect.StructField, opts string) error {
	t := sf.Type
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case sf.Anonymous:
		return errors.New("embedded fields are not supported, use a named field")
	case slices.Contains(strings.Split(opts, ","), "inline"):
		return errors.New(`yaml:",inline" is not supported, use a nested struct`)
	case t.Kind() == reflect.Map && t.Elem().Kind() == reflect.Struct && isStruct(t.Elem()):
		return fmt.Errorf("a map of structs must hold pointers, as in %s", reflect.MapOf(t.Key(), reflect.PointerTo(t.Elem())))
	case t.Kind() == reflect.Array && holdsStruct(t.Elem()):
		return errors.New("an array of structs is not supported, use a slice")
	case (t.Kind() == reflect.Map || t.Kind() == reflect.Slice) && !isStruct(t.Elem()) && holdsStruct(t.Elem()):
		return errors.New("a map or slice holds structs only as its own elements, wrap the inner map or slice in a struct")
	case t.Kind() == reflect.Map || t.Kind() == reflect.Slice:
		return unsupportedMethod(t.Elem())
	}
	return unsupportedMethod(t)
}

var yamlUnmarshaler = reflect.TypeFor[yaml.Unmarshaler]()

// unsupportedMethod returns an error if t is, or points to, a struct that props
// walks into but that reads its YAML itself, or whose Validate or Derive gets
// a copy: [Check] could not tell which field it is about, and what Derive
// assigns would be lost.
func unsupportedMethod(t reflect.Type) error {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if !isStruct(t) {
		return nil
	}
	if reflect.PointerTo(t).Implements(yamlUnmarshaler) {
		return errors.New("a struct with UnmarshalYAML is not supported, remove the method, or implement encoding.TextUnmarshaler to load it as a single value")
	}
	byValue := func(m reflect.Type) bool {
		for sf := range t.Fields() {
			if sf.Anonymous && sf.Type.Implements(m) {
				return false // the method may be promoted; walk reports the embedded field, unless it is skipped
			}
		}
		return t.Implements(m)
	}
	switch {
	case byValue(deriver):
		return fmt.Errorf("Derive needs a pointer receiver, as in func (v *%s) Derive(s *props.Setter) error", t.Name())
	case byValue(validator):
		return fmt.Errorf("Validate needs a pointer receiver, as in func (v *%s) Validate() error", t.Name())
	}
	return nil
}

// holdsStruct reports whether t is, points to, or holds at any depth a struct
// that props walks into.
func holdsStruct(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
		return isStruct(t) || holdsStruct(t.Elem())
	}
	return isStruct(t)
}

func join(path, seg string) string {
	if path == "" {
		return seg
	}
	return path + "." + seg
}

// envName converts a field path to an environment variable name. Underscores
// stand for nesting only, so that the name is unambiguous: OtelProperties.Port
// becomes OTELPROPERTIES_PORT.
func envName(path string) string {
	return strings.ToUpper(strings.ReplaceAll(path, ".", "_"))
}

var textUnmarshaler = reflect.TypeFor[encoding.TextUnmarshaler]()

// isStruct reports whether t (or the type it points to) is a struct that props
// walks into, as opposed to a single value parsed from text, such as time.Time.
func isStruct(t reflect.Type) bool {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.Kind() == reflect.Struct && !reflect.PointerTo(t).Implements(textUnmarshaler)
}

// isLeaf reports whether v is shown as a single value rather than walked into.
func isLeaf(v reflect.Value) bool {
	if v = deref(v); !v.IsValid() {
		return true
	}
	switch t := v.Type(); t.Kind() {
	case reflect.Map, reflect.Slice:
		return v.Len() == 0 || !isStruct(t.Elem())
	default:
		return !isStruct(t)
	}
}

// isEmpty reports whether v is nil, has length zero, or is or points to an
// empty string. Such a value does not satisfy props:"required", so that an
// empty environment variable or YAML key cannot pass for a real value.
func isEmpty(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Pointer:
		return v.IsNil() || isEmpty(v.Elem())
	case reflect.Interface:
		return v.IsNil()
	case reflect.String, reflect.Slice, reflect.Map:
		return v.Len() == 0
	}
	return false
}

// deref follows a pointer, returning the zero Value for nil.
func deref(v reflect.Value) reflect.Value {
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return reflect.Value{}
		}
		return v.Elem()
	}
	return v
}

// errSkip is returned by a visit function to keep walk out of the value's children.
var errSkip = errors.New("skip")

// walk visits v and then, depth first and in declaration order, every exported
// field, map value and slice element that is a struct. A secret value's
// children are secret too. A struct that holds itself, which it would visit
// forever, is an error.
func walk(path string, v reflect.Value, t tags, visit func(string, tags, reflect.Value) error) error {
	return walkIn(nil, path, v, t, visit)
}

// walkIn is walk for a value held, at any depth, by the structs in holders.
func walkIn(holders []ptrKey, path string, v reflect.Value, t tags, visit func(string, tags, reflect.Value) error) error {
	if d := deref(v); d.IsValid() && d.CanAddr() && isStruct(d.Type()) {
		k := ptrKey{d.Addr().Pointer(), d.Type()}
		if slices.Contains(holders, k) {
			return &FieldError{path, errors.New(`holds itself, tag the field props:"-"`)}
		}
		holders = append(holders, k)
	}
	if err := visit(path, t, v); err != nil {
		if err == errSkip {
			return nil
		}
		return err
	}
	if v = deref(v); !v.IsValid() {
		return nil
	}
	inherited := t.inheritable()
	switch vt := v.Type(); {
	case isStruct(vt):
		for _, f := range structFields(vt) {
			p := join(path, f.seg)
			if f.err != nil {
				return &FieldError{p, f.err}
			}
			if err := walkIn(holders, p, v.Field(f.index), f.tags.inherit(t), visit); err != nil {
				return err
			}
		}
	case vt.Kind() == reflect.Map && isStruct(vt.Elem()):
		for _, k := range sortedKeys(v) {
			if err := walkIn(holders, join(path, fmt.Sprint(k)), v.MapIndex(k), inherited, visit); err != nil {
				return err
			}
		}
	case vt.Kind() == reflect.Slice && isStruct(vt.Elem()):
		for i := range v.Len() {
			if err := walkIn(holders, join(path, strconv.Itoa(i)), v.Index(i), inherited, visit); err != nil {
				return err
			}
		}
	}
	return nil
}

// sortedKeys returns the keys of map v ordered by their printed form.
func sortedKeys(v reflect.Value) []reflect.Value {
	return slices.SortedFunc(slices.Values(v.MapKeys()), func(a, b reflect.Value) int {
		return cmp.Compare(fmt.Sprint(a), fmt.Sprint(b))
	})
}

var durationType = reflect.TypeFor[time.Duration]()

// parsable reports whether parse can set a value of type t.
func parsable(t reflect.Type) bool {
	if reflect.PointerTo(t).Implements(textUnmarshaler) {
		return true
	}
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice:
		return parsable(t.Elem())
	case reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return true
	}
	return false
}

// parse sets v from its textual form as found in an environment variable.
// Slices are comma separated; empty items are dropped.
func parse(v reflect.Value, s string) error {
	if v.CanAddr() {
		if u, ok := v.Addr().Interface().(encoding.TextUnmarshaler); ok {
			return u.UnmarshalText([]byte(s))
		}
	}
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			v.Set(reflect.New(v.Type().Elem()))
		}
		return parse(v.Elem(), s)
	case reflect.String:
		v.SetString(s)
	case reflect.Bool:
		b, err := strconv.ParseBool(s)
		if err != nil {
			return err
		}
		v.SetBool(b)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if v.Type() == durationType {
			d, err := time.ParseDuration(s)
			if err != nil {
				return err
			}
			v.SetInt(int64(d))
			return nil
		}
		i, err := strconv.ParseInt(s, 0, v.Type().Bits())
		if err != nil {
			return err
		}
		v.SetInt(i)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		u, err := strconv.ParseUint(s, 0, v.Type().Bits())
		if err != nil {
			return err
		}
		v.SetUint(u)
	case reflect.Float32, reflect.Float64:
		f, err := strconv.ParseFloat(s, v.Type().Bits())
		if err != nil {
			return err
		}
		v.SetFloat(f)
	case reflect.Slice:
		var parts []string
		for p := range strings.SplitSeq(s, ",") {
			if p = strings.TrimSpace(p); p != "" {
				parts = append(parts, p)
			}
		}
		out := reflect.MakeSlice(v.Type(), len(parts), len(parts))
		for i, p := range parts {
			if err := parse(out.Index(i), p); err != nil {
				return err
			}
		}
		v.Set(out)
	default:
		return fmt.Errorf("cannot parse %s from text", v.Type())
	}
	return nil
}
