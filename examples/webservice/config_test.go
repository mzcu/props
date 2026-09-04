package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mzcu/props"
)

func setBaseEnv(t *testing.T) {
	t.Helper()
	t.Setenv("DB_PASSWORD", "s3cr3t-db")
	t.Setenv("HOSTNAME", "web-7f9c")
}

// prodEnv provides what a prod pod gets from its Secret and volume mounts.
func prodEnv(t *testing.T) {
	t.Helper()
	setBaseEnv(t)
	t.Setenv("WEBSVC_ADMINTOKENS", "prod-admin-1,prod-admin-2")
	t.Setenv("PAYMENTS_TOKEN", "live-token")
	t.Setenv("REDIS_URL", "rediss://:r3dis-pw@cache.prod.internal:6380/0")
	t.Setenv("WEBSVC_JWT_KEYFILE", writeFile(t, "key", "prod-signing-key-0123456789abcdef\n"))
	tlsEnv(t)
}

// tlsEnv points the TLS variables at a mounted key pair.
func tlsEnv(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"tls.crt", "tls.key"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("WEBSVC_SERVER_TLS_CERTFILE", filepath.Join(dir, "tls.crt"))
	t.Setenv("WEBSVC_SERVER_TLS_KEYFILE", filepath.Join(dir, "tls.key"))
}

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadConfig_Dev(t *testing.T) {
	setBaseEnv(t)
	cfg, report, err := LoadConfig("config.yaml", "")
	if err != nil {
		t.Fatal(err)
	}

	if cfg.Log.Level != slog.LevelDebug || cfg.Log.Format != "text" {
		t.Errorf("Log = %+v, want debug/text in dev", cfg.Log)
	}
	if cfg.PublicURL.String() != "http://localhost:8080" || cfg.CookieDomain != "localhost" {
		t.Errorf("PublicURL = %q, CookieDomain = %q", cfg.PublicURL, cfg.CookieDomain)
	}
	if want := "postgres://orders_app:s3cr3t-db@localhost:5432/orders?sslmode=disable"; cfg.Database.DSN != want {
		t.Errorf("DSN = %q, want %q", cfg.Database.DSN, want)
	}
	inv, pay := cfg.Upstreams["inventory"], cfg.Upstreams["payments"]
	if inv.Timeout != 500*time.Millisecond || inv.Retries != 2 || inv.Host != "localhost:7001" {
		t.Errorf("inventory = %+v, want file timeout with default retries", inv)
	}
	if pay.Timeout != 2*time.Second || pay.Retries != 0 {
		t.Errorf("payments = %+v, want default timeout and an explicit 0 retries kept", pay)
	}
	if cfg.Telemetry.Enabled || cfg.RateLimitRPS != nil {
		t.Errorf("Telemetry.Enabled = %v, RateLimitRPS = %v, want both off", cfg.Telemetry.Enabled, cfg.RateLimitRPS)
	}
	if got := report.Field(&cfg.InstanceID).Source; got != props.SourceEnv {
		t.Errorf("Source(InstanceID) = %v, want env via HOSTNAME", got)
	}
	if cfg.Server.MaxBodyBytes != 4<<20 || cfg.Maintenance != nil {
		t.Errorf("MaxBodyBytes = %v, Maintenance = %v", cfg.Server.MaxBodyBytes, cfg.Maintenance)
	}
	if cfg.Cache.Timeout != 100*time.Millisecond || cfg.Cache.Retries != 1 {
		t.Errorf("Cache = %+v, want the cache's own defaults, not those of an upstream", cfg.Cache)
	}
	stock, charges := cfg.Routes[0], cfg.Routes[1]
	if !slices.Equal(stock.Methods, []string{"GET"}) || report.Field(&cfg.Routes[0].Methods).Source != props.SourceComputed {
		t.Errorf("stock methods = %v (%v), want the computed default", stock.Methods, report.Field(&cfg.Routes[0].Methods).Source)
	}
	if cfg.RouteTimeout(stock) != 500*time.Millisecond || cfg.RouteTimeout(charges) != 10*time.Second {
		t.Errorf("route timeouts = %v and %v, want the upstream's and the route's own", cfg.RouteTimeout(stock), cfg.RouteTimeout(charges))
	}
}

func TestLoadConfig_ProdDiffersFromDev(t *testing.T) {
	prodEnv(t)
	cfg, report, err := LoadConfig("config.prod.yaml", "")
	if err != nil {
		t.Fatal(err)
	}

	if cfg.Log.Level != slog.LevelInfo || cfg.Log.Format != "json" {
		t.Errorf("Log = %+v, want info/json in prod", cfg.Log)
	}
	if cfg.Database.SSLMode != "verify-full" || cfg.Database.MaxOpenConns != 50 {
		t.Errorf("Database = sslmode %q, maxOpenConns %d", cfg.Database.SSLMode, cfg.Database.MaxOpenConns)
	}
	if cfg.PublicURL.String() != "https://api.eu-west-1.prod.example.com" || cfg.CookieDomain != "api.eu-west-1.prod.example.com" {
		t.Errorf("PublicURL = %q, CookieDomain = %q", cfg.PublicURL, cfg.CookieDomain)
	}
	if !cfg.Telemetry.Enabled || cfg.Telemetry.SampleRate != 0.01 {
		t.Errorf("Telemetry = %+v", cfg.Telemetry)
	}
	if cfg.RateLimitRPS == nil || *cfg.RateLimitRPS != 50 {
		t.Errorf("RateLimitRPS = %v, want 50", cfg.RateLimitRPS)
	}
	if !slices.Equal(cfg.AdminTokens, []string{"prod-admin-1", "prod-admin-2"}) {
		t.Errorf("AdminTokens = %v", cfg.AdminTokens)
	}
	if got := cfg.Upstreams["payments"].Token; got != "live-token" {
		t.Errorf("payments token = %q, want it from the environment", got)
	}
	if got := report.Field(&cfg.PublicURL).Source; got != props.SourceComputed {
		t.Errorf("Source(PublicURL) = %v, want computed", got)
	}
	if pw, _ := cfg.Cache.URL.User.Password(); pw != "r3dis-pw" || report.Field(&cfg.Cache.URL).Source != props.SourceEnv {
		t.Errorf("Cache.URL = %v (%v), want it from REDIS_URL", cfg.Cache.URL.Redacted(), report.Field(&cfg.Cache.URL).Source)
	}
	if cfg.Signing.Key != "prod-signing-key-0123456789abcdef" || report.Field(&cfg.Signing.Key).Source != props.SourceComputed {
		t.Errorf("Signing.Key is %v, want it read from the key file", report.Field(&cfg.Signing.Key).Source)
	}
	if want := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}; !slices.Equal(cfg.Server.TrustedProxies, want) {
		t.Errorf("TrustedProxies = %v, want %v", cfg.Server.TrustedProxies, want)
	}
}

func TestLoadConfig_EnvOverrides(t *testing.T) {
	setBaseEnv(t)
	t.Setenv("WEBSVC_DATABASE_HOST", "db.override.internal")
	t.Setenv("WEBSVC_DATABASE_PORT", "6432")
	t.Setenv("WEBSVC_SERVER_LISTEN", "0.0.0.0:9000")
	t.Setenv("WEBSVC_LOG_LEVEL", "warn")
	t.Setenv("WEBSVC_CORSORIGINS", "https://a.example.com, https://b.example.com")
	t.Setenv("WEBSVC_RATELIMITRPS", "12.5")
	t.Setenv("WEBSVC_DEVMODE", "false")
	t.Setenv("WEBSVC_SERVER_MAXBODYBYTES", "64KiB")
	t.Setenv("WEBSVC_SERVER_TRUSTEDPROXIES", "10.0.0.0/8, 192.168.0.0/16")
	t.Setenv("WEBSVC_MAINTENANCE_UNTIL", "2031-01-02T03:04:05Z")

	cfg, report, err := LoadConfig("config.yaml", "")
	if err != nil {
		t.Fatal(err)
	}
	if want := "postgres://orders_app:s3cr3t-db@db.override.internal:6432/orders?sslmode=disable"; cfg.Database.DSN != want {
		t.Errorf("DSN = %q, want %q", cfg.Database.DSN, want)
	}
	if cfg.Server.Listen != netip.MustParseAddrPort("0.0.0.0:9000") || cfg.PublicURL.String() != "http://localhost:9000" {
		t.Errorf("Listen = %v, PublicURL = %q, want the derived URL to follow the env port", cfg.Server.Listen, cfg.PublicURL)
	}
	if cfg.Log.Level != slog.LevelWarn {
		t.Errorf("Log.Level = %v, want the env value over the per-environment default", cfg.Log.Level)
	}
	if !slices.Equal(cfg.CORSOrigins, []string{"https://a.example.com", "https://b.example.com"}) {
		t.Errorf("CORSOrigins = %v", cfg.CORSOrigins)
	}
	if cfg.RateLimitRPS == nil || *cfg.RateLimitRPS != 12.5 || cfg.DevMode {
		t.Errorf("RateLimitRPS = %v, DevMode = %v", cfg.RateLimitRPS, cfg.DevMode)
	}
	if report.Field(&cfg.Log.Level).Source != props.SourceEnv || report.Field(&cfg.Database.DSN).Source != props.SourceDerived {
		t.Errorf("Source(Log.Level) = %v, Source(Database.DSN) = %v, want env and derived",
			report.Field(&cfg.Log.Level).Source, report.Field(&cfg.Database.DSN).Source)
	}
	if cfg.Server.MaxBodyBytes != 64<<10 || len(cfg.Server.TrustedProxies) != 2 {
		t.Errorf("MaxBodyBytes = %v, TrustedProxies = %v", cfg.Server.MaxBodyBytes, cfg.Server.TrustedProxies)
	}
	m := cfg.Maintenance
	if m == nil || !m.Until.Equal(time.Date(2031, 1, 2, 3, 4, 5, 0, time.UTC)) || m.Message != "down for maintenance until 2031-01-02T03:04:05Z" {
		t.Errorf("Maintenance = %+v, want it enabled by its variable alone, with the computed message", m)
	}
}

func TestLoadConfig_LocalOverrideLayersOnBase(t *testing.T) {
	setBaseEnv(t)
	local := writeFile(t, "config.local.yaml", `
database: {host: 127.0.0.1}
upstreams:
  payments: {timeout: 9s}
  search: {url: http://localhost:7002}
features: {legacyExport: true}
corsOrigins: [http://localhost:5173]
`)
	cfg, _, err := LoadConfig("config.yaml", local)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Database.Host != "127.0.0.1" || cfg.Database.Name != "orders" {
		t.Errorf("Database = %+v, want the local host on top of the base file", cfg.Database)
	}
	pay := cfg.Upstreams["payments"]
	if pay.Timeout != 9*time.Second || pay.Token != "sandbox-token" || pay.Retries != 0 {
		t.Errorf("payments = %+v, want the local timeout merged into the base entry", pay)
	}
	if _, ok := cfg.Upstreams["search"]; !ok || len(cfg.Upstreams) != 3 {
		t.Errorf("Upstreams = %v, want inventory and payments from base plus search from local", slices.Sorted(maps.Keys(cfg.Upstreams)))
	}
	if !cfg.Features["newCheckout"] || !cfg.Features["legacyExport"] {
		t.Errorf("Features = %v, want both files merged", cfg.Features)
	}
	if !slices.Equal(cfg.CORSOrigins, []string{"http://localhost:5173"}) {
		t.Errorf("CORSOrigins = %v, want the local list to replace the base list", cfg.CORSOrigins)
	}
}

func TestLoadConfig_JSONOverrideRemoves(t *testing.T) {
	setBaseEnv(t)
	local := writeFile(t, "config.local.json", `{
  "server": {"maxBodyBytes": 2097152},
  "upstreams": {"payments": null},
  "routes": [{"path": "/v1/stock/", "upstream": "inventory", "methods": ["GET", "HEAD"]}],
  "corsOrigins": []
}`)
	cfg, _, err := LoadConfig("config.yaml", local)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Upstreams["payments"]; ok || len(cfg.Upstreams) != 1 {
		t.Errorf("Upstreams = %v, want payments removed by null", slices.Sorted(maps.Keys(cfg.Upstreams)))
	}
	if len(cfg.Routes) != 1 || !slices.Equal(cfg.Routes[0].Methods, []string{"GET", "HEAD"}) {
		t.Errorf("Routes = %+v, want the local list in place of the base list", cfg.Routes)
	}
	if len(cfg.CORSOrigins) != 0 || cfg.Server.MaxBodyBytes != 2<<20 {
		t.Errorf("CORSOrigins = %v, MaxBodyBytes = %v", cfg.CORSOrigins, cfg.Server.MaxBodyBytes)
	}
}

func TestLoadConfig_MissingLocalOverrideIsFine(t *testing.T) {
	setBaseEnv(t)
	if _, _, err := LoadConfig("config.yaml", filepath.Join(t.TempDir(), "config.local.yaml")); err != nil {
		t.Fatal(err)
	}
}

func TestLoadConfig_UpstreamTokenFromEnv(t *testing.T) {
	setBaseEnv(t)
	t.Setenv("PAYMENTS_TOKEN", "live-token")
	yaml := "environment: dev\nupstreams: {payments: {url: 'https://p', tokenEnv: PAYMENTS_TOKEN}}\n"
	t.Setenv("WEBSVC_JWT_KEY", "test-signing-key-0123456789abcdef")
	cfg, _, err := LoadConfig(writeFile(t, "base.yaml", minimal), writeFile(t, "config.yaml", yaml))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Upstreams["payments"].Token; got != "live-token" {
		t.Errorf("payments token = %q", got)
	}
}

func TestLoadConfig_KeyFromEnvSkipsTheKeyFile(t *testing.T) {
	prodEnv(t)
	t.Setenv("WEBSVC_JWT_KEYFILE", filepath.Join(t.TempDir(), "not-mounted"))
	t.Setenv("WEBSVC_JWT_KEY", "staging-signing-key-0123456789abcdef")
	cfg, _, err := LoadConfig("config.prod.yaml", "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Signing.Key != "staging-signing-key-0123456789abcdef" {
		t.Errorf("Signing.Key = %q, want the variable's value", cfg.Signing.Key)
	}
}

func TestLoadConfig_TLSFromEnvOnly(t *testing.T) {
	setBaseEnv(t)
	tlsEnv(t)
	cfg, report, err := LoadConfig("config.yaml", "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.TLS == nil || report.Field(&cfg.Server.TLS.CertFile).Source != props.SourceEnv {
		t.Errorf("Server.TLS = %+v, want it enabled by the environment alone", cfg.Server.TLS)
	}
}

func TestLoadConfig_ToleratesOwnServiceLinks(t *testing.T) {
	setBaseEnv(t)
	for k, v := range map[string]string{
		"WEBSVC_SERVICE_HOST":      "10.0.0.1",
		"WEBSVC_SERVICE_PORT":      "80",
		"WEBSVC_SERVICE_PORT_HTTP": "80",
		"WEBSVC_PORT":              "tcp://10.0.0.1:80",
		"WEBSVC_PORT_80_TCP":       "tcp://10.0.0.1:80",
		"WEBSVC_PORT_80_TCP_ADDR":  "10.0.0.1",
	} {
		t.Setenv(k, v)
	}
	if _, _, err := LoadConfig("config.yaml", ""); err != nil {
		t.Fatal(err)
	}
}

// minimal is the least a valid configuration needs besides the environment,
// DB_PASSWORD and a signing key; the tests below layer their own file on top
// of it.
const minimal = `
region: local
database: {host: localhost, name: orders, user: app}
cache: {url: redis://localhost}
upstreams: {inventory: {url: http://inventory}}
routes: [{path: /, upstream: inventory}]
`

func TestLoadConfig_Errors(t *testing.T) {
	const dev = "environment: dev\n"
	tests := []struct {
		name  string
		yaml  string
		env   map[string]string
		unset string
		path  string // FieldError path, empty for config-level errors
		msg   string
	}{
		{name: "missing environment", yaml: "devMode: true", path: "Environment", msg: "required"},
		{name: "unknown environment", yaml: "environment: production", path: "Environment", msg: "must be one of"},
		{name: "typo in key", yaml: dev + "databse: {port: 1}", path: "databse", msg: "unknown key"},
		{name: "missing db password", yaml: dev, unset: "DB_PASSWORD", path: "Database.Password", msg: "required"},
		{name: "upstream without url", yaml: dev + "upstreams: {search: {timeout: 1s}}", path: "Upstreams.search.URL", msg: "required"},
		{name: "upstream bad scheme", yaml: dev + "upstreams: {search: {url: 'grpc://search:443'}}", path: "Upstreams.search.URL", msg: "must use http or https, got grpc://search:443 (file "},
		{name: "upstream token variable unset", yaml: dev + "upstreams: {search: {url: 'http://s', tokenEnv: SEARCH_TOKEN}}", path: "Upstreams.search.TokenEnv", msg: `Upstreams.search.TokenEnv: environment variable SEARCH_TOKEN is not set, got "SEARCH_TOKEN"`},
		{name: "upstream too many retries", yaml: dev + "upstreams: {search: {url: 'http://s', retries: 9}}", path: "Upstreams.search.Retries", msg: "must be within [0, 5], got 9"},
		{name: "derived field set", yaml: dev + "cookieDomain: evil.com", path: "CookieDomain", msg: "config.yaml:2: CookieDomain: cannot be set, its value is derived"},
		{name: "unparsable public url", yaml: dev + "publicURL: 'http://[::1'", path: "PublicURL", msg: "missing ']' in host"},
		{name: "public url without host", yaml: dev + "publicURL: /api", path: "PublicURL", msg: "has no host, got /api"},
		{name: "integer duration", yaml: dev + "server: {readTimeout: 5}", msg: "cannot unmarshal !!int `5` into time.Duration"},
		{name: "bad duration in env", yaml: dev, env: map[string]string{"WEBSVC_SERVER_READTIMEOUT": "5"}, path: "Server.ReadTimeout", msg: "WEBSVC_SERVER_READTIMEOUT"},
		{name: "bad log level in env", yaml: dev, env: map[string]string{"WEBSVC_LOG_LEVEL": "loud"}, path: "Log.Level", msg: "WEBSVC_LOG_LEVEL"},
		{name: "same listen and admin", yaml: dev + "server: {listen: 127.0.0.1:9090}", path: "Server.AdminListen", msg: "must differ from listen, got 127.0.0.1:9090 (initial)"},
		{name: "bad sample rate", yaml: dev + "telemetry: {sampleRate: 2}", path: "Telemetry.SampleRate", msg: "must be within [0, 1], got 2"},
		{name: "missing tls files", yaml: dev + "server: {tls: {certFile: /nonexistent.crt, keyFile: /nonexistent.key}}", path: "Server.TLS.CertFile", msg: "does not exist, got \"/nonexistent.crt\""},
		{name: "body size with a wrong unit", yaml: dev + "server: {maxBodyBytes: 10MB}", path: "Server.MaxBodyBytes", msg: "config.yaml:2: Server.MaxBodyBytes: invalid size \"10MB\""},
		{name: "proxy without prefix length in env", yaml: dev, env: map[string]string{"WEBSVC_SERVER_TRUSTEDPROXIES": "10.0.0.0/8,10.1.0.0"}, path: "Server.TrustedProxies", msg: "WEBSVC_SERVER_TRUSTEDPROXIES"},
		{name: "cache over http", yaml: dev + "cache: {url: 'http://u:pw@cache'}", path: "Cache.URL", msg: "must use redis or rediss, got http://u:xxxxx@cache (file "},
		{name: "empty cache url", yaml: dev + "cache: {url: ''}", path: "Cache.URL", msg: "empty URL"},
		{name: "short signing key", yaml: dev, env: map[string]string{"WEBSVC_JWT_KEY": "short"}, path: "jwt.Key", msg: "must be at least 32 bytes, got ******** (env WEBSVC_JWT_KEY)"},
		{name: "unreadable key file", yaml: dev + "jwt: {keyFile: /nonexistent.key}", unset: "WEBSVC_JWT_KEY", path: "jwt.KeyFile", msg: `jwt.KeyFile: cannot be read: no such file or directory, got "/nonexistent.key" (file `},
		{name: "no routes", yaml: dev + "routes: []", path: "Routes", msg: "required, but empty (file "},
		{name: "route without path", yaml: dev + "routes: [{upstream: inventory}]", path: "Routes.0.Path", msg: "required"},
		{name: "route to unknown upstream", yaml: dev + "routes: [{path: /, upstream: inventry}]", path: "Routes.0.Upstream", msg: "must be one of the upstreams [inventory], got \"inventry\" (file "},
		{name: "route with unknown method", yaml: dev + "routes: [{path: /, upstream: inventory, methods: [GET, FETCH]}]", path: "Routes.0.Methods", msg: "got [GET FETCH]"},
		{name: "route of a removed upstream", yaml: dev + "upstreams: {inventory: null, search: {url: 'http://s'}}", path: "Routes.0.Upstream", msg: "must be one of the upstreams [search]"},
		{name: "maintenance without an end", yaml: dev, env: map[string]string{"WEBSVC_MAINTENANCE_MESSAGE": "back soon"}, path: "Maintenance.Until", msg: "required, set it in a file or environment variable WEBSVC_MAINTENANCE_UNTIL"},
		{name: "maintenance end without time", yaml: dev + "maintenance: {until: tomorrow}", path: "Maintenance.Until", msg: "cannot parse \"tomorrow\""},
		{name: "key without a value", yaml: dev + "publicURL:", path: "PublicURL", msg: "config.yaml:2: PublicURL: has no value"},
		{name: "feature flags from env are ignored", yaml: dev, env: map[string]string{"WEBSVC_FEATURES": "x"}},
		{name: "typo in env is ignored", yaml: dev, env: map[string]string{"WEBSVC_DATABSE_HOST": "x"}},
		{name: "env for upstream fields is ignored", yaml: dev + "upstreams: {search: {url: 'http://s'}}", env: map[string]string{"WEBSVC_UPSTREAMS_SEARCH_URL": "grpc://x"}},
		{name: "service link on a read field", yaml: dev, env: map[string]string{"WEBSVC_DATABASE_PORT": "tcp://10.0.0.5:5432"}, path: "Database.Port", msg: "environment variable WEBSVC_DATABASE_PORT"},
		{name: "empty secret from env", yaml: dev, env: map[string]string{"DB_PASSWORD": ""}, path: "Database.Password", msg: "required, but empty (env DB_PASSWORD)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setBaseEnv(t)
			t.Setenv("WEBSVC_JWT_KEY", "test-signing-key-0123456789abcdef")
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			if tt.unset != "" {
				unsetEnv(t, tt.unset)
			}
			_, _, err := LoadConfig(writeFile(t, "base.yaml", minimal), writeFile(t, "config.yaml", tt.yaml))
			if tt.msg == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			assertFieldError(t, err, tt.path, tt.msg)
		})
	}
}

func TestLoadConfig_ProdRules(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		env  map[string]string
		msg  string
	}{
		{name: "devMode in prod", yaml: "devMode: true", msg: "DevMode: cannot be enabled in prod, got true (file "},
		{name: "no admin tokens", env: map[string]string{"WEBSVC_ADMINTOKENS": ""}, msg: "AdminTokens: are required in prod, got [] (initial)"},
		{name: "db password in file", yaml: "database: {host: h, name: n, user: u, password: oops}", env: map[string]string{"DB_PASSWORD": ""}, msg: "Database.Password must come from the environment in prod, but is set in "},
		{name: "admin tokens in file", yaml: "adminTokens: [oops]", env: map[string]string{"WEBSVC_ADMINTOKENS": ""}, msg: "AdminTokens must come from the environment"},
		{name: "upstream token in file", yaml: "upstreams: {inventory: {token: oops}}", msg: "Upstreams.inventory.Token must come from the environment"},
		{name: "signing key in file", yaml: "jwt: {key: oops-signing-key-0123456789abcdef}", msg: "jwt.Key must come from the environment in prod, but is set in "},
		{name: "cache password in file", yaml: "cache: {url: 'redis://:oops@cache'}", env: map[string]string{"REDIS_URL": ""}, msg: "Cache.URL must come from the environment in prod, but is set in "},
		{name: "cache without password in file", yaml: "cache: {url: 'redis://cache'}", env: map[string]string{"REDIS_URL": ""}},
		{name: "upstream headers in file", yaml: "upstreams: {inventory: {headers: {X-Client: webservice}}}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prodEnv(t)
			for k, v := range tt.env {
				if v == "" {
					unsetEnv(t, k)
				} else {
					t.Setenv(k, v)
				}
			}
			_, _, err := LoadConfig(writeFile(t, "base.yaml", "environment: prod\n"+minimal), writeFile(t, "config.yaml", tt.yaml))
			if tt.msg == "" && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if tt.msg != "" && (err == nil || !strings.Contains(err.Error(), tt.msg)) {
				t.Errorf("err = %v, want it to contain %q", err, tt.msg)
			}
		})
	}
}

func TestReport_Dev(t *testing.T) {
	setBaseEnv(t)
	_, report, err := LoadConfig("config.yaml", "")
	if err != nil {
		t.Fatal(err)
	}
	want := `Config {
  Environment: "dev" (file config.yaml:2)
  Region: "local" (file config.yaml:3)
  DevMode: true (file config.yaml:4)
  InstanceID: "web-7f9c" (env HOSTNAME)
  PublicURL: http://localhost:8080 (computed)
  CookieDomain: "localhost" (derived)
  Server.Listen: 127.0.0.1:8080 (file config.yaml:7)
  Server.AdminListen: 127.0.0.1:9090 (initial)
  Server.ReadTimeout: 5s (file config.yaml:8)
  Server.WriteTimeout: 15s (file config.yaml:9)
  Server.IdleTimeout: 1m0s (initial)
  Server.ShutdownGrace: 15s (initial)
  Server.MaxHeaderBytes: 1048576 (initial)
  Server.MaxBodyBytes: 4MiB (file config.yaml:10)
  Server.TrustedProxies: [] (initial)
  Server.TLS: <nil> (initial)
  Log.Level: DEBUG (computed)
  Log.Format: "text" (computed)
  Database.Host: "localhost" (file config.yaml:13)
  Database.Port: 5432 (initial)
  Database.Name: "orders" (file config.yaml:14)
  Database.User: "orders_app" (file config.yaml:15)
  Database.Password: ******** (env DB_PASSWORD)
  Database.SSLMode: "disable" (computed)
  Database.MaxOpenConns: 5 (computed)
  Database.ConnMaxLifetime: 30m0s (initial)
  Database.DSN: ******** (derived)
  Cache.URL: redis://localhost:6379/0 (file config.yaml:18)
  Cache.TTL: 5m0s (initial)
  Cache.Timeout: 100ms (initial)
  Cache.Retries: 1 (initial)
  jwt.KeyID: "v1" (initial)
  jwt.KeyFile: "" (initial)
  jwt.Key: ******** (file config.yaml:21)
  Telemetry.OTLPEndpoint: "" (initial)
  Telemetry.SampleRate: 1 (computed)
  Telemetry.Enabled: false (derived)
  Upstreams.inventory.URL: http://localhost:7001 (file config.yaml:25)
  Upstreams.inventory.Timeout: 500ms (file config.yaml:26)
  Upstreams.inventory.Retries: 2 (computed)
  Upstreams.inventory.Token: "" (initial)
  Upstreams.inventory.TokenEnv: "" (initial)
  Upstreams.inventory.Headers: map[] (initial)
  Upstreams.inventory.Host: "localhost:7001" (derived)
  Upstreams.payments.URL: https://payments.sandbox.example.com (file config.yaml:28)
  Upstreams.payments.Timeout: 2s (computed)
  Upstreams.payments.Retries: 0 (file config.yaml:29)
  Upstreams.payments.Token: ******** (file config.yaml:30)
  Upstreams.payments.TokenEnv: "" (initial)
  Upstreams.payments.Headers: ******** (file config.yaml:32)
  Upstreams.payments.Host: "payments.sandbox.example.com" (derived)
  Routes.0.Path: "/v1/stock/" (file config.yaml:35)
  Routes.0.Upstream: "inventory" (file config.yaml:36)
  Routes.0.Methods: [GET] (computed)
  Routes.0.Timeout: 0s (initial)
  Routes.1.Path: "/v1/charges/" (file config.yaml:37)
  Routes.1.Upstream: "payments" (file config.yaml:38)
  Routes.1.Methods: [GET POST] (file config.yaml:39)
  Routes.1.Timeout: 10s (file config.yaml:40)
  Maintenance: <nil> (initial)
  Features: map[legacyExport:false newCheckout:true] (file config.yaml:43)
  CORSOrigins: [http://localhost:3000] (file config.yaml:46)
  AdminTokens: ******** (file config.yaml:47)
  RateLimitRPS: <nil> (initial)
}`
	got := report.String()
	if got != want {
		t.Errorf("String()\n got:\n%s\nwant:\n%s", got, want)
	}
	for _, secret := range []string{"s3cr3t-db", "sandbox-token", "dev-admin-token", "dev-only-signing-key", "webservice"} {
		if strings.Contains(got, secret) {
			t.Errorf("report leaks %q", secret)
		}
	}
}

func TestReport_JSONLogMasksSecrets(t *testing.T) {
	prodEnv(t)
	_, report, err := LoadConfig("config.prod.yaml", "")
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("loaded", "config", logReport(report))
	for _, secret := range []string{"s3cr3t-db", "prod-admin-1", "live-token", "r3dis-pw", "prod-signing-key"} {
		if bytes.Contains(buf.Bytes(), []byte(secret)) {
			t.Errorf("log line leaks %q", secret)
		}
	}
	var line struct {
		Config map[string]struct{ Value, Source, Origin string }
	}
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	if got := line.Config["Upstreams.payments.Token"]; got.Value != "********" || got.Source != "computed" {
		t.Errorf("Upstreams.payments.Token = %+v", got)
	}
	if got := line.Config["Cache.URL"]; got.Value != "rediss://:xxxxx@cache.prod.internal:6380/0" {
		t.Errorf("Cache.URL = %+v, want the password redacted", got)
	}
	if got := line.Config["Database.SSLMode"]; got.Value != "verify-full" || got.Source != "computed" {
		t.Errorf("Database.SSLMode = %+v", got)
	}
}

// unsetEnv removes a variable for the duration of the test; t.Setenv restores it.
func unsetEnv(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	os.Unsetenv(key)
}

func assertFieldError(t *testing.T, err error, path, msg string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected an error containing %q", msg)
	}
	if !strings.Contains(err.Error(), msg) {
		t.Errorf("err = %q, want it to contain %q", err, msg)
	}
	if path == "" {
		return
	}
	fe, ok := errors.AsType[*props.FieldError](err)
	if !ok {
		t.Fatalf("err = %v (%T), want a *props.FieldError", err, err)
	}
	if fe.Path != path {
		t.Errorf("FieldError.Path = %q, want %q", fe.Path, path)
	}
}
