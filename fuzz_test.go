package props

import (
	"bytes"
	"fmt"
	"maps"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

func FuzzParse(f *testing.F) {
	for _, s := range []string{"", "1", "-0x10", "1.5e3", "true", "5m30s", "a, b,,c", "10.0.0.1", "NaN"} {
		f.Add(s)
	}
	types := []reflect.Type{
		reflect.TypeFor[string](), reflect.TypeFor[bool](), reflect.TypeFor[int8](),
		reflect.TypeFor[int](), reflect.TypeFor[uint16](), reflect.TypeFor[float64](),
		reflect.TypeFor[time.Duration](), reflect.TypeFor[*int](), reflect.TypeFor[[]int](),
		reflect.TypeFor[[]string](), reflect.TypeFor[netip.Addr](),
	}
	f.Fuzz(func(t *testing.T, s string) {
		for _, typ := range types {
			v := reflect.New(typ).Elem()
			if parse(v, s) != nil {
				continue
			}
			switch typ.Kind() {
			case reflect.String:
				if v.String() != s {
					t.Errorf("parse(%q) as string = %q", s, v.String())
				}
			case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int64, reflect.Uint16, reflect.Float64:
				printed := fmt.Sprint(v.Interface())
				again := reflect.New(typ).Elem()
				if err := parse(again, printed); err != nil || fmt.Sprint(again.Interface()) != printed {
					t.Errorf("parse(%q) as %s = %s, which does not parse back: %v", s, typ, printed, err)
				}
			}
		}
	})
}

func FuzzMerge(f *testing.F) {
	f.Add("a: 1\nb: {c: 2, d: [1]}", "b: {c: 3, e: 4}\nf: x")
	f.Add("a: {b: 1}", "a: null")
	f.Add("a: &x {b: 1}\nc: *x", "c: {d: 2}")
	f.Fuzz(func(t *testing.T, base, over string) {
		baseNode, baseMap, ok := decodeMapping(base)
		if !ok {
			return
		}
		overNode, overMap, ok := decodeMapping(over)
		if !ok {
			return
		}
		// mergeMaps only knows mappings with string keys, as yaml.v3 decodes
		// any other mapping to a different type.
		if hasOtherKeys(baseMap) || hasOtherKeys(overMap) {
			return
		}
		baseYAML, overYAML := encode(t, baseNode), encode(t, overNode)
		merged := merge(baseNode, overNode, nil, map[*yaml.Node]string{})
		if encode(t, baseNode) != baseYAML || encode(t, overNode) != overYAML {
			t.Fatal("merge modified its inputs")
		}
		var got map[string]any
		if err := merged.Decode(&got); err != nil {
			t.Fatalf("decoding the merged tree: %v", err)
		}
		if want := mergeMaps(baseMap, overMap); !reflect.DeepEqual(got, want) {
			t.Errorf("merge =\n%v\nwant\n%v", got, want)
		}
	})
}

// decodeMapping parses s as a YAML mapping with string keys.
func decodeMapping(s string) (*yaml.Node, map[string]any, bool) {
	var doc yaml.Node
	var m map[string]any
	if yaml.Unmarshal([]byte(s), &doc) != nil || doc.Kind != yaml.DocumentNode || doc.Decode(&m) != nil || m == nil {
		return nil, nil, false
	}
	return doc.Content[0], m, true
}

func encode(t *testing.T, n *yaml.Node) string {
	t.Helper()
	out, err := yaml.Marshal(n)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// mergeMaps is the reference for merge: mappings merge key by key, anything
// else in over replaces the value in base.
func mergeMaps(base, over any) any {
	b, bok := base.(map[string]any)
	o, ook := over.(map[string]any)
	if !bok || !ook {
		return over
	}
	out := map[string]any{}
	maps.Copy(out, b)
	for k, v := range o {
		if bv, ok := out[k]; ok {
			v = mergeMaps(bv, v)
		}
		out[k] = v
	}
	return out
}

type fuzzInner struct {
	Name string
	Port int `yaml:"port_number"`
}

type fuzzConfig struct {
	Name     string
	Inner    fuzzInner
	Ptr      *fuzzInner
	Map      map[string]*fuzzInner
	List     []fuzzInner
	Skipped  string `props:"-"`
	Ignored  string `yaml:"-"`
	Children []fuzzConfig
}

// FuzzDecode checks decode against yaml.v3: a document that yaml.v3 decodes
// with every key known, and that uses nothing the two treat differently, must
// decode to the same value.
func FuzzDecode(f *testing.F) {
	f.Add("name: x\ninner: {name: y, port_number: 1}\nptr: {name: z}\nmap: {a: {name: w}}\nlist: [{name: v}]")
	f.Add("NAME: x\ninner: {Name: y, PORT_NUMBER: 1}")
	f.Add("skipped: x\nignored: y\ninner: {port: 1}")
	f.Add("inner: &a {name: x}\nptr: *a\nmap: {b: *a}")
	f.Add("children: &a [{name: x, children: *a}]")
	f.Add("map: {a: null}\nlist: [null]")
	f.Fuzz(func(t *testing.T, s string) {
		var doc yaml.Node
		var probe any // as in readFile, which rejects these before decode
		if yaml.Unmarshal([]byte(s), &doc) != nil || doc.Kind != yaml.DocumentNode || doc.Decode(&probe) != nil {
			return
		}
		l := &loader{where: map[*yaml.Node]string{}}
		l.states = map[string]fieldState{}
		l.locate(doc.Content[0], "f")
		var got, want fuzzConfig
		if l.decode(doc.Content[0], reflect.ValueOf(&got).Elem(), tags{}, "") != nil {
			return
		}
		// Custom tags, merge keys and nulls are where decode differs on purpose.
		if strings.ContainsAny(s, "!<") || hasNil(probe) {
			return
		}
		dec := yaml.NewDecoder(bytes.NewReader([]byte(s)))
		dec.KnownFields(true)
		if dec.Decode(&want) == nil && !reflect.DeepEqual(got, want) {
			t.Errorf("decode(%q) =\n%+v\nyaml.v3 gives\n%+v", s, got, want)
		}
	})
}

func hasOtherKeys(v any) bool {
	switch v := v.(type) {
	case map[any]any:
		return true
	case map[string]any:
		for _, e := range v {
			if hasOtherKeys(e) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(v, hasOtherKeys)
	}
	return false
}

func hasNil(v any) bool {
	switch v := v.(type) {
	case nil:
		return true
	case map[string]any:
		for _, e := range v {
			if hasNil(e) {
				return true
			}
		}
	case map[any]any:
		for k, e := range v {
			if hasNil(k) || hasNil(e) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(v, hasNil)
	}
	return false
}
