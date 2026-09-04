# props

Configuration for a backend service that reads it once, at startup.

props fills a plain Go struct from YAML files and environment variables, computes
derived values, and validates the result. Then one of two things happens:

- the service refuses to start, with every problem listed and each pointing at the file
  and line, or the environment variable, to fix; or
- it starts, and can log what it runs with and where every value came from, secrets
  masked.

```
props: config.prod.yaml:31: Upstreams.payments.Token: cannot be set, its value is derived
props: Database.MaxOpenConns: must be positive, got 0 (file config.local.yaml:4)
props: Log.Format: must be json or text, got "yaml" (env WEBSVC_LOG_FORMAT)
```

The only dependency beyond the standard library is `go.yaml.in/yaml/v3`.

Not in scope, deliberately: reloading at runtime, command-line flags, remote sources,
string interpolation in files, YAML merge keys, embedded structs, listing the variables a
binary reads, and global state. The configuration is
a struct of named fields that you pass around.

## Install

```bash
go get github.com/mzcu/props
```

props requires Go 1.27 or later, as it uses generic methods.

## Quick start

```go
package main

import (
    "log"
    "time"

    "github.com/mzcu/props"
)

type Config struct {
    Environment string        `props:"required"`
    Port        int
    Timeout     time.Duration
    APIKey      string        `props:"secret"`
    DevMode     bool
}

func (c *Config) Validate() error {
    return props.Check(&c.Port, c.Port > 0 && c.Port <= 65535, "must be between 1 and 65535")
}

func main() {
    cfg := Config{Port: 8080, Timeout: time.Minute} // defaults

    report, err := props.Load(&cfg, props.File("config.yaml"), props.Env("MYAPP"))
    if err != nil {
        log.Fatal(err)
    }
    log.Println(report) // every field, its value and where it came from; secrets masked
}
```

`Load` fills the struct in this order:

1. Initial field values are the defaults.
2. YAML files override them, in the order given: each file overrides the files before
   it, field by field, including inside nested structs and map values.
3. Environment variables override the files.
4. `required` fields must have been set by step 2 or 3.
5. `Derive` methods run.
6. `Validate` methods run.

## Struct tags

| Tag | Meaning |
|-----|---------|
| `props:"required"` | The user must set the field via file or environment, to a value that is not an empty string, slice or map, or nil |
| `props:"secret"` | The value, and everything nested in it, is masked in the report unless empty, and left out of errors |
| `props:"derived"` | The user cannot set the field, or anything nested in it: it keeps its initial value, or the one a `Derive` method assigns |
| `props:"env=NAME"` | The field reads environment variable `NAME`, also without `props.Env` |
| `props:"env=-"` | The field, and everything nested in it, is never read from the environment, not even a nested `env=NAME` |
| `props:"-"` | The field is not a configuration property: ignored by every source, `Derive`, validation and the report |
| `yaml:"name"` | The YAML key, as in `yaml.v3`, and the field's name in the report, in errors and in inferred environment variables: `Signing` tagged `yaml:"jwt"` reads `MYAPP_JWT_KEY` |
| `yaml:"-"` | The field has no YAML key, so only the environment sets it, and naming it in a file is an error |

YAML keys match field names case-insensitively, so `serviceDiscovery`, `servicediscovery`
and `ServiceDiscovery` all match a field named `ServiceDiscovery`, in every file, so a
later file overrides a field whatever the case of its key. Unknown keys are errors. A
missing file is an error unless it was given with
`props.OptionalFile`. A base file with
an optional local override is

```go
props.Load(&cfg, props.File("config.yaml"), props.OptionalFile("config.local.yaml"))
```

`props.OptionalFile("")` is skipped too, so the path can come from a flag that may be empty.

An override merges into maps and structs key by key and replaces anything else, lists
included. A `null` deletes a map entry: `endpoints: {api: null}` removes `api`. A field
cannot be null: `timeout: null`, or a key without a value as in `timeout:`, is an error
at its line, so remove the key or give it a value. `{}` changes nothing. As JSON is
YAML, JSON files load too.

A file holds one YAML document: a second one after `---` is an error, unless it is
empty. YAML merge keys (`<<: *defaults`) are not supported and are an error in structs
and maps; layer files instead, or give map entries defaults in their type's `Derive`.

## Environment variables

Nothing is read from the environment unless you ask for it. With `props.Env("MYAPP")`,
every field reads `MYAPP_` followed by its path in upper case with an underscore for
each nesting level, for example `MYAPP_SERVICEDISCOVERY_URL`. Underscores mark nesting
only and field names are never split into words, so `OtelEndpoint` and `Otel.Endpoint`
stay distinct. `props.Env("")` uses the bare path. Fields tagged `env=NAME` read `NAME`
regardless, and fields tagged `env=-` are skipped with everything nested in them. Two
fields that would read the same variable are an error.

A set variable that no field reads is ignored, as the environment is shared with the
platform, Secrets and sidecars. A mistyped name therefore has no effect; the report shows
where every value came from, so a field showing `(initial)` or `(file config.yaml:7)`
where you expected `(env MYAPP_PORT)` points to the typo.

On Kubernetes, every pod gets service link variables such as `NAME_SERVICE_HOST` and
`NAME_PORT=tcp://10.0.0.1:80` for every Service in its namespace, and a field whose variable
has one of those names reads them: a Service `websvc-database` next to prefix `WEBSVC` sets
`WEBSVC_DATABASE_PORT`. If a Service is named after the prefix, or the prefix followed by
`-` and a section name, set `enableServiceLinks: false` on the pod or choose another prefix.

Values are parsed by type: strings, booleans, integers, floats, `time.Duration`,
any type implementing `encoding.TextUnmarshaler` such as `time.Time` and `netip.Addr`, and
comma-separated slices of those, ignoring empty items. Integers take the prefixes `0x`,
`0o` and `0b`, and a leading `0` means octal: `0644` is 420, and `08080` is an error. Durations are
strings such as `30s` or `1m30s`, in YAML files too: a bare number like `timeout: 30` is an
error, not seconds. A field of any other type, such as a map, reads no variable by
inferred name, and tagging it `env=NAME` is an error.

A nil pointer to a struct, such as an optional `TLS *TLSConfig` absent from the files, is
allocated when one of its fields' variables is set, so `MYAPP_TLS_CERTFILE` alone enables
it; with none set it stays nil.

Fields inside maps and slices of structs do not read variables by name, so that every
inferred name follows from the types alone, never from the keys in a file. If a map entry
needs a secret from the environment, name the variable in a field on the entry and read it
in `Derive` with `os.LookupEnv` (see `Upstream.TokenEnv` in `examples/webservice`).

## Derived values

Implement `Derive(*props.Setter) error` on the config struct, or on any nested struct,
including map values and slice elements, to compute fields from other fields. It runs
after all sources are loaded and is ordinary code, read top to bottom:

```go
type Discovery struct {
    URL       string
    Heartbeat time.Duration `props:"derived"`
}

func (c *Config) Derive(s *props.Setter) error {
    // A computed default: the user may override it via file or environment.
    s.Default(&c.Discovery.URL, "https://"+c.Environment+".example.com/discovery")

    // A derived field: the user cannot set it, so assign it directly.
    c.Discovery.Heartbeat = time.Minute
    if c.DevMode {
        c.Discovery.Heartbeat = time.Second
    }

    // A step that can fail returns its error, which fails the load.
    host, err := os.Hostname()
    if err != nil {
        return err
    }
    s.Default(&c.InstanceID, host)
    return nil
}
```

`s.Default` assigns unless the user set the field. A field tagged `derived` is assigned
directly, and a value for it in a file or the environment is an error, whether or not
`Derive` assigns the field. Do not assign any other field directly: that replaces what the
user set, while the report still names the user's file or variable. A line sees what the
lines above it assigned, and a later assignment to the same field replaces an earlier one.
There is no dependency graph: the order of the lines is the order of evaluation.

Across structs, a struct's `Derive` runs before those of the structs nested in it, which
run in field order. A parent can therefore compute inputs for a child, such as a
per-environment default that the child reads, but it sees a child's derived fields before
the child sets them. A value that needs a child's derived field is derived in the child,
or the child's derivation moves to the parent. After an error no further `Derive` runs.

Structs are composed of named fields. An embedded field and `yaml:",inline"` are errors,
so every `Derive` and `Validate` belongs to exactly one path and runs once. A struct
with an `UnmarshalYAML` method is an error too, as props could not tell which fields the
file set, unless it also implements `encoding.TextUnmarshaler` and so is a single value.
The names of a struct's fields, as given by their `yaml` tags, must differ in more than
case and hold no dot, so that a path such as `Database.Port` names one field.

`Derive` is not called on a nil pointer, so declare the rules of an optional struct such
as `TLS *TLSConfig` on its own type; `s.Default(&c.TLS.Key, ...)` in the parent panics
when `TLS` is nil. `s.Default` sets single values (not structs or collections of structs).
After a plain `c.TLS = &TLSConfig{}`, using `s` on its fields panics, except in the own
`Derive` of a struct whose field is tagged `derived`.

A struct that `Derive` links back to one that holds it, directly or through others, is an
error. Tag the linking field `props:"-"`, as it is not configuration.

A map of structs holds pointers, as in `map[string]*Upstream`, so that `Derive`, `Check`
and `Report.Field` can point at an entry and its fields; a map of struct values is an
error. A map or slice holds structs only as its own elements: `map[string][]*Upstream`
or an array of structs is an error, so wrap the inner list in a struct.
Entries are created from the files, so their fields cannot take defaults from initial
struct values. Give them defaults in the entry type's `Derive`:

```go
func (u *Upstream) Derive(s *props.Setter) error {
    s.Default(&u.Timeout, 2*time.Second)
    s.Default(&u.Retries, 2)
    u.Host = u.URL.Host // tagged derived
    return nil
}
```

## Validation

Any struct or struct field implementing `Validate() error` is validated after `Derive` ran:
the config struct, nested structs, structs inside maps and slices, and scalar field types
alike. (To validate the elements of a slice or map of non-struct values, check them in the
enclosing struct's `Validate`.)

`props.Check(&field, ok, message)` returns nil when `ok`, and otherwise an error about
that field. props reports it under the field's own path and adds the offending value,
masked if secret, and where it came from:

```go
var sslModes = []string{"disable", "require", "verify-full"}

func (d *Database) Validate() error {
    return errors.Join(
        props.Check(&d.SSLMode, slices.Contains(sslModes, d.SSLMode), "must be one of %v", sslModes),
        props.Check(&d.MaxOpenConns, d.MaxOpenConns >= 1, "must be positive"),
    )
}

func (c *Config) Validate() error {
    return props.Check(&c.DevMode, !c.DevMode || c.Environment != "prod", "cannot be enabled in prod")
}
```

```
props: Database.SSLMode: must be one of [disable require verify-full], got "off" (file config.yaml:14)
props: DevMode: cannot be enabled in prod, got true (env MYAPP_DEVMODE)
```

`Check` works the same in `Derive`, for a step that fails because of one field, such as
reading the file a field names:

```go
key, err := os.ReadFile(g.KeyFile)
if err != nil {
    return props.Check(&g.KeyFile, false, "cannot be read: %v", errors.Unwrap(err))
}
```

On a struct, `Validate` and `Derive` need a pointer receiver, as with a value receiver they
would see a copy, and `Check` could not find the field; `Load` refuses such a struct.

`Validate` may return errors that are not from `Check` too, and each is prefixed with the
path of the value that returned it. A type that is one value validates itself wherever it
is used:

```go
type Environment string

func (e Environment) Validate() error {
    if !slices.Contains([]Environment{"dev", "staging", "prod"}, e) {
        return fmt.Errorf("must be one of dev, staging, prod, got %q", e)
    }
    return nil
}
```

Problems with individual fields are reported as `*props.FieldError` carrying the path.
Every problem is its own line, including each error joined with `errors.Join`.

Every problem with the input is reported at once: all problems with the files, each
prefixed with its file and line, and with environment variables, including values for
derived fields, and, when the files are fine, all missing `required` values. A missing one
names the variable the field reads, if any, and an empty one says where the empty value
came from:

```
props: config.yaml:9: Server.Port: cannot unmarshal !!str `http` into int
props: config.yaml:12: Server.timeuot: unknown key
props: Database.Password: required, but empty (env DB_PASSWORD)
```

Deriving and validating need a complete configuration, so they run only when the input is
fine. A failing `Derive` stops the load, and otherwise all validation problems are
reported.

## Report

`Load` returns a `*props.Report`. Its `String()` lists every field in declaration order
with its value and where it came from: `initial` for the value the struct had before
`Load`, `file` with the file and line, `env` with the variable, `derived` for
a field tagged so, or `computed` for a `Setter.Default` the user did not override. Secrets
are masked, including inside maps and slices, unless empty: an unset secret string, slice
or map, or a nil one, is shown as such, so the report tells a missing secret from a set
one.

```
Config {
  Environment: "staging" (file config.yaml:1)
  DevMode: true (env MYAPP_DEVMODE)
  Discovery.URL: "https://staging.example.com/discovery" (computed)
  Discovery.Password: ******** (env MYAPP_DISCOVERY_PASSWORD)
  Discovery.Heartbeat: 1s (derived)
  Upstreams.payments.URL: https://payments.example.com (file config.yaml:9)
  Upstreams.payments.Token: ******** (computed)
  Upstreams.payments.Timeout: 30s (file config.local.yaml:3)
}
```

A struct implementing `encoding.TextUnmarshaler`, such as `time.Time`, is one value rather
than a group of fields, shown via its `String` method. To redact a custom value such as a
URL that may contain a password, implement `encoding.TextUnmarshaler` (pointer receiver)
and `fmt.Stringer` (value receiver, so `fmt.Sprint` also calls it inside slices and maps):

```go
type RedactedURL struct{ *url.URL }

func (u *RedactedURL) UnmarshalText(text []byte) error {
    if len(text) == 0 {
        return errors.New("empty URL") // rejects "" for required fields too
    }
    parsed, err := url.Parse(string(text))
    if err != nil {
        return errors.New("invalid URL") // avoid quoting raw input
    }
    u.URL = parsed
    return nil
}

func (u RedactedURL) String() string {
    if u.URL == nil {
        return ""
    }
    return u.URL.Redacted()
}
```

`report.All()` yields the entries as path and `props.Field`, for structured loggers (such as
`slog`) or rules over many fields: the value as text, masked if secret, the source, the
origin, such as `config.yaml:9` or `MYAPP_DEVMODE`, and whether the field is secret.
Strings are not quoted there, as log handlers quote them anyway.

`report.Field(&cfg.X)` returns the `props.Field` of a single field, including a field of a
map entry or list element.

The report is a snapshot taken by `Load`: changes made to the configuration afterwards do
not show in it, and it is safe to use from several goroutines.

## Checking where values came from

`Validate` sees values, not their sources. A rule about provenance, such as a production
password that must come from the environment rather than a file, is checked after `Load`
with the report:

```go
report, err := props.Load(&cfg, props.File("config.yaml"), props.Env("MYAPP"))
if err != nil {
    return err
}
if cfg.Environment == "prod" {
    if f := report.Field(&cfg.DB.Password); f.Source == props.SourceFile {
        return fmt.Errorf("DB.Password must come from the environment in prod, not %s", f.Origin)
    }
}
```

For every secret at once, including one added later, range over the report:

```go
for path, f := range report.All() {
    if f.Secret && f.Source == props.SourceFile {
        errs = append(errs, fmt.Errorf("%s must come from the environment in prod, not %s", path, f.Origin))
    }
}
```

## Complete example

See [props_integration_test.go](props_integration_test.go) for a configuration with
nested structs, a map of endpoints, secrets, derived values and validation, and
[examples/webservice](examples/webservice) for a complete service: layered files,
per-environment defaults, secrets from the environment, provenance checks and structured
logging of the report.

## Stability

props follows semantic versioning. From v1.0.0, the exported API is frozen for all of v1:
no exported identifier is removed, and none changes its signature or documented
behaviour. Minor releases may add options, tags and methods. An identifier to be
retired is marked `Deprecated:` in its documentation and keeps working until the next
major version.

Error messages and the text of `Report.String` are meant for people and may change in any
release, as may the text of `Field.Origin`. Programs should inspect errors with `errors.Is`
and `errors.AsType[*props.FieldError]`, and read sources with `Report.Field` and
`Report.All`.

The minimum Go version may rise in a minor release.

## License

MIT
