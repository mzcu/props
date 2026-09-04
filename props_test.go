package props_test

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"weak"

	"go.yaml.in/yaml/v3"

	"github.com/mzcu/props"
)

func TestLoad_YAMLKeysMatchCaseInsensitively(t *testing.T) {
	var cfg struct {
		DevMode bool   `yaml:"devMode"`
		Name    string `yaml:"displayName"`
		Nested  struct{ MaxRetries int }
	}
	yaml := "DEVMODE: true\ndisplayname: app\nnested: {maxretries: 3}"
	report, err := props.Load(&cfg, props.File(writeYAML(t, yaml)))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.DevMode || cfg.Name != "app" || cfg.Nested.MaxRetries != 3 {
		t.Errorf("cfg = %+v", cfg)
	}
	if got := report.Field(&cfg.DevMode).Source; got != props.SourceFile {
		t.Errorf("Source(DevMode) = %v, want file for a tagged field", got)
	}
	if !strings.Contains(report.String(), "devMode: true (file ") {
		t.Errorf("String() should use the yaml tag name:\n%s", report)
	}
}

func TestLoad_AmbiguousFieldNamesAreErrors(t *testing.T) {
	type byCase struct {
		Lower int `yaml:"port"`
		Upper int `yaml:"PORT"`
	}
	type secretTwin struct {
		Plain int `yaml:"pin"`
		PIN   int `props:"secret"`
	}
	type envOnly struct {
		A int `yaml:"-"`
		B int `yaml:"A"`
	}
	type dotted struct {
		Flat   int `yaml:"a.b"`
		Nested struct {
			B int `yaml:"b" props:"required"`
		} `yaml:"a"`
	}
	const dot = "a.b: a name cannot contain a dot, which separates the names in a field path"
	for _, tt := range []struct{ name, got, want string }{
		{"case", loadError[byCase](t, "port: 1"), "port: fields Lower and Upper have the same name, ignoring case"},
		{"secret", loadError[secretTwin](t, "pin: hunter2"), "pin: fields Plain and PIN have the same name, ignoring case"},
		{"yaml:-", loadError[envOnly](t, "A: 1"), "A: fields A and B have the same name, ignoring case"},
		{"in a list", loadError[struct{ List []byCase }](t, "list: [{port: 1}]"), "List.0.port: fields Lower and Upper have the same name, ignoring case"},
		{"dot", loadError[dotted](t, "a.b: 1"), dot},
	} {
		if tt.got != "props: "+tt.want {
			t.Errorf("%s: err = %s, want props: %s", tt.name, tt.got, tt.want)
		}
	}
}

// loadError returns the text of the error from loading yaml into a new T.
func loadError[T any](t *testing.T, yaml string) string {
	t.Helper()
	_, err := props.Load(new(T), props.File(writeYAML(t, yaml)))
	return fmt.Sprint(err)
}

func TestLoad_MalformedTagDoesNotExposeASecret(t *testing.T) {
	type door struct {
		PIN int `props:"requird,secret"`
	}
	var cfg door
	_, err := props.Load(&cfg, props.File(writeYAML(t, "pin: hunter2")))
	if want := `props: PIN: unknown props tag "requird"`; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %s", err, want)
	}

	// Only a later walk enters lists.
	var list struct{ Doors []door }
	_, err = props.Load(&list, props.File(writeYAML(t, "doors: [{pin: hunter2}]")))
	if want := `props: Doors.0.PIN: unknown props tag "requird"`; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %s", err, want)
	}
}

func TestLoad_EnvIsOptIn(t *testing.T) {
	t.Setenv("NAME", "from-env")
	t.Setenv("APP_NAME", "from-prefixed-env")
	t.Setenv("POD_IP", "10.0.0.42")

	var cfg struct {
		Name  string
		PodIP string `props:"env=POD_IP"`
	}
	if _, err := props.Load(&cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Name != "" || cfg.PodIP != "10.0.0.42" {
		t.Errorf("without Env only env= tags apply, got %+v", cfg)
	}

	if _, err := props.Load(&cfg, props.Env("APP")); err != nil {
		t.Fatal(err)
	}
	if cfg.Name != "from-prefixed-env" {
		t.Errorf("Name = %q, want the APP_ prefixed value", cfg.Name)
	}

	if _, err := props.Load(&cfg, props.Env("")); err != nil {
		t.Fatal(err)
	}
	if cfg.Name != "from-env" {
		t.Errorf("Name = %q, want the unprefixed value", cfg.Name)
	}
}

func TestLoad_EnvParseError(t *testing.T) {
	t.Setenv("APP_PORT", "http")
	var cfg struct{ Port int }
	_, err := props.Load(&cfg, props.Env("APP"))
	assertFieldError(t, err, "Port", "APP_PORT")
}

type chain struct {
	Base   string
	Middle string `props:"derived"`
	Top    string `props:"derived"`
}

func (c *chain) Derive(s *props.Setter) error {
	s.Default(&c.Base, "ignored")
	s.Default(&c.Base, "base")
	c.Middle = c.Base + "-middle"
	c.Top = c.Middle + "-top"
	return nil
}

func TestLoad_DeriveSeesEarlierLines(t *testing.T) {
	var cfg chain
	if _, err := props.Load(&cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Top != "base-middle-top" {
		t.Errorf("Top = %q, want base-middle-top", cfg.Top)
	}
}

func TestLoad_DerivedFieldsSetByTheUserAreReportedWithOtherProblems(t *testing.T) {
	t.Setenv("APP_TOP", "t")
	file := writeYAML(t, "bsae: b\nmiddle: m\ntop:\nt_op: t")
	_, err := props.Load(&chain{}, props.File(file), props.Env("APP"))
	want := "props: " + file + ":1: bsae: unknown key\n" +
		"props: " + file + ":2: Middle: cannot be set, its value is derived\n" +
		"props: " + file + ":3: Top: cannot be set, its value is derived\n" +
		"props: " + file + ":4: t_op: unknown key\n" +
		"props: Top: cannot be set, its value is derived (env APP_TOP)"
	if err == nil || err.Error() != want {
		t.Errorf("err = %v, want\n%s", err, want)
	}
}

type heartbeat struct {
	DevMode  bool
	Interval time.Duration `props:"derived"`
}

func (h *heartbeat) Derive(*props.Setter) error {
	if h.DevMode {
		h.Interval = time.Second
	}
	return nil
}

func TestLoad_DerivedFieldThatDeriveLeavesAlone(t *testing.T) {
	cfg := heartbeat{Interval: time.Minute}
	report, err := props.Load(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	if f := report.Field(&cfg.Interval); f.Value != "1m0s" || f.Source != props.SourceDerived {
		t.Errorf("Interval = %+v, want the initial value, as derived", f)
	}
	_, err = props.Load(&cfg, props.File(writeYAML(t, "interval: 5s")))
	assertFieldError(t, err, "Interval", "cannot be set, its value is derived")
}

type balancer struct {
	Backends map[string]*backend
	Active   *backend `props:"derived"`
	Spare    *backend `props:"derived"`
	Owner    struct {
		Name string `props:"required"`
	} `props:"derived"`
}

func (b *balancer) Derive(*props.Setter) error {
	b.Active = b.Backends["a"]
	b.Spare = &backend{Host: "spare"}
	b.Owner.Name = "ops"
	return nil
}

func TestLoad_DerivedStruct(t *testing.T) {
	var cfg balancer
	report, err := props.Load(&cfg, props.File(writeYAML(t, "backends: {a: {host: a, port: 9}}")))
	if err != nil {
		t.Fatal(err)
	}
	if want := (backend{"spare", 443}); *cfg.Spare != want {
		t.Errorf("Spare = %+v, want %+v, completed by its own Derive", *cfg.Spare, want)
	}
	// Active is the same struct as the entry, whose port the user set.
	if want := (backend{"a", 9}); *cfg.Active != want {
		t.Errorf("Active = %+v, want %+v", *cfg.Active, want)
	}
	for path, f := range report.All() {
		if want := !strings.HasPrefix(path, "Backends."); (f.Source == props.SourceDerived) != want {
			t.Errorf("%s is %v, want derived: %t", path, f.Source, want)
		}
	}

	t.Setenv("APP_SPARE_PORT", "1")
	_, err = props.Load(&balancer{}, props.Env("APP"))
	assertFieldError(t, err, "Spare.Port", "cannot be set, its value is derived (env APP_SPARE_PORT)")
}

type outer struct {
	Inner inner
}

type inner struct {
	Host string
	Addr string `props:"derived"`
}

func (i *inner) Derive(*props.Setter) error {
	i.Addr = i.Host + ":80"
	return nil
}

func TestLoad_NestedStructDerives(t *testing.T) {
	cfg := outer{Inner: inner{Host: "example.com"}}
	if _, err := props.Load(&cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Inner.Addr != "example.com:80" {
		t.Errorf("Inner.Addr = %q", cfg.Inner.Addr)
	}
}

type backend struct {
	Host string
	Port int
}

func (b *backend) Derive(s *props.Setter) error {
	s.Default(&b.Port, 443)
	return nil
}

type cluster struct {
	Jobs []backend
}

func (c *cluster) Derive(*props.Setter) error {
	c.Jobs = slices.Collect(func(yield func(backend) bool) {
		for _, j := range c.Jobs {
			if j.Host != "off" && !yield(j) {
				return
			}
		}
	})
	return nil
}

func TestLoad_DeriveRebuildingListPreservesUserValues(t *testing.T) {
	var cfg cluster
	file := writeYAML(t, "jobs: [{host: 'off'}, {host: job, port: 9}]")
	if _, err := props.Load(&cfg, props.File(file)); err != nil {
		t.Fatal(err)
	}
	if want := []backend{{"job", 9}}; !slices.Equal(cfg.Jobs, want) {
		t.Errorf("Jobs = %+v, want %+v from the file", cfg.Jobs, want)
	}
}

type structDefault struct {
	Sub  backend
	Ptr  *backend
	List []backend
	Kind string
}

func (d *structDefault) Derive(s *props.Setter) error {
	switch d.Kind {
	case "struct":
		s.Default(&d.Sub, backend{Host: "a"})
	case "ptr":
		s.Default(&d.Ptr, &backend{Host: "a"})
	case "slice":
		s.Default(&d.List, []backend{{Host: "a"}})
	}
	return nil
}

func TestLoad_SetterDefaultPanicsOnStruct(t *testing.T) {
	for _, kind := range []string{"struct", "ptr", "slice"} {
		t.Run(kind, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Errorf("expected Setter.Default to panic for %s", kind)
				}
			}()
			props.Load(&structDefault{Kind: kind})
		})
	}
}

type stray struct{ Name string }

func (*stray) Derive(s *props.Setter) error {
	var elsewhere string
	s.Default(&elsewhere, "")
	return nil
}

func TestLoad_DefaultTargetOutsideConfigPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("expected a panic")
		}
	}()
	props.Load(&stray{})
}

func TestLoad_PointerAndTextFields(t *testing.T) {
	t.Setenv("APP_LIMIT", "7")
	t.Setenv("APP_SINCE", "2024-05-01T00:00:00Z")
	var cfg struct {
		Limit *int
		Since time.Time
		Rate  *float64
	}
	report, err := props.Load(&cfg, props.Env("APP"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Limit == nil || *cfg.Limit != 7 || cfg.Since.Year() != 2024 {
		t.Errorf("cfg = %+v", cfg)
	}
	want := "  Limit: 7 (env APP_LIMIT)\n  Since: 2024-05-01 00:00:00 +0000 UTC (env APP_SINCE)\n  Rate: <nil> (initial)\n"
	if got := report.String(); !strings.Contains(got, want) {
		t.Errorf("String() =\n%s\nwant to contain\n%s", got, want)
	}
}

func TestLoad_Errors(t *testing.T) {
	var notStruct int
	if _, err := props.Load(&notStruct); err == nil {
		t.Error("expected an error for a non-struct")
	}
	var nilCfg *struct{ Name string }
	if _, err := props.Load(nilCfg); err == nil {
		t.Error("expected an error for a nil pointer")
	}

	var badTag struct {
		Name string `props:"requried"`
	}
	_, err := props.Load(&badTag)
	assertFieldError(t, err, "Name", `unknown props tag "requried"`)

	var spaced struct {
		Name string `props:"required, secret"`
	}
	if _, err := props.Load(&spaced); err == nil || err.Error() != "props: Name: required" {
		t.Errorf("err = %v, want the spaced tag understood", err)
	}

	var unnamed struct {
		Name string `props:"env="`
	}
	_, err = props.Load(&unnamed)
	assertFieldError(t, err, "Name", "env= needs a variable name, or - for none")

	var derivedRequired struct {
		Name string `props:"required,derived"`
	}
	_, err = props.Load(&derivedRequired)
	assertFieldError(t, err, "Name", "a derived field cannot be required or read a variable")

	var derivedEnv struct {
		Name string `props:"env=NAME,derived"`
	}
	_, err = props.Load(&derivedEnv)
	assertFieldError(t, err, "Name", "a derived field cannot be required or read a variable")
}

func TestLoad_MultipleErrorsAreJoined(t *testing.T) {
	var cfg struct {
		A string `props:"required"`
		B string `props:"required"`
	}
	_, err := props.Load(&cfg)
	var count int
	for _, e := range []string{"A", "B"} {
		if strings.Contains(err.Error(), e+": required") {
			count++
		}
	}
	if count != 2 {
		t.Errorf("err = %q, want both fields reported", err)
	}
	if _, ok := errors.AsType[*props.FieldError](err); !ok {
		t.Errorf("err = %T, want to unwrap to *props.FieldError", err)
	}
}

func TestLoad_EmptyValueDoesNotSatisfyRequired(t *testing.T) {
	t.Setenv("APP_TOKEN", "")
	var cfg struct {
		Name    string   `props:"required"`
		Token   string   `props:"required"`
		Peers   []string `props:"required"`
		Retries int      `props:"required"`
	}
	file := writeYAML(t, "name: ''\npeers: []\nretries: 0")
	_, err := props.Load(&cfg, props.File(file), props.Env("APP"))
	for _, want := range []string{
		"Name: required, but empty (file " + file + ":1)",
		"Token: required, but empty (env APP_TOKEN)",
		"Peers: required, but empty (file " + file + ":2)",
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to contain %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "Retries") {
		t.Errorf("err = %v, an explicit zero number satisfies required", err)
	}
}

type twoProblems struct{}

func (*twoProblems) Validate() error {
	return errors.Join(errors.New("first"), errors.New("second"))
}

func TestLoad_EveryErrorLineIsPrefixed(t *testing.T) {
	var cfg struct{ P twoProblems }
	_, err := props.Load(&cfg)
	if want := "props: P: first\nprops: P: second"; err == nil || err.Error() != want {
		t.Errorf("err = %q, want %q", err, want)
	}
}

func TestReport_FieldPanicsForForeignPointer(t *testing.T) {
	var cfg struct{ Name string }
	report, err := props.Load(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if recover() == nil {
			t.Error("expected a panic")
		}
	}()
	var other string
	report.Field(&other)
}

type credentials struct{ User, Password string }

func TestReport_SecretMasksNestedValues(t *testing.T) {
	cfg := struct {
		DB     credentials             `props:"secret"`
		Tokens map[string]*credentials `props:"secret"`
		Public credentials
	}{
		DB:     credentials{"root", "hunter2"},
		Tokens: map[string]*credentials{"api": {"svc", "hunter3"}},
		Public: credentials{"guest", "visible"},
	}
	report, err := props.Load(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	got := report.String()
	for _, s := range []string{"hunter2", "hunter3", "root", "svc"} {
		if strings.Contains(got, s) {
			t.Errorf("String() exposes %q:\n%s", s, got)
		}
	}
	if !strings.Contains(got, `Public.Password: "visible"`) {
		t.Errorf("String() should not mask untagged fields:\n%s", got)
	}
}

type endpoint struct {
	Host string
	Addr string `props:"derived"`
}

func (e *endpoint) Derive(*props.Setter) error {
	e.Addr = e.Host + ":443"
	return nil
}

func TestLoad_DeriveAppliesToMapValues(t *testing.T) {
	var cfg struct{ Endpoints map[string]*endpoint }
	report, err := props.Load(&cfg, props.File(writeYAML(t, "endpoints: {api: {host: api.example.com}}")))
	if err != nil {
		t.Fatal(err)
	}
	api := cfg.Endpoints["api"]
	if api.Addr != "api.example.com:443" || report.Field(&api.Addr).Source != props.SourceDerived {
		t.Errorf("Endpoints[api].Addr = %q (%v)", api.Addr, report.Field(&api.Addr).Source)
	}
	if !strings.Contains(report.String(), `Endpoints.api.Addr: "api.example.com:443" (derived)`) {
		t.Errorf("String() =\n%s", report)
	}

	_, err = props.Load(&cfg, props.File(writeYAML(t, "endpoints: {api: {host: h, addr: user}}")))
	assertFieldError(t, err, "Endpoints.api.Addr", "cannot be set, its value is derived")
}

func TestReport_Field(t *testing.T) {
	t.Setenv("TOKEN", "hunter2")
	var cfg struct {
		Name      string
		Token     string `props:"secret,env=TOKEN"`
		Endpoints map[string]*upstream
		Keys      credentials `props:"secret"`
	}
	file := writeYAML(t, "endpoints:\n  api: {url: http://api, token: tok}")
	report, err := props.Load(&cfg, props.File(file))
	if err != nil {
		t.Fatal(err)
	}
	api := cfg.Endpoints["api"]
	for path, tt := range map[string]struct{ got, want props.Field }{
		"Name":                {report.Field(&cfg.Name), props.Field{Source: props.SourceInitial}},
		"Token":               {report.Field(&cfg.Token), props.Field{Value: "********", Source: props.SourceEnv, Origin: "TOKEN", Secret: true}},
		"Endpoints.api":       {report.Field(api), props.Field{Source: props.SourceFile, Origin: file + ":2"}},
		"Endpoints.api.URL":   {report.Field(&api.URL), props.Field{Value: "http://api", Source: props.SourceFile, Origin: file + ":2"}},
		"Endpoints.api.Token": {report.Field(&api.Token), props.Field{Value: "********", Source: props.SourceFile, Origin: file + ":2", Secret: true}},
		"Keys":                {report.Field(&cfg.Keys), props.Field{Source: props.SourceInitial, Secret: true}},
	} {
		if tt.got != tt.want {
			t.Errorf("Field(%s) = %+v, want %+v", path, tt.got, tt.want)
		}
	}
}

func TestLoad_EnvDoesNotReadMapsAndSlicesOfStructs(t *testing.T) {
	t.Setenv("APP_ENDPOINTS_API_HOST", "env.example.com")
	t.Setenv("APP_LIST_0_HOST", "env.example.com")
	var cfg struct {
		Endpoints map[string]*endpoint
		List      []endpoint
	}
	file := writeYAML(t, "endpoints: {api: {host: a}, API: {host: b}}\nlist: [{host: c}]")
	if _, err := props.Load(&cfg, props.File(file), props.Env("APP")); err != nil {
		t.Fatal(err)
	}
	if cfg.Endpoints["api"].Host != "a" || cfg.List[0].Host != "c" {
		t.Errorf("cfg = %+v, want the file values", cfg)
	}
}

func TestLoad_EnvAllocatesNilStructPointer(t *testing.T) {
	var cfg struct {
		TLS   *struct{ CertFile, KeyFile string }
		Proxy *struct{ URL string }
	}
	t.Setenv("APP_TLS_CERTFILE", "tls.crt")
	if _, err := props.Load(&cfg, props.Env("APP")); err != nil {
		t.Fatal(err)
	}
	if cfg.TLS == nil || cfg.TLS.CertFile != "tls.crt" || cfg.Proxy != nil {
		t.Errorf("TLS = %+v, Proxy = %+v, want only TLS allocated", cfg.TLS, cfg.Proxy)
	}
}

type node struct {
	Name string
	Next *node
}

func TestLoad_RecursiveType(t *testing.T) {
	t.Setenv("APP_ROOT_NEXT_NAME", "env")
	var cfg struct{ Root node }
	file := writeYAML(t, "root: {name: a, next: {next: {name: c}}}")
	if _, err := props.Load(&cfg, props.File(file), props.Env("APP")); err != nil {
		t.Fatal(err)
	}
	if cfg.Root.Next.Name != "env" || cfg.Root.Next.Next.Name != "c" {
		t.Errorf("cfg = %+v", cfg)
	}
}

func TestLoad_EnvSkipsTypesItCannotParse(t *testing.T) {
	t.Setenv("APP_LABELS", "a=b")
	var cfg struct {
		Labels map[string]string `props:"required"`
	}
	if _, err := props.Load(&cfg, props.Env("APP")); err == nil || err.Error() != "props: Labels: required" {
		t.Errorf("err = %v, want Labels required without naming a variable", err)
	}

	var tagged struct {
		Labels map[string]string `props:"env=LABELS"`
	}
	_, err := props.Load(&tagged)
	assertFieldError(t, err, "Labels", "cannot read environment variable LABELS, as map[string]string cannot be parsed from text")
}

type database struct{ Host, Name string }

func TestLoad_EnvSetsAStructHeldByValue(t *testing.T) {
	t.Setenv("APP_PRIMARY_HOST", "env")
	var cfg struct {
		Primary  database `props:"required"`
		Fallback database
	}
	report, err := props.Load(&cfg, props.Env("APP"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Primary.Host != "env" {
		t.Errorf("cfg = %+v, want Primary from env", cfg)
	}
	if f := report.Field(&cfg.Primary); f.Source != props.SourceEnv || f.Origin != "APP_PRIMARY_HOST" {
		t.Errorf("Field(Primary) = %+v, want env APP_PRIMARY_HOST", f)
	}
	if got := report.Field(&cfg.Fallback).Source; got != props.SourceInitial {
		t.Errorf("Source(Fallback) = %v, want initial", got)
	}
}

func TestLoad_EnvNamesMarkNestingOnly(t *testing.T) {
	t.Setenv("APP_OTEL_ENDPOINT", "nested")
	t.Setenv("APP_OTELENDPOINT", "flat")
	t.Setenv("APP_HTTPCLIENT_APIKEY", "key")
	var cfg struct {
		OtelEndpoint string
		Otel         struct{ Endpoint string }
		HTTPClient   struct{ APIKey string }
	}
	if _, err := props.Load(&cfg, props.Env("APP")); err != nil {
		t.Fatal(err)
	}
	if cfg.OtelEndpoint != "flat" || cfg.Otel.Endpoint != "nested" || cfg.HTTPClient.APIKey != "key" {
		t.Errorf("cfg = %+v", cfg)
	}
}

func TestLoad_EnvNameCollision(t *testing.T) {
	var cfg struct {
		Otel_Port string
		Otel      struct{ Port string }
	}
	_, err := props.Load(&cfg, props.Env("APP"))
	assertFieldError(t, err, "Otel.Port", "APP_OTEL_PORT is already read by Otel_Port")
}

func TestLoad_EnvOptOut(t *testing.T) {
	t.Setenv("EXTRA", "k=v")
	t.Setenv("INTERNAL_NAME", "x")
	t.Setenv("TOKEN", "x")
	var cfg struct {
		Extra    any `props:"env=-"`
		Internal struct {
			Name  string
			Token string `props:"env=TOKEN"`
		} `props:"env=-"`
	}
	if _, err := props.Load(&cfg, props.Env("")); err != nil {
		t.Fatal(err)
	}
	if cfg.Extra != nil || cfg.Internal.Name != "" || cfg.Internal.Token != "" {
		t.Errorf("cfg = %+v, want nothing read from the environment", cfg)
	}
}

func TestLoad_InputErrorsAreCollected(t *testing.T) {
	t.Setenv("APP_PORT", "http")
	t.Setenv("APP_NAME", "")
	var cfg struct {
		Name    string `props:"required"`
		Port    int    `props:"required"`
		Timeout time.Duration
		Token   string `props:"required"`
		DB      *struct {
			Pool struct{ Size int } `props:"required"`
		} `props:"required"`
	}
	t.Setenv("APP_TIMEOUT", "5")
	t.Setenv("APP_DB_POOL_SIZE", "many")
	_, err := props.Load(&cfg, props.Env("APP"))
	want := "props: Port: environment variable APP_PORT: strconv.ParseInt: parsing \"http\": invalid syntax\n" +
		"props: Timeout: environment variable APP_TIMEOUT: time: missing unit in duration \"5\"\n" +
		"props: DB.Pool.Size: environment variable APP_DB_POOL_SIZE: strconv.ParseInt: parsing \"many\": invalid syntax\n" +
		"props: Name: required, but empty (env APP_NAME)\n" +
		"props: Token: required, set it in a file or environment variable APP_TOKEN"
	if err == nil || err.Error() != want {
		t.Errorf("err = %v, want\n%s", err, want)
	}
}

func TestLoad_FileProblemsAreCollected(t *testing.T) {
	t.Setenv("APP_PORT", "x")
	var cfg struct {
		Name    string `props:"required"`
		Port    int
		Timeout time.Duration
	}
	a := writeYAML(t, "nmae: x\nprot: 1\ntime_out: 1s")
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	b := writeYAML(t, "timeout: 5\nport: http\nPORT: 1")
	_, err := props.Load(&cfg, props.File(a), props.File(missing), props.File(b), props.Env("APP"))
	want := "props: " + missing + ": no such file or directory\n" +
		"props: " + a + ":1: nmae: unknown key\n" +
		"props: " + a + ":2: prot: unknown key\n" +
		"props: " + a + ":3: time_out: unknown key\n" +
		"props: " + b + ":1: Timeout: cannot unmarshal !!int `5` into time.Duration\n" +
		"props: " + b + ":2: Port: cannot unmarshal !!str `http` into int\n" +
		"props: " + b + ":3: Port: key \"PORT\" sets a field that is already set in this file\n" +
		"props: Port: environment variable APP_PORT: strconv.ParseInt: parsing \"x\": invalid syntax"
	if err == nil || err.Error() != want {
		t.Errorf("err = %v, want\n%s", err, want)
	}
}

func TestLoad_SecondYAMLDocumentIsAnError(t *testing.T) {
	var cfg struct{ A, B int }
	file := writeYAML(t, "a: 1\n---\nb: 2")
	_, err := props.Load(&cfg, props.File(file))
	if want := "props: " + file + ": only one YAML document is allowed, found another at line 2"; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %s", err, want)
	}

	if _, err := props.Load(&cfg, props.File(writeYAML(t, "a: 1\n---\n# end\n"))); err != nil {
		t.Errorf("err = %v, want a trailing empty document ignored", err)
	}
}

func TestLoad_MergeKeysAreAnError(t *testing.T) {
	var cfg struct {
		Server, Admin struct{ Port int }
		Endpoints     map[string]*endpoint
	}
	file := writeYAML(t, "server: &s {port: 1}\nadmin: {<<: *s}\nendpoints: {<<: {api: {host: h}}}")
	_, err := props.Load(&cfg, props.File(file))
	want := "props: " + file + ":2: Admin.<<: YAML merge keys are not supported\n" +
		"props: " + file + ":3: Endpoints.<<: YAML merge keys are not supported"
	if err == nil || err.Error() != want {
		t.Errorf("err = %v, want\n%s", err, want)
	}
}

type tree struct{ Children []tree }

func TestLoad_SelfReferencingAnchorIsAnError(t *testing.T) {
	var cfg tree
	_, err := props.Load(&cfg, props.File(writeYAML(t, "children: &a [{children: *a}]")))
	if err == nil || !strings.Contains(err.Error(), "contains itself") {
		t.Errorf("err = %v", err)
	}
}

func TestLoad_UnreadEnvIsIgnored(t *testing.T) {
	t.Setenv("APP_NAEM", "typo")
	t.Setenv("APP_PASSWORD", "x")
	t.Setenv("APP_INTERNAL_NAME", "x")
	t.Setenv("APP_ENDPOINTS_API_HOST", "x")
	var cfg struct {
		Name      string
		Password  string                `props:"env=DB_PASSWORD"`
		Internal  struct{ Name string } `props:"env=-"`
		Endpoints map[string]*endpoint
	}
	if _, err := props.Load(&cfg, props.Env("APP")); err != nil {
		t.Fatal(err)
	}
	if cfg.Name != "" || cfg.Password != "" || cfg.Internal.Name != "" || cfg.Endpoints != nil {
		t.Errorf("cfg = %+v, want nothing read", cfg)
	}
}

func TestLoad_OptionalFile(t *testing.T) {
	t.Setenv("APP_NAME", "from-env")
	var cfg struct{ Name string }
	dir := t.TempDir()
	if _, err := props.Load(&cfg, props.OptionalFile(filepath.Join(dir, "missing.yaml")), props.Env("APP")); err != nil {
		t.Fatal(err)
	}
	if cfg.Name != "from-env" {
		t.Errorf("Name = %q, want the env value after skipping a missing file", cfg.Name)
	}
	if _, err := props.Load(&cfg, props.OptionalFile(writeYAML(t, "name: from-file"))); err != nil || cfg.Name != "from-file" {
		t.Errorf("Name = %q, err = %v, want the file to be loaded when present", cfg.Name, err)
	}
	if _, err := props.Load(&cfg, props.OptionalFile("")); err != nil {
		t.Errorf("err = %v, want an empty path skipped", err)
	}
	if _, err := props.Load(&cfg, props.OptionalFile(dir)); err == nil {
		t.Error("expected an error for a directory")
	}
}

func TestLoad_FilesLayerInOrder(t *testing.T) {
	var cfg struct {
		Name      string
		Port      int
		Endpoints map[string]*struct{ URL, Token string }
	}
	base := writeYAML(t, "name: base\nport: 80\nendpoints: {api: {url: http://api}}")
	over := writeYAML(t, "port: 8080\nendpoints: {api: {token: t}}")
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	report, err := props.Load(&cfg, props.File(base), props.OptionalFile(over), props.OptionalFile(missing))
	if err != nil {
		t.Fatal(err)
	}
	if api := cfg.Endpoints["api"]; cfg.Name != "base" || cfg.Port != 8080 || api.URL != "http://api" || api.Token != "t" {
		t.Errorf("cfg = %+v", cfg)
	}
	var origins []string
	for path, f := range report.All() {
		origins = append(origins, path+" "+f.Origin)
	}
	want := []string{"Name " + base + ":1", "Port " + over + ":1", "Endpoints.api.URL " + base + ":3", "Endpoints.api.Token " + over + ":2"}
	if !slices.Equal(origins, want) {
		t.Errorf("origins = %q, want %q", origins, want)
	}
}

func TestLoad_LayeredKeysInAnyCaseSetOneField(t *testing.T) {
	var cfg struct {
		Port  int
		Token string
	}
	last := writeYAML(t, "port: 3")
	report, err := props.Load(&cfg,
		props.File(writeYAML(t, "port: bad\ntoken: first")),
		props.File(writeYAML(t, "PORT: 2\nTOKEN: literal")),
		props.File(last))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != 3 || cfg.Token != "literal" {
		t.Errorf("cfg = %+v, want the last file's value of each field", cfg)
	}
	if !strings.Contains(report.String(), "Port: 3 (file "+last+":1)") {
		t.Errorf("String() =\n%s", report)
	}

	over := writeYAML(t, "port: 2\nPORT: 3")
	_, err = props.Load(&cfg, props.File(writeYAML(t, "port: 1")), props.File(over))
	if want := "props: " + over + ":2: Port: key \"PORT\" sets a field that is already set in this file"; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %s", err, want)
	}
}

func TestLoad_NullDeletesAMapEntry(t *testing.T) {
	var cfg struct {
		Endpoints map[string]*struct{ URL string }
	}
	base := writeYAML(t, "endpoints: {api: {url: http://api}, auth: {url: http://auth}}")
	over := writeYAML(t, "endpoints: {api: null}")
	if _, err := props.Load(&cfg, props.File(base), props.File(over)); err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Endpoints["api"]; ok || len(cfg.Endpoints) != 1 {
		t.Errorf("Endpoints = %+v, want api deleted", cfg.Endpoints)
	}
}

type site struct{ Timeout time.Duration }

func (e *site) Derive(s *props.Setter) error {
	s.Default(&e.Timeout, 2*time.Second)
	return nil
}

func TestLoad_MapEntryIsUnaffectedByOneWhoseKeyIsItsPrefix(t *testing.T) {
	var cfg struct{ Sites map[string]*site }
	base := writeYAML(t, "sites: {example.com.au: {timeout: 9s}, example.com: {timeout: 1s}}")
	over := writeYAML(t, "sites: {example.com: null}")
	if _, err := props.Load(&cfg, props.File(base), props.File(over)); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Sites["example.com.au"].Timeout; got != 9*time.Second {
		t.Errorf("Timeout = %v, want 9s from the file", got)
	}
}

func TestLoad_NullFieldIsAnError(t *testing.T) {
	var cfg struct {
		Name   string
		Server struct{ Port int }
	}
	base := writeYAML(t, "name: base")
	over := writeYAML(t, "name:\nserver: null")
	_, err := props.Load(&cfg, props.File(base), props.File(over))
	want := "props: " + over + ":1: Name: has no value, remove the key or give it one\n" +
		"props: " + over + ":2: Server: has no value, remove the key or give it one"
	if err == nil || err.Error() != want {
		t.Errorf("err = %v, want\n%s", err, want)
	}
}

type common struct{ Timeout time.Duration }

func TestLoad_UnsupportedShapes(t *testing.T) {
	var embedded struct{ common }
	_, err := props.Load(&embedded)
	assertFieldError(t, err, "common", "embedded fields are not supported")

	var inlined struct {
		Common common `yaml:",inline"`
	}
	_, err = props.Load(&inlined)
	assertFieldError(t, err, "Common", "inline\" is not supported")

	var byValue struct{ Endpoints map[string]endpoint }
	_, err = props.Load(&byValue)
	if want := "props: Endpoints: a map of structs must hold pointers, as in map[string]*props_test.endpoint"; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %s", err, want)
	}

	var grouped struct{ Groups map[string][]*endpoint }
	_, err = props.Load(&grouped)
	assertFieldError(t, err, "Groups", "a map or slice holds structs only as its own elements")

	var grid struct{ Grid [][]endpoint }
	_, err = props.Load(&grid)
	assertFieldError(t, err, "Grid", "a map or slice holds structs only as its own elements")

	var pair struct{ Pair [2]endpoint }
	_, err = props.Load(&pair)
	assertFieldError(t, err, "Pair", "an array of structs is not supported, use a slice")
}

type ownYAML struct{ Host string }

func (*ownYAML) UnmarshalYAML(*yaml.Node) error { return nil }

type ownYAMLAndText struct{ ownYAML }

func (*ownYAMLAndText) UnmarshalText([]byte) error { return nil }

func TestLoad_StructWithUnmarshalYAMLIsAnError(t *testing.T) {
	const msg = "a struct with UnmarshalYAML is not supported"
	_, err := props.Load(&struct{ Field ownYAML }{})
	assertFieldError(t, err, "Field", msg)
	_, err = props.Load(&struct{ Field *ownYAML }{})
	assertFieldError(t, err, "Field", msg)
	_, err = props.Load(&struct{ Field []ownYAML }{})
	assertFieldError(t, err, "Field", msg)
	_, err = props.Load(&struct{ Field map[string]*ownYAML }{})
	assertFieldError(t, err, "Field", msg)
	_, err = props.Load(&ownYAML{})
	assertFieldError(t, err, "", msg)

	if _, err = props.Load(&struct{ Field ownYAMLAndText }{}); err != nil {
		t.Errorf("err = %v, want none for a struct that is a single value", err)
	}
}

type valueValidate struct{ Port int }

func (valueValidate) Validate() error { return nil }

type valueDerive struct{ Port int }

func (valueDerive) Derive(*props.Setter) error { return nil }

type valueText struct{ text string }

func (valueText) Validate() error               { return nil }
func (v *valueText) UnmarshalText([]byte) error { return nil }

type promoted struct{ valueValidate }

type skippedEmbed struct {
	common `props:"-"`
	Port   int
}

func (skippedEmbed) Derive(*props.Setter) error { return nil }

type skippedPromoted struct {
	valueValidate `props:"-"`
}

type skippedOther struct {
	valueValidate `props:"-"`
}

func (skippedOther) Derive(*props.Setter) error { return nil }

func TestLoad_ValueReceiverOnAStructIsAnError(t *testing.T) {
	const validate = "Validate needs a pointer receiver, as in func (v *valueValidate) Validate"
	_, err := props.Load(&struct{ Field valueValidate }{})
	assertFieldError(t, err, "Field", validate)
	_, err = props.Load(&struct{ Field *valueValidate }{})
	assertFieldError(t, err, "Field", validate)
	_, err = props.Load(&struct{ Field []valueValidate }{})
	assertFieldError(t, err, "Field", validate)
	_, err = props.Load(&struct{ Field map[string]*valueValidate }{})
	assertFieldError(t, err, "Field", validate)
	_, err = props.Load(&valueValidate{})
	assertFieldError(t, err, "", validate)
	_, err = props.Load(&struct{ Field valueDerive }{})
	assertFieldError(t, err, "Field", "Derive needs a pointer receiver, as in func (v *valueDerive) Derive")

	if _, err = props.Load(&struct{ Field valueText }{}); err != nil {
		t.Errorf("err = %v, want none for a struct that is a single value", err)
	}
	_, err = props.Load(&promoted{})
	assertFieldError(t, err, "valueValidate", "embedded fields are not supported")
	_, err = props.Load(&struct{ Field skippedEmbed }{})
	assertFieldError(t, err, "Field", "Derive needs a pointer receiver")
	_, err = props.Load(&struct{ Field skippedOther }{})
	assertFieldError(t, err, "Field", "Derive needs a pointer receiver")
	if _, err = props.Load(&struct{ Field skippedPromoted }{}); err != nil {
		t.Errorf("err = %v, want none for a method promoted from a skipped field", err)
	}
}

type upstream struct {
	URL   string
	Token string `props:"secret"`
}

type redactedURL struct{ *url.URL }

func (u *redactedURL) UnmarshalText(text []byte) error {
	if len(text) == 0 {
		return errors.New("empty URL")
	}
	parsed, err := url.Parse(string(text))
	if err != nil {
		return errors.New("invalid URL")
	}
	u.URL = parsed
	return nil
}

func (u redactedURL) String() string {
	if u.URL == nil {
		return ""
	}
	return u.URL.Redacted()
}

func TestReport_CustomRedactedTextUnmarshaler(t *testing.T) {
	t.Setenv("APP_ENV", "https://u:pw-env@env.example.com")
	var cfg struct {
		Env    redactedURL
		List   []redactedURL
		ByName map[string]redactedURL
	}
	file := writeYAML(t, "list: ['redis://:pw1@a']\nbyName: {b: 'redis://:pw2@b'}")
	report, err := props.Load(&cfg, props.File(file), props.Env("APP"))
	if err != nil {
		t.Fatal(err)
	}
	got := report.String()
	for _, want := range []string{
		"Env: https://u:xxxxx@env.example.com (env APP_ENV)",
		"List: [redis://:xxxxx@a] (",
		"ByName: map[b:redis://:xxxxx@b] (",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("String() =\n%s\nwant to contain %s", got, want)
		}
	}
	for _, secret := range []string{"pw-env", "pw1", "pw2"} {
		if strings.Contains(got, secret) {
			t.Errorf("String() exposes %q:\n%s", secret, got)
		}
	}
}

func TestLoad_ParseErrorsDoNotShowSecrets(t *testing.T) {
	t.Setenv("APP_PIN", "pw-env")
	var cfg struct {
		Pin      int `props:"secret"`
		FromFile int `props:"secret"`
	}
	file := writeYAML(t, "fromFile: pw-file")
	_, err := props.Load(&cfg, props.File(file), props.Env("APP"))
	want := "props: " + file + ":1: FromFile: cannot parse the secret value as int\n" +
		"props: Pin: environment variable APP_PIN: cannot parse the secret value as int"
	if err == nil || err.Error() != want {
		t.Errorf("err = %v, want\n%s", err, want)
	}
}

type color string

func (c color) Validate() error {
	if c != "red" && c != "blue" {
		return errors.New("must be red or blue")
	}
	return nil
}

type limits struct {
	Port   int
	Token  string `props:"secret"`
	Shards map[string]*shard
}

type shard struct{ Weight int }

func (s *shard) Validate() error {
	return props.Check(&s.Weight, s.Weight > 0, "must be positive")
}

func (l *limits) Validate() error {
	return errors.Join(
		props.Check(&l.Port, l.Port < 1024, "must be below %d", 1024),
		props.Check(&l.Token, len(l.Token) >= 8, "must have at least 8 characters"),
		props.Check(&l.Shards, len(l.Shards) > 0, "must not be empty"),
	)
}

func TestLoad_CheckNamesFieldValueAndOrigin(t *testing.T) {
	t.Setenv("APP_LIMITS_TOKEN", "short")
	var cfg struct {
		Limits  limits
		Sharded map[string]*limits
	}
	file := writeYAML(t, "limits: {port: 8080}\nsharded:\n  a:\n    token: long-enough\n    shards: {s: {weight: 0}}")
	_, err := props.Load(&cfg, props.File(file), props.Env("APP"))
	want := "props: Limits.Port: must be below 1024, got 8080 (file " + file + ":1)\n" +
		"props: Limits.Token: must have at least 8 characters, got ******** (env APP_LIMITS_TOKEN)\n" +
		"props: Limits.Shards: must not be empty, got map[] (initial)\n" +
		"props: Sharded.a.Shards.s.Weight: must be positive, got 0 (file " + file + ":5)"
	if err == nil || err.Error() != want {
		t.Errorf("err = %v, want\n%s", err, want)
	}
}

func TestLoad_SkippedField(t *testing.T) {
	t.Setenv("RUNTIME", "from-env")
	var cfg struct {
		Name    string
		Runtime string `props:"-"`
	}
	report, err := props.Load(&cfg, props.File(writeYAML(t, "name: x")), props.Env(""))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Runtime != "" || strings.Contains(report.String(), "Runtime") {
		t.Errorf("a skipped field was loaded or reported: cfg = %+v\n%s", cfg, report)
	}
	_, err = props.Load(&cfg, props.File(writeYAML(t, "runtime: x")))
	assertFieldError(t, err, "runtime", "unknown key")
}

func TestLoad_FieldWithoutYAMLKeyIsSetByEnvOnly(t *testing.T) {
	t.Setenv("APP_TOKEN", "from-env")
	var cfg struct {
		Token string `yaml:"-"`
	}
	if _, err := props.Load(&cfg, props.Env("APP")); err != nil || cfg.Token != "from-env" {
		t.Errorf("Token = %q, err = %v, want the env value", cfg.Token, err)
	}
	_, err := props.Load(&cfg, props.File(writeYAML(t, "token: x")))
	assertFieldError(t, err, "token", "unknown key")
}

type printable struct{ Host, Password string }

func (p printable) MarshalText() ([]byte, error) { return []byte(p.Host), nil }

func TestLoad_MarshalerOnlyStructIsLoadedByField(t *testing.T) {
	t.Setenv("APP_DB_HOST", "h")
	var cfg struct{ DB printable }
	if _, err := props.Load(&cfg, props.File(writeYAML(t, "db: {Password: p}")), props.Env("APP")); err != nil {
		t.Fatal(err)
	}
	if cfg.DB != (printable{"h", "p"}) {
		t.Errorf("DB = %+v", cfg.DB)
	}
}

type listener struct {
	Host string
	Port int
	URL  string `props:"derived"`
	Next seen
}

type seen struct {
	Seen bool `props:"derived"`
}

func (n *seen) Derive(*props.Setter) error {
	n.Seen = true
	return nil
}

func (l *listener) Derive(*props.Setter) error {
	u, err := url.Parse("http://" + l.Host + ":" + strconv.Itoa(l.Port))
	if err != nil {
		return err
	}
	l.URL = u.String()
	return nil
}

func TestReport_All(t *testing.T) {
	cfg := struct {
		Name     string
		Password string `props:"secret"`
		Port     int
	}{Name: "x", Password: "hunter2"}
	report, err := props.Load(&cfg, props.File(writeYAML(t, "port: 80")))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for path, f := range report.All() {
		got = append(got, fmt.Sprintf("%s=%s/%v/%s/%t", path, f.Value, f.Source, f.Origin, f.Secret))
		if path == "Password" {
			break
		}
	}
	if want := []string{"Name=x/initial//false", "Password=********/initial//true"}; !slices.Equal(got, want) {
		t.Errorf("All() = %q, want %q", got, want)
	}
}

func TestReport_IsASnapshot(t *testing.T) {
	cfg := struct{ Name string }{"loaded"}
	report, err := props.Load(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Name = "changed"
	if got := report.String(); strings.Contains(got, "changed") {
		t.Errorf("String() =\n%s, want the loaded value", got)
	}
}

func TestReport_DoesNotKeepTheConfigurationAlive(t *testing.T) {
	cfg := &struct{ Name string }{"loaded"}
	gone := weak.Make(cfg)
	report, err := props.Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	if gone.Value() != nil {
		t.Error("the configuration is still reachable from the report")
	}
	runtime.KeepAlive(report)
}

type signing struct{ KeyFile string }

func (g *signing) Derive(*props.Setter) error {
	return props.Check(&g.KeyFile, false, "cannot be read")
}

func TestLoad_CheckFromDeriveNamesField(t *testing.T) {
	var cfg struct{ JWT signing }
	file := writeYAML(t, "jwt: {keyFile: /bad}")
	_, err := props.Load(&cfg, props.File(file))
	if want := "props: JWT.KeyFile: cannot be read, got \"/bad\" (file " + file + ":1)"; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %s", err, want)
	}
}

type derivedValues struct {
	Color color  `props:"derived"`
	Shard *shard `props:"derived"`
	Early bool
}

func (d *derivedValues) Derive(*props.Setter) error {
	d.Color = "green"
	d.Shard = &shard{Weight: -1}
	if d.Early {
		return props.Check(&d.Shard.Weight, false, "is wrong")
	}
	return nil
}

func TestLoad_ProblemsWithDerivedValuesSaySo(t *testing.T) {
	_, err := props.Load(&derivedValues{})
	want := "props: Color: must be red or blue (derived)\n" +
		"props: Shard.Weight: must be positive, got -1 (derived)"
	if err == nil || err.Error() != want {
		t.Errorf("err = %v, want\n%s", err, want)
	}
	_, err = props.Load(&derivedValues{Early: true})
	if want := "props: Shard.Weight: is wrong, got -1 (derived)"; err == nil || err.Error() != want {
		t.Errorf("from Derive: err = %v, want %s", err, want)
	}
}

type linked struct {
	Fallback string
	Next     *linked `props:"derived"`
}

type links struct {
	Links  map[string]*linked
	Refuse bool
}

func (c *links) Derive(*props.Setter) error {
	for _, l := range c.Links {
		l.Next = c.Links[l.Fallback]
	}
	if c.Refuse {
		return errors.New("fallback cycle")
	}
	return nil
}

func TestLoad_StructThatHoldsItselfIsAnError(t *testing.T) {
	file := writeYAML(t, "links: {a: {fallback: b}, b: {fallback: a}}")
	_, err := props.Load(&links{}, props.File(file))
	assertFieldError(t, err, "Links.a.Next.Next", `holds itself, tag the field props:"-"`)

	_, err = props.Load(&links{Refuse: true}, props.File(file))
	if want := "props: fallback cycle"; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %s", err, want)
	}

	self := tree{Children: make([]tree, 1)}
	self.Children[0].Children = self.Children
	_, err = props.Load(&self)
	assertFieldError(t, err, "Children.0.Children.0", "holds itself")
}

type queue struct{ Jobs []backend }

func (q *queue) Derive(*props.Setter) error {
	q.Jobs = q.Jobs[1:]
	return props.Check(&q.Jobs[0].Port, false, "is wrong")
}

func TestLoad_CheckFromDeriveNamesTheLineOfAMovedElement(t *testing.T) {
	file := writeYAML(t, "jobs:\n- {port: 1}\n- {port: 2}")
	_, err := props.Load(&queue{}, props.File(file))
	if want := "props: Jobs.1.Port: is wrong, got 2 (file " + file + ":3)"; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %s", err, want)
	}
}

func TestLoad_DeriveError(t *testing.T) {
	var cfg struct{ Listener listener }
	cfg.Listener.Host = "bad host"
	_, err := props.Load(&cfg)
	assertFieldError(t, err, "Listener", "invalid character")
	if cfg.Listener.Next.Seen {
		t.Error("Derive methods after a failing one should not run")
	}
}
