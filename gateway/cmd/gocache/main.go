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
	ociconfig "github.com/arkan/regproxy/internal/config"
	"github.com/arkan/regproxy/internal/fetch"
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
	if err != nil {
		return err
	}
	ociCfg, err := ociconfig.LoadFileOrEnv(cfg.OCI.ConfigFile)
	if err != nil {
		return err
	}
	st, err := store.Open(ociCfg.Store.Root)
	if err != nil {
		return err
	}
	up, err := upstream.New(ociCfg, slog.Default())
	if err != nil {
		return err
	}
	registry := api.NewWithFetcher(st, fetch.New(st, up, ociCfg, slog.Default()), ociCfg, slog.Default(), api.Options{})
	pacmanHandler, err := pacman.New(cfg.Pacman)
	if err != nil {
		return err
	}

	var aptHandler, pypiHandler http.Handler
	if cfg.APT.Backend != "" {
		aptHandler, err = packageproxy.New(
			cfg.APT.Backend, cfg.APT.Prefix, cfg.APT.StripPrefix, "",
		)
		if err != nil {
			return fmt.Errorf("configure apt backend: %w", err)
		}
	}
	if cfg.PyPI.Backend != "" {
		pypiHandler, err = packageproxy.New(
			cfg.PyPI.Backend, cfg.PyPI.Prefix, cfg.PyPI.StripPrefix, cfg.PyPI.OutsideURL,
		)
		if err != nil {
			return fmt.Errorf("configure pypi backend: %w", err)
		}
	}

	handler := gateway.New(gateway.Routes{
		OCI:        registry.Handler(),
		Pacman:     pacmanHandler,
		APT:        aptHandler,
		PyPI:       pypiHandler,
		APTPrefix:  cfg.APT.Prefix,
		PyPIPrefix: cfg.PyPI.Prefix,
	})

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	errCh := make(chan error, 1)
	go func() {
		slog.Info("gateway listening", "addr", cfg.Listen)
		errCh <- srv.ListenAndServe()
	}()
	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
		return nil
	}
}
