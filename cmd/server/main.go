// Command server is the OpenRelay single-binary server: HTTP/WSS signaling,
// embedded web client, health/stats endpoints, SQLite state.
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
	"path/filepath"
	"syscall"
	"time"

	"openrelay/internal/config"
	"openrelay/internal/httpapi"
	"openrelay/internal/logging"
	"openrelay/internal/metrics"
	"openrelay/internal/signaling"
	"openrelay/internal/store"
	"openrelay/internal/version"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "openrelay-server:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		cfgPath = flag.String("config", "", "path to openrelay.yaml (optional; OR_* env vars also apply)")
		listen  = flag.String("listen", "", "override listen address (host:port)")
		dataDir = flag.String("data", "", "override data directory")
		showVer = flag.Bool("version", false, "print version and exit")
	)
	flag.Parse()
	if *showVer {
		fmt.Println("openrelay-server", version.String())
		return nil
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if *listen != "" {
		cfg.ListenAddr = *listen
	}
	if *dataDir != "" {
		cfg.DataDir = *dataDir
	}
	if err := cfg.Validate(); err != nil {
		return err
	}

	log := logging.New(cfg.LogLevel, cfg.LogFile)
	slog.SetDefault(log)
	log.Info("starting openrelay-server",
		"version", version.String(), "listen", cfg.ListenAddr, "data_dir", cfg.DataDir)

	st, err := store.Open(filepath.Join(cfg.DataDir, "openrelay.db"))
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	met := metrics.New()
	hub := signaling.NewHub(st, met, log)

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           httpapi.NewRouter(httpapi.Deps{Hub: hub, Metrics: met, Registry: st}),
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
		log.Info("shutdown signal received")
	case err := <-errCh:
		return fmt.Errorf("http server: %w", err)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Warn("graceful shutdown incomplete", "err", err)
	}
	log.Info("stopped")
	return nil
}
