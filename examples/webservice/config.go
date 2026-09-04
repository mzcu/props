package main

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mzcu/props"
)

// EnvPrefix is the prefix of every inferred environment variable, e.g.
// WEBSVC_DATABASE_HOST.
const EnvPrefix = "WEBSVC"

type Environment string

const (
	EnvDev     Environment = "dev"
	EnvStaging Environment = "staging"
	EnvProd    Environment = "prod"
)

func (e Environment) Validate() error {
	if envs := []Environment{EnvDev, EnvStaging, EnvProd}; !slices.Contains(envs, e) {
		return fmt.Errorf("must be one of %v, got %q", envs, e)
	}
	return nil
}

type LogFormat string

func (f LogFormat) Validate() error {
	if f != "json" && f != "text" {
		return fmt.Errorf("must be json or text, got %q", f)
	}
	return nil
}

// ByteSize is a number of bytes, written as 512, 64KiB, 10MiB or 1GiB.
type ByteSize int64

var byteUnits = []struct {
	suffix string
	size   ByteSize
}{{"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}}

func (b *ByteSize) UnmarshalText(text []byte) error {
	digits, unit := string(text), ByteSize(1)
	for _, u := range byteUnits {
		if rest, ok := strings.CutSuffix(digits, u.suffix); ok {
			digits, unit = rest, u.size
			break
		}
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || n < 0 {
		return fmt.Errorf("invalid size %q, want a number of bytes or one followed by KiB, MiB or GiB", text)
	}
	*b = ByteSize(n) * unit
	return nil
}

func (b ByteSize) String() string {
	for _, u := range byteUnits {
		if b >= u.size && b%u.size == 0 {
			return strconv.FormatInt(int64(b/u.size), 10) + u.suffix
		}
	}
	return strconv.FormatInt(int64(b), 10)
}

// URL is a parsed URL whose password is redacted in reports and logs, and
// whose parse errors never quote the raw input.
type URL struct{ *url.URL }

func (u *URL) UnmarshalText(text []byte) error {
	if len(text) == 0 {
		return errors.New("empty URL")
	}
	parsed, err := url.Parse(string(text))
	if err != nil {
		msg := err.Error()
		if ue, ok := errors.AsType[*url.Error](err); ok {
			msg = ue.Err.Error()
		}
		if i := strings.IndexByte(msg, '"'); i >= 0 {
			msg = msg[:i]
			if j := strings.IndexAny(msg, ":("); j >= 0 {
				msg = msg[:j]
			}
		}
		return errors.New(strings.TrimSpace(msg))
	}
	u.URL = parsed
	return nil
}

func (u URL) String() string {
	if u.URL == nil {
		return ""
	}
	return u.URL.Redacted()
}

type Config struct {
	Environment Environment `props:"required"`
	Region      string      `props:"required"`
	DevMode     bool

	// InstanceID is set by Kubernetes through HOSTNAME, or falls back to os.Hostname.
	InstanceID string `props:"env=HOSTNAME"`

	// PublicURL is how clients reach us.
	PublicURL    *URL
	CookieDomain string `props:"derived"`

	Server    Server
	Log       Log
	Database  Database
	Cache     Cache
	Signing   Signing `yaml:"jwt"`
	Telemetry Telemetry
	Upstreams map[string]*Upstream

	// Routes are replaced as a whole by an override file, as lists do not merge.
	Routes []Route `props:"required"`

	// Maintenance, when present, makes the API answer 503 until it is over.
	Maintenance *Maintenance

	// Feature flags are rolled out through reviewed config files only.
	Features map[string]bool `props:"env=-"`

	CORSOrigins []string
	AdminTokens []string `props:"secret"`

	// RateLimitRPS is the per-client request rate; nil means unlimited.
	RateLimitRPS *float64

	// Version is stamped at build time and is not configuration.
	Version string `props:"-"`
}

type Server struct {
	Listen         netip.AddrPort
	AdminListen    netip.AddrPort
	ReadTimeout    time.Duration
	WriteTimeout   time.Duration
	IdleTimeout    time.Duration
	ShutdownGrace  time.Duration
	MaxHeaderBytes int
	MaxBodyBytes   ByteSize
	// TrustedProxies may set X-Forwarded-For.
	TrustedProxies []netip.Prefix
	TLS            *TLS
}

func (s *Server) Validate() error {
	return errors.Join(
		props.Check(&s.Listen, s.Listen.IsValid(), "is not set"),
		props.Check(&s.AdminListen, s.AdminListen != s.Listen, "must differ from listen"),
		props.Check(&s.WriteTimeout, s.WriteTimeout >= s.ReadTimeout, "must not be shorter than readTimeout (%s)", s.ReadTimeout),
		props.Check(&s.MaxBodyBytes, s.MaxBodyBytes > 0, "must be positive"),
	)
}

type TLS struct {
	CertFile string `props:"required"`
	KeyFile  string `props:"required"`
}

func (t *TLS) Validate() error {
	readable := func(file string) bool {
		_, err := os.Stat(file)
		return err == nil
	}
	return errors.Join(
		props.Check(&t.CertFile, readable(t.CertFile), "does not exist"),
		props.Check(&t.KeyFile, readable(t.KeyFile), "does not exist"),
	)
}

type Log struct {
	Level  slog.Level
	Format LogFormat
}

type Database struct {
	Host            string `props:"required"`
	Port            uint16
	Name            string `props:"required"`
	User            string `props:"required"`
	Password        string `props:"required,secret,env=DB_PASSWORD"`
	SSLMode         string
	MaxOpenConns    int
	ConnMaxLifetime time.Duration
	DSN             string `props:"secret,derived"`
}

var sslModes = []string{"disable", "require", "verify-full"}

// Derive runs after Config.Derive, as a struct's Derive runs before those of
// the structs nested in it, so SSLMode already holds its per-environment
// default.
func (d *Database) Derive(*props.Setter) error {
	dsn := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(d.User, d.Password),
		Host:     fmt.Sprintf("%s:%d", d.Host, d.Port),
		Path:     "/" + d.Name,
		RawQuery: url.Values{"sslmode": {d.SSLMode}}.Encode(),
	}
	d.DSN = dsn.String()
	return nil
}

func (d *Database) Validate() error {
	return errors.Join(
		props.Check(&d.SSLMode, slices.Contains(sslModes, d.SSLMode), "must be one of %v", sslModes),
		props.Check(&d.MaxOpenConns, d.MaxOpenConns >= 1, "must be positive"),
	)
}

// checkCall checks the bounds of a call to a dependency.
func checkCall(timeout *time.Duration, retries *int) error {
	return errors.Join(
		props.Check(timeout, *timeout > 0, "must be positive"),
		props.Check(retries, *retries >= 0 && *retries <= 5, "must be within [0, 5]"),
	)
}

// Cache is a Redis server. A password in the URL is redacted in the report.
type Cache struct {
	URL     URL `props:"required,env=REDIS_URL"`
	TTL     time.Duration
	Timeout time.Duration
	Retries int
}

func (c *Cache) Validate() error {
	return errors.Join(
		props.Check(&c.URL, c.URL.Scheme == "redis" || c.URL.Scheme == "rediss", "must use redis or rediss"),
		checkCall(&c.Timeout, &c.Retries),
	)
}

// Signing holds the key that signs session tokens. The key is set through
// WEBSVC_JWT_KEY, or read from the mounted file that KeyFile names; a key set
// directly wins, so the file need not be mounted then.
type Signing struct {
	KeyID   string
	KeyFile string
	Key     string `props:"secret"`
}

func (g *Signing) Derive(s *props.Setter) error {
	if g.KeyFile == "" || g.Key != "" {
		return nil
	}
	key, err := os.ReadFile(g.KeyFile)
	if err != nil {
		return props.Check(&g.KeyFile, false, "cannot be read: %v", errors.Unwrap(err))
	}
	s.Default(&g.Key, strings.TrimSpace(string(key)))
	return nil
}

func (g *Signing) Validate() error {
	return props.Check(&g.Key, len(g.Key) >= 32, "must be at least 32 bytes")
}

type Telemetry struct {
	OTLPEndpoint string
	SampleRate   float64
	Enabled      bool `props:"derived"`
}

func (t *Telemetry) Derive(*props.Setter) error {
	t.Enabled = t.OTLPEndpoint != ""
	return nil
}

func (t *Telemetry) Validate() error {
	return props.Check(&t.SampleRate, t.SampleRate >= 0 && t.SampleRate <= 1, "must be within [0, 1]")
}

// Upstream is a backend we call. Map entries are created from the files, so
// their defaults are set in Derive rather than as initial field values, and
// their fields read no environment variables: a secret can name its variable
// via TokenEnv, which Derive reads.
type Upstream struct {
	URL      *URL `props:"required"`
	Timeout  time.Duration
	Retries  int
	Token    string `props:"secret"`
	TokenEnv string
	// Headers may carry credentials, so all of them are masked.
	Headers map[string]string `props:"secret"`
	Host    string            `props:"derived"`
}

func (u *Upstream) Derive(s *props.Setter) error {
	s.Default(&u.Timeout, 2*time.Second)
	s.Default(&u.Retries, 2)
	u.Host = u.URL.Host
	if u.TokenEnv != "" && u.Token == "" {
		tok, ok := os.LookupEnv(u.TokenEnv)
		if !ok {
			return props.Check(&u.TokenEnv, false, "environment variable %s is not set", u.TokenEnv)
		}
		s.Default(&u.Token, tok)
	}
	return nil
}

func (u *Upstream) Validate() error {
	return errors.Join(
		props.Check(&u.URL, u.URL.Scheme == "http" || u.URL.Scheme == "https", "must use http or https"),
		checkCall(&u.Timeout, &u.Retries),
	)
}

// Route forwards requests under Path to an upstream.
type Route struct {
	Path     string `props:"required"`
	Upstream string `props:"required"`
	Methods  []string
	// Timeout is the upstream's timeout when zero: see Config.RouteTimeout.
	Timeout time.Duration
}

var routeMethods = []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}

func (r *Route) Derive(s *props.Setter) error {
	s.Default(&r.Methods, []string{http.MethodGet})
	return nil
}

func (r *Route) Validate() error {
	known := !slices.ContainsFunc(r.Methods, func(m string) bool { return !slices.Contains(routeMethods, m) })
	return errors.Join(
		props.Check(&r.Path, strings.HasPrefix(r.Path, "/"), "must start with /"),
		props.Check(&r.Methods, known, "must be among %v", routeMethods),
		props.Check(&r.Timeout, r.Timeout >= 0, "must not be negative"),
	)
}

type Maintenance struct {
	Until   time.Time `props:"required"`
	Message string
}

func (m *Maintenance) Derive(s *props.Setter) error {
	s.Default(&m.Message, "down for maintenance until "+m.Until.Format(time.RFC3339))
	return nil
}

// Derive reads top to bottom: CookieDomain uses the PublicURL set above it.
func (c *Config) Derive(s *props.Setter) error {
	dev, prod := c.Environment == EnvDev, c.Environment == EnvProd

	host, err := os.Hostname()
	if err != nil {
		return err
	}
	s.Default(&c.InstanceID, host)

	s.Default(&c.Log.Level, slog.LevelInfo)
	s.Default(&c.Log.Format, "json")
	if dev {
		s.Default(&c.Log.Format, "text")
	}
	if dev || c.DevMode {
		s.Default(&c.Log.Level, slog.LevelDebug)
	}

	s.Default(&c.Database.SSLMode, map[Environment]string{EnvDev: "disable", EnvStaging: "require", EnvProd: "verify-full"}[c.Environment])
	s.Default(&c.Database.MaxOpenConns, 5)
	s.Default(&c.Telemetry.SampleRate, 1)
	if prod {
		s.Default(&c.Database.MaxOpenConns, 50)
		s.Default(&c.Telemetry.SampleRate, 0.01)
	}

	public := &URL{&url.URL{Scheme: "https", Host: fmt.Sprintf("api.%s.%s.example.com", c.Region, c.Environment)}}
	if dev {
		public = &URL{&url.URL{Scheme: "http", Host: fmt.Sprintf("localhost:%d", c.Server.Listen.Port())}}
	}
	s.Default(&c.PublicURL, public)
	c.CookieDomain = c.PublicURL.Hostname()
	return nil
}

// RouteTimeout is the route's own timeout, or else its upstream's. It is not a
// derived field: Config.Derive runs before the upstreams get their default
// timeouts, and Route.Derive cannot see the upstreams.
func (c *Config) RouteTimeout(r Route) time.Duration {
	return cmp.Or(r.Timeout, c.Upstreams[r.Upstream].Timeout)
}

func (c *Config) Validate() error {
	errs := []error{props.Check(&c.PublicURL, c.PublicURL.Hostname() != "", "has no host")}
	for i := range c.Routes {
		r := &c.Routes[i]
		_, ok := c.Upstreams[r.Upstream]
		errs = append(errs, props.Check(&r.Upstream, ok, "must be one of the upstreams %v", slices.Sorted(maps.Keys(c.Upstreams))))
	}
	if c.Environment == EnvProd {
		errs = append(errs,
			props.Check(&c.DevMode, !c.DevMode, "cannot be enabled in prod"),
			props.Check(&c.Server.TLS, c.Server.TLS != nil, "is required in prod"),
			props.Check(&c.AdminTokens, len(c.AdminTokens) > 0, "are required in prod"),
		)
	}
	return errors.Join(errs...)
}

// Defaults returns the configuration before any source is applied.
func Defaults() Config {
	return Config{
		Server: Server{
			Listen:         netip.MustParseAddrPort("0.0.0.0:8080"),
			AdminListen:    netip.MustParseAddrPort("127.0.0.1:9090"),
			ReadTimeout:    5 * time.Second,
			WriteTimeout:   10 * time.Second,
			IdleTimeout:    time.Minute,
			ShutdownGrace:  15 * time.Second,
			MaxHeaderBytes: 1 << 20,
			MaxBodyBytes:   1 << 20,
		},
		Database: Database{Port: 5432, ConnMaxLifetime: 30 * time.Minute},
		Cache:    Cache{TTL: 5 * time.Minute, Timeout: 100 * time.Millisecond, Retries: 1},
		Signing:  Signing{KeyID: "v1"},
	}
}

// LoadConfig loads the base file, an optional local override file on top of
// it, which may be missing or "", and then the environment.
func LoadConfig(base, local string) (*Config, *props.Report, error) {
	cfg := Defaults()
	report, err := props.Load(&cfg, props.File(base), props.OptionalFile(local), props.Env(EnvPrefix))
	if err != nil {
		return nil, nil, err
	}
	if err := checkProvenance(&cfg, report); err != nil {
		return nil, nil, err
	}
	return &cfg, report, nil
}

// checkProvenance enforces rules about where values come from, which Validate
// cannot see.
func checkProvenance(cfg *Config, report *props.Report) error {
	if cfg.Environment != EnvProd {
		return nil
	}
	var errs []error
	fail := func(path string, f props.Field) {
		errs = append(errs, fmt.Errorf("%s must come from the environment in prod, but is set in %s", path, f.Origin))
	}
	for path, f := range report.All() {
		// Headers are masked in case they carry credentials, but most are
		// plain values that belong in the file.
		headers := strings.HasPrefix(path, "Upstreams.") && strings.HasSuffix(path, ".Headers")
		if f.Secret && f.Source == props.SourceFile && !headers {
			fail(path, f)
		}
	}
	// The URL is not secret, as the report redacts the password in it.
	if f := report.Field(&cfg.Cache.URL); cfg.Cache.URL.User != nil && f.Source == props.SourceFile {
		fail("Cache.URL", f)
	}
	return errors.Join(errs...)
}

// logReport turns a props.Report into a structured slog.Value.
func logReport(r *props.Report) slog.Value {
	var attrs []slog.Attr
	for path, f := range r.All() {
		field := []slog.Attr{slog.String("value", f.Value), slog.String("source", f.Source.String())}
		if f.Origin != "" {
			field = append(field, slog.String("origin", f.Origin))
		}
		attrs = append(attrs, slog.GroupAttrs(path, field...))
	}
	return slog.GroupValue(attrs...)
}
