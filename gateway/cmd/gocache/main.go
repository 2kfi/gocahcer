// Command gocache is the unified pull-through caching gateway.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/arkan/regproxy/gateway/internal/config"
	"github.com/arkan/regproxy/gateway/internal/gateway"
	"github.com/arkan/regproxy/gateway/internal/packageproxy"
	"github.com/arkan/regproxy/gateway/internal/pacman"
	"github.com/arkan/regproxy/internal/api"
	"github.com/arkan/regproxy/internal/auth"
	ociconfig "github.com/arkan/regproxy/internal/config"
	"github.com/arkan/regproxy/internal/fetch"
	"github.com/arkan/regproxy/internal/gc"
	"github.com/arkan/regproxy/internal/metrics"
	"github.com/arkan/regproxy/internal/store"
	"github.com/arkan/regproxy/internal/upstream"
)

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", "gocache.yaml", "unified gateway configuration")
	flag.Parse()

	cfg, err := config.LoadFile(*configPath)
	if err != nil { return err }
	ociCfg, err := ociconfig.LoadFileOrEnv(cfg.OCI.ConfigFile)
	if err != nil { return err }
	st, err := store.Open(ociCfg.Store.Root)
	if err != nil { return err }
	defer st.Flush()

	metricsCollector := metrics.New(st)
	up, err := upstream.New(ociCfg, slog.Default(), metricsCollector)
	if err != nil { return err }

	// The unified server uses the same fail-closed write-authentication policy
	// as the standalone OCI server. A missing or unreadable htpasswd file keeps
	// pulls available but disables pushes.
	authn := auth.Disabled()
	if ociCfg.Auth.HtpasswdFile != "" {
		loaded, loadErr := auth.New(ociCfg.Auth.HtpasswdFile)
		switch {
		case loadErr == nil:
			authn = loaded
		case errors.Is(loadErr, os.ErrNotExist):
			slog.Warn("htpasswd file not found; OCI write access is disabled",
				"path", ociCfg.Auth.HtpasswdFile)
		default:
			slog.Error("could not read htpasswd; OCI write access is disabled",
				"path", ociCfg.Auth.HtpasswdFile, "err", loadErr)
		}
	}
	if authn.Enabled() {
		slog.Info("OCI write access enabled", "htpasswd", ociCfg.Auth.HtpasswdFile)
	} else {
		slog.Warn("OCI write access is disabled: no usable accounts are configured")
	}

	registry := api.NewWithFetcher(
		st,
		fetch.New(st, up, ociCfg, slog.Default(), metricsCollector),
		ociCfg,
		slog.Default(),
		api.Options{Auth: authn, Metrics: metricsCollector},
	)
	pacmanHandler, err := pacman.New(cfg.Pacman)
	if err != nil { return err }

	var aptHandler, pypiHandler http.Handler
	if cfg.APT.Backend != "" {
		aptHandler, err = packageproxy.New(cfg.APT.Backend, cfg.APT.Prefix, cfg.APT.StripPrefix, "")
		if err != nil { return fmt.Errorf("configure apt backend: %w", err) }
	}
	if cfg.PyPI.Backend != "" {
		pypiHandler, err = packageproxy.New(cfg.PyPI.Backend, cfg.PyPI.Prefix, cfg.PyPI.StripPrefix, cfg.PyPI.OutsideURL)
		if err != nil { return fmt.Errorf("configure pypi backend: %w", err) }
	}

	handler := gateway.New(gateway.Routes{
		OCI: registry.Handler(), Pacman: pacmanHandler,
		APT: aptHandler, PyPI: pypiHandler,
		APTPrefix: cfg.APT.Prefix, PyPIPrefix: cfg.PyPI.Prefix,
	})

	srv := &http.Server{
		Addr: cfg.Listen, Handler: handler,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout: 120 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Keep the operational services enabled in the unified gateway too: without
	// this collector, the configured OCI store size and age limits are ignored.
	collector := gc.New(st, ociCfg, slog.Default(), metricsCollector)
	if ociCfg.GCInterval > 0 {
		go collector.CollectForever(ctx)
		slog.Info("OCI garbage collection enabled", "interval", ociCfg.GCInterval, "size_cap", ociCfg.Store.MaxSize)
	} else {
		slog.Info("OCI garbage collection disabled")
	}

	// Access history is persisted off the request path and flushed at shutdown.
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done(): return
			case <-ticker.C:
				if err := st.SaveAccess(); err != nil {
					slog.Warn("could not persist OCI access table", "err", err)
				}
			}
		}
	}()

	// Abandoned upload sessions must not leave temporary files indefinitely.
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done(): return
			case <-ticker.C: registry.SweepUploads()
			}
		}
	}()

	// Metrics stay on their separate listener, matching the standalone server.
	if ociCfg.Metrics.Listen != "" {
		mux := http.NewServeMux()
		mux.Handle("/metrics", metricsCollector.Handler())
		go func() {
			slog.Info("metrics listening", "addr", ociCfg.Metrics.Listen)
			if err := http.ListenAndServe(ociCfg.Metrics.Listen, mux); err != nil {
				slog.Error("metrics server stopped", "err", err)
			}
		}()
	}

	errCh := make(chan error, 1)
	go func() {
		slog.Info("gateway listening", "addr", cfg.Listen)
		errCh <- srv.ListenAndServe()
	}()
	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) { return nil }
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
		// Wait for asynchronous tag-index writes and save access history.
		st.Flush()
		return nil
	}
}
