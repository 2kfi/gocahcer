// Command regproxy is an OCI pull-through cache that is itself a registry.
//
// It serves clients from a local content-addressed store and fetches from
// upstream registries only on a cache miss. Locally pushed images land in the
// same store and are served to every other client. See README.md for design.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/arkan/regproxy/internal/api"
	"github.com/arkan/regproxy/internal/auth"
	"github.com/arkan/regproxy/internal/config"
	"github.com/arkan/regproxy/internal/fetch"
	"github.com/arkan/regproxy/internal/gc"
	"github.com/arkan/regproxy/internal/metrics"
	"github.com/arkan/regproxy/internal/store"
	"github.com/arkan/regproxy/internal/upstream"
)

// version is overridable at build time with -ldflags "-X main.version=...".
var version = "dev"

// buildDate is injected the same way.
var buildDate = "unknown"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "htpasswd" {
		if err := runHtpasswd(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

// runHtpasswd generates or updates an htpasswd file.
//
// Ships with the binary so an operator does not need htpasswd(1) installed,
// which is frequently not present in a minimal container.
func runHtpasswd(args []string) error {
	fs := flag.NewFlagSet("htpasswd", flag.ExitOnError)
	cost := fs.Int("cost", 10, "bcrypt cost")
	out := fs.String("o", "", "htpasswd file to write (default: stdout)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fs.Usage()
		return errors.New("usage: regproxy htpasswd [-o file] <user>...")
	}

	entries := make(map[string]string, len(rest))
	for _, name := range rest {
		fmt.Printf("password for %s: ", name)
		pass, err := readPassword()
		if err != nil {
			return err
		}
		entries[name] = pass
	}

	body, err := auth.GenerateHtpasswd(entries, *cost)
	if err != nil {
		return err
	}

	if *out == "" {
		os.Stdout.Write(body)
		return nil
	}
	// 0600: the file is a credential store.
	if err := os.WriteFile(*out, body, 0o600); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "wrote %d account(s) to %s\n", len(entries), *out)
	return nil
}

func run() error {
	var (
		configPath  = flag.String("config", "regproxy.yaml", "path to the configuration file")
		listen      = flag.String("listen", "", "override listen address")
		root        = flag.String("root", "", "override store root directory")
		logLevel    = flag.String("log-level", "info", "debug, info, warn or error")
		showVersion = flag.Bool("version", false, "print version and exit")
		validate    = flag.Bool("validate", false, "validate the configuration and exit")
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("regproxy %s (built %s, %s %s/%s)\n",
			version, buildDate, runtime.Version(), runtime.GOOS, runtime.GOARCH)
		return nil
	}

	var level slog.Level
	if err := level.UnmarshalText([]byte(*logLevel)); err != nil {
		return fmt.Errorf("invalid -log-level %q: %w", *logLevel, err)
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))

	cfg, err := config.LoadFileOrEnv(*configPath)
	if err != nil {
		return err
	}
	// Flags win over the file and the environment, so a one-off run can be
	// redirected without editing anything.
	if *listen != "" {
		cfg.Listen = *listen
	}
	if *root != "" {
		cfg.Store.Root = *root
	}
	if *validate {
		fmt.Println("configuration is valid")
		return nil
	}

	st, err := store.Open(cfg.Store.Root)
	if err != nil {
		return fmt.Errorf("open store at %s: %w", cfg.Store.Root, err)
	}

	metricsCollector := metrics.New(st)

	up, err := upstream.New(cfg, slog.Default(), metricsCollector)
	if err != nil {
		return fmt.Errorf("build upstream client: %w", err)
	}

	// Write authentication.
	//
	// A missing or unreadable htpasswd file must not stop the server. Reads
	// work regardless of auth configuration, and a container image legitimately
	// ships pointing at a path the operator mounts later. Crashing here would
	// take down working pulls over an unrelated problem.
	//
	// The failure direction is what matters: an unusable auth file disables
	// writes rather than opening them. Nobody can publish; everybody can pull.
	authn := auth.Disabled()
	if cfg.Auth.HtpasswdFile != "" {
		loaded, err := auth.New(cfg.Auth.HtpasswdFile)
		switch {
		case err == nil:
			authn = loaded
		case errors.Is(err, os.ErrNotExist):
			slog.Warn("htpasswd file not found; write access is disabled",
				"path", cfg.Auth.HtpasswdFile,
				"hint", "mount it, or leave auth.htpasswd_file unset to run read-only")
		default:
			slog.Error("could not read htpasswd; write access is disabled",
				"path", cfg.Auth.HtpasswdFile, "err", err)
		}
	}

	if authn.Enabled() {
		slog.Info("write access enabled", "htpasswd", cfg.Auth.HtpasswdFile)
	} else {
		slog.Warn("write access is disabled: no usable accounts are configured",
			"hint", "run 'regproxy htpasswd -o /etc/regproxy/htpasswd <user>' and set auth.htpasswd_file")
	}

	registry := api.NewWithFetcher(
		st,
		fetch.New(st, up, cfg, slog.Default(), metricsCollector),
		cfg,
		slog.Default(),
		api.Options{Auth: authn, Metrics: metricsCollector},
	)
	handler := registry.Handler()

	srv := &http.Server{
		Addr:    cfg.Listen,
		Handler: handler,
		// No write timeout: a large blob upload or a slow client must not be
		// cut off mid-transfer. Read timeouts would have the same effect.
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          stdlibErrorLog(),
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Prometheus on its own listener, so metrics are never exposed on the
	// registry port.
	if cfg.Metrics.Listen != "" {
		mux := http.NewServeMux()
		mux.Handle("/metrics", metricsCollector.Handler())
		go func() {
			slog.Info("metrics listening", "addr", cfg.Metrics.Listen)
			if err := http.ListenAndServe(cfg.Metrics.Listen, mux); err != nil {
				slog.Error("metrics server stopped", "err", err)
			}
		}()
	}

	// Background garbage collection. Safe against live traffic: the collector
	// never touches a blob a manifest references or a blob being streamed.
	collector := gc.New(st, cfg, slog.Default(), metricsCollector)
	if cfg.GCInterval > 0 {
		go collector.CollectForever(ctx)
		slog.Info("garbage collection enabled",
			"interval", cfg.GCInterval, "size_cap", cfg.Store.MaxSize)
	} else {
		slog.Info("garbage collection disabled")
	}

	// Persist the access table periodically. Doing it only at shutdown would
	// lose eviction history on an unclean stop, and doing it per request would
	// put an fsync on the hot path.
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := st.SaveAccess(); err != nil {
					slog.Warn("could not persist access table", "err", err)
				}
			}
		}
	}()

	// Expire stale upload sessions. A client that abandons an upload would
	// otherwise leave its temporary file on disk forever.
	go func() {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				registry.SweepUploads()
			}
		}
	}()

	errCh := make(chan error, 1)
	go func() {
		slog.Info("regproxy listening",
			"addr", cfg.Listen, "root", cfg.Store.Root, "version", version)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		slog.Info("shutting down")
		// Drain in-flight requests so a restart does not abort someone's pull.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
		if err := <-errCh; err != nil {
			return err
		}
		// Let in-flight tag-index writes finish and save the access table, so a
		// restart begins from a complete picture.
		st.Flush()
		slog.Info("shutdown complete")
		return nil
	}
}

// stdlibErrorLog routes net/http's internal error logger through slog.
func stdlibErrorLog() *log.Logger {
	return slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn)
}
