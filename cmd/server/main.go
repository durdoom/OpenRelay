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

	"openrelay/internal/autotls"
	"openrelay/internal/config"
	"openrelay/internal/httpapi"
	"openrelay/internal/logging"
	"openrelay/internal/metrics"
	"openrelay/internal/ratelimit"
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
		cfgPath  = flag.String("config", "", "path to openrelay.yaml (optional; OR_* env vars also apply)")
		listen   = flag.String("listen", "", "override listen address (host:port)")
		dataDir  = flag.String("data", "", "override data directory")
		domain   = flag.String("domain", "", "enable TLS via Let's Encrypt for this domain (comma-separated list allowed)")
		httpAddr = flag.String("http-addr", "", "plain-HTTP listener for ACME challenges + redirects (default :80, TLS mode only)")
		showVer  = flag.Bool("version", false, "print version and exit")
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
	if *domain != "" {
		cfg.Domain = *domain
	}
	if *httpAddr != "" {
		cfg.HTTPAddr = *httpAddr
	}
	if err := cfg.Validate(); err != nil {
		return err
	}

	log := logging.New(cfg.LogLevel, cfg.LogFile)
	slog.SetDefault(log)

	// TLS mode (ADR-007): with a domain set and no explicit listener,
	// move the main listener off the dev default :8080 to :443.
	tlsMode := cfg.Domain != ""
	if tlsMode && cfg.ListenAddr == config.Defaults().ListenAddr {
		cfg.ListenAddr = ":443"
		log.Info("TLS mode: main listener switched to :443 (set listen_addr to override)")
	}
	if cfg.ACMECacheDir == "" {
		cfg.ACMECacheDir = filepath.Join(cfg.DataDir, "acme")
	}
	var wsLimit *ratelimit.Limiter
	if cfg.WSRatePerMin > 0 {
		wsLimit = ratelimit.New(cfg.WSRatePerMin, cfg.WSBurst, nil)
		go func() {
			for range time.Tick(10 * time.Minute) {
				wsLimit.Prune(time.Hour)
			}
		}()
	}
	log.Info("starting openrelay-server",
		"version", version.String(), "listen", cfg.ListenAddr, "data_dir", cfg.DataDir,
		"tls", tlsMode, "ws_rate", map[bool]int{true: cfg.WSRatePerMin, false: 0}[wsLimit != nil])

	st, err := store.Open(filepath.Join(cfg.DataDir, "openrelay.db"))
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	met := metrics.New()
	hub := signaling.NewHub(st, met, log)

	handler := httpapi.NewRouter(httpapi.Deps{Hub: hub, Metrics: met, Registry: st, WSLimit: wsLimit})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if !tlsMode {
		srv := &http.Server{
			Addr:              cfg.ListenAddr,
			Handler:           handler,
			ReadHeaderTimeout: 5 * time.Second,
		}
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

	// TLS mode: main TLS listener + plain HTTP (ACME challenge, redirect).
	mgr, err := autotls.New(cfg.Domain, cfg.ACMECacheDir, log)
	if err != nil {
		return fmt.Errorf("autocert: %w", err)
	}
	tlsSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		TLSConfig:         autotls.TLSConfig(mgr),
	}
	httpSrv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           autotls.HTTPHandler(mgr),
		ReadHeaderTimeout: 5 * time.Second,
	}

	errCh := make(chan error, 2)
	go func() {
		if err := tlsSrv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("tls server: %w", err)
		}
	}()
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("http server: %w", err)
		}
	}()
	log.Info("TLS listeners up",
		"tls", cfg.ListenAddr, "http", cfg.HTTPAddr, "http_redirects_to", "https")

	select {
	case <-ctx.Done():
		log.Info("shutdown signal received")
	case err := <-errCh:
		return err
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	shutdown := func(s *http.Server, name string) {
		if err := s.Shutdown(shutdownCtx); err != nil {
			log.Warn("graceful shutdown incomplete", "listener", name, "err", err)
		}
	}
	shutdown(tlsSrv, "tls")
	shutdown(httpSrv, "http")
	log.Info("stopped")
	return nil
}
