// Command webservice is an example HTTP service configured with props.
package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mzcu/props"
)

// version is set with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	base := flag.String("config", "config.yaml", "base configuration file")
	local := flag.String("local", "config.local.yaml", "optional override file, skipped when missing")
	flag.Parse()

	cfg, report, err := LoadConfig(*base, *local)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	cfg.Version = version
	logger := newLogger(cfg.Log)
	logger.Info("configuration loaded", "version", cfg.Version, "config", logReport(report))
	if report.Field(&cfg.PublicURL).Source == props.SourceComputed {
		logger.Info("publicURL not configured, using the per-environment default", "publicURL", cfg.PublicURL.String())
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg, report, logger); err != nil {
		logger.Error("server failed", "err", err)
		os.Exit(1)
	}
}

func newLogger(c Log) *slog.Logger {
	opts := &slog.HandlerOptions{Level: c.Level}
	if c.Format == "text" {
		return slog.New(slog.NewTextHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, opts))
}

func run(ctx context.Context, cfg *Config, report *props.Report, logger *slog.Logger) error {
	api := &http.Server{
		Addr:           cfg.Server.Listen.String(),
		Handler:        apiHandler(cfg, logger),
		ReadTimeout:    cfg.Server.ReadTimeout,
		WriteTimeout:   cfg.Server.WriteTimeout,
		IdleTimeout:    cfg.Server.IdleTimeout,
		MaxHeaderBytes: cfg.Server.MaxHeaderBytes,
	}
	admin := &http.Server{Addr: cfg.Server.AdminListen.String(), Handler: adminHandler(cfg, report)}

	errc := make(chan error, 2)
	go func() {
		logger.Info("api listening", "addr", api.Addr, "tls", cfg.Server.TLS != nil)
		if t := cfg.Server.TLS; t != nil {
			errc <- api.ListenAndServeTLS(t.CertFile, t.KeyFile)
		} else {
			errc <- api.ListenAndServe()
		}
	}()
	go func() {
		logger.Info("admin listening", "addr", admin.Addr)
		errc <- admin.ListenAndServe()
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownGrace)
	defer cancel()
	return errors.Join(api.Shutdown(shutdownCtx), admin.Shutdown(shutdownCtx))
}

func apiHandler(cfg *Config, logger *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("GET /v1/upstreams", func(w http.ResponseWriter, _ *http.Request) {
		for name, u := range cfg.Upstreams {
			fmt.Fprintf(w, "%s %s timeout=%s retries=%d\n", name, u.Host, u.Timeout, u.Retries)
		}
	})
	for _, r := range cfg.Routes {
		proxy := http.TimeoutHandler(forward(cfg.Upstreams[r.Upstream]), cfg.RouteTimeout(r), "upstream timed out")
		for _, method := range r.Methods {
			mux.Handle(method+" "+r.Path, proxy)
		}
	}

	limited := http.MaxBytesHandler(mux, int64(cfg.Server.MaxBodyBytes))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logger.Debug("request", "method", r.Method, "path", r.URL.Path, "client", clientIP(r, cfg.Server.TrustedProxies))
		if m := cfg.Maintenance; m != nil && time.Now().Before(m.Until) && r.URL.Path != "/healthz" {
			w.Header().Set("Retry-After", strconv.Itoa(int(time.Until(m.Until).Seconds())+1))
			http.Error(w, m.Message, http.StatusServiceUnavailable)
			return
		}
		limited.ServeHTTP(w, r)
	})
}

// forward proxies to an upstream with its token and headers.
func forward(u *Upstream) http.Handler {
	return &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(u.URL.URL)
		for name, value := range u.Headers {
			pr.Out.Header.Set(name, value)
		}
		if u.Token != "" {
			pr.Out.Header.Set("Authorization", "Bearer "+u.Token)
		}
	}}
}

// clientIP is the peer's address, or the last X-Forwarded-For entry when the
// peer is a trusted proxy.
func clientIP(r *http.Request, trusted []netip.Prefix) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return r.RemoteAddr
	}
	_, last, _ := strings.CutLast(r.Header.Get("X-Forwarded-For"), ",")
	isTrusted := func(p netip.Prefix) bool { return p.Contains(peer) }
	if last = strings.TrimSpace(last); last != "" && slices.ContainsFunc(trusted, isTrusted) {
		return last
	}
	return host
}

// adminHandler serves the configuration report to holders of an admin token.
func adminHandler(cfg *Config, report *props.Report) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /debug/config", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r, cfg.AdminTokens) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		fmt.Fprintln(w, report)
	})
	return mux
}

func authorized(r *http.Request, tokens []string) bool {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	for _, t := range tokens {
		if subtle.ConstantTimeCompare([]byte(got), []byte(t)) == 1 {
			return true
		}
	}
	return false
}
