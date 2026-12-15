// Command server is the OpenRelay single-binary server: HTTP/WSS signaling,
// embedded web client, health/stats endpoints, SQLite state.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"openrelay/internal/admin"
	"openrelay/internal/autotls"
	"openrelay/internal/config"
	"openrelay/internal/dist"
	"openrelay/internal/firewall"
	"openrelay/internal/httpapi"
	"openrelay/internal/logging"
	"openrelay/internal/metrics"
	"openrelay/internal/netinfo"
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
		cfgPath    = flag.String("config", "", "path to openrelay.yaml (optional; OR_* env vars also apply)")
		listen     = flag.String("listen", "", "override listen address (host:port)")
		dataDir    = flag.String("data", "", "override data directory")
		domain     = flag.String("domain", "", "enable TLS via Let's Encrypt for this domain (comma-separated list allowed)")
		httpAddr   = flag.String("http-addr", "", "plain-HTTP listener for ACME challenges + redirects (default :80, TLS mode only)")
		adminAddr  = flag.String("admin-addr", "", "enable the admin plane on this listener, e.g. 127.0.0.1:9090 (ADR-008)")
		adminQR    = flag.Bool("admin-qr", false, "print the admin TOTP enrollment QR code and exit")
		firewallOn = flag.Bool("install-firewall", false, "add the Windows Firewall inbound rule for the hub port and exit (run elevated; idempotent)")
		showVer    = flag.Bool("version", false, "print version and exit")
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
	if *adminAddr != "" {
		cfg.AdminAddr = *adminAddr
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

	// One-shot firewall installer (roadmap): GPO/WinRM/elevated shell
	// convenience — add the inbound rule for the hub port and exit. The
	// admin panel exposes the same action for GUI operators.
	if *firewallOn {
		port, err := firewall.PortFromAddr(cfg.ListenAddr)
		if err != nil {
			return err
		}
		out, err := firewall.Install(port)
		if out != "" {
			fmt.Println(out)
		}
		if err != nil {
			return fmt.Errorf("firewall rule for port %d: %w (run elevated?)", port, err)
		}
		log.Info("firewall rule installed", "port", port)
		return nil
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
	// Session audit (ADR-008 follow-up): agent-reported finished sessions
	// land in the store. A lost report (agent offline mid-close, old
	// agent) only under-reports the trail; nothing blocks the media path.
	hub.SetReportSink(func(rp signaling.SessionReportPayload) {
		if err := st.InsertSession(context.Background(), store.SessionRecord{
			DeviceID:    rp.Device,
			Controller:  rp.Controller,
			Transport:   rp.Transport,
			StartedAt:   rp.StartedAt,
			EndedAt:     rp.EndedAt,
			DurationMS:  rp.DurationMS,
			BytesTX:     rp.BytesTX,
			InputEvents: rp.InputEvents,
			InputBad:    rp.InputBad,
			Actions:     rp.Actions,
			Transfers:   rp.Transfers,
			Terms:       rp.Terms,
			Audios:      rp.Audios,
		}); err != nil {
			log.Warn("session audit insert failed", "device", rp.Device, "err", err)
		}
	})

	// Admin plane (ADR-008 + first-run setup): a fresh data dir lands in
	// setup mode — no secret exists, the web wizard at /admin/ creates
	// the admin account (login, password, TOTP enrollment). Data dirs
	// from pre-account versions keep code-only login ("legacy"); -admin-qr
	// prints the active enrollment sheet on demand. The plane lives under
	// the main listener at /admin/ (auth-gated); the dedicated -admin-addr
	// listener stays available for operators who want it isolated.
	// HubURL is how the TARGET hosts reach this hub (LAN IP or domain) —
	// it lands inside the remote-deploy install script (ADR-014) and must
	// never be a loopback address.
	hubPort, err := firewall.PortFromAddr(cfg.ListenAddr)
	if err != nil {
		return err
	}
	adminSrv, _, err := admin.New(context.Background(), admin.Deps{
		Store: st, Log: log, Hub: hub, HubURL: advertisedHubURL(cfg),
		Firewall: firewall.Install, HubPort: hubPort,
	})
	if err != nil {
		return fmt.Errorf("admin plane: %w", err)
	}
	// Controller access (ADR-012): the admin secret also mints/verifies
	// the controller tokens that replace the per-device view password.
	hub.SetControllerTokenVerifier(adminSrv.ValidControllerToken)
	if *adminQR {
		if adminSrv.Mode() == "setup" {
			log.Warn("-admin-qr: setup incomplete - open /admin/ in the browser and create the admin account first")
		} else if err := adminSrv.PrintOnboarding(os.Stdout); err != nil {
			log.Warn("admin enrollment QR render failed", "err", err)
		}
		return nil
	}
	var adminHTTP *http.Server
	if cfg.AdminAddr != "" {
		adminHTTP = &http.Server{
			Addr:              cfg.AdminAddr,
			Handler:           adminSrv.Handler(),
			ReadHeaderTimeout: 5 * time.Second,
		}
		log.Info("admin plane enabled", "addr", cfg.AdminAddr, "ui", "http://"+cfg.AdminAddr+"/admin/")
	}

	handler := httpapi.NewRouter(httpapi.Deps{
		Hub:      hub,
		Metrics:  met,
		Registry: st,
		// The admin secret both mints controller tokens (ADR-012) and
		// authorizes reads of the public controller API (ADR-015):
		// anonymous visitors get nothing.
		ControllerAuth: adminSrv,
		Authorize:      adminSrv,
		WSLimit:        wsLimit,
		Dist:           dist.FS(),
	})
	root := http.NewServeMux()
	root.Handle("/admin", adminSrv.Handler())
	root.Handle("/admin/", adminSrv.Handler())
	root.Handle("/", handler)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if !tlsMode {
		srv := &http.Server{
			Addr:              cfg.ListenAddr,
			Handler:           root,
			ReadHeaderTimeout: 5 * time.Second,
		}
		errCh := make(chan error, 2)
		go func() {
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}()
		startAdmin(adminHTTP, errCh)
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
		stopAdmin(adminHTTP, shutdownCtx, log)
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
		Handler:           root,
		ReadHeaderTimeout: 5 * time.Second,
		TLSConfig:         autotls.TLSConfig(mgr),
	}
	httpSrv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           autotls.HTTPHandler(mgr),
		ReadHeaderTimeout: 5 * time.Second,
	}

	errCh := make(chan error, 3)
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
	startAdmin(adminHTTP, errCh)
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
	stopAdmin(adminHTTP, shutdownCtx, log)
	log.Info("stopped")
	return nil
}

// startAdmin serves the admin plane in the background when enabled.
func startAdmin(srv *http.Server, errCh chan error) {
	if srv == nil {
		return
	}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("admin server: %w", err)
		}
	}()
}

// stopAdmin shuts the admin plane down when enabled.
func stopAdmin(srv *http.Server, shutdownCtx context.Context, log *slog.Logger) {
	if srv == nil {
		return
	}
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Warn("graceful shutdown incomplete", "listener", "admin", "err", err)
	}
}

// advertisedHubURL builds the hub's URL as TARGET hosts reach it —
// domain (TLS mode) or the primary LAN IP plus the main listen port.
// Loopback addresses are useless inside a deploy script executed on
// another machine; the LAN IP fallback keeps single-box LAN setups
// working without configuration.
func advertisedHubURL(cfg config.Config) string {
	scheme, defaultPort := "http", "80"
	if cfg.Domain != "" {
		return "https://" + cfg.Domain
	}
	host := netinfo.LANIP()
	if host == "" {
		host = "127.0.0.1"
	}
	_, port, err := net.SplitHostPort(cfg.ListenAddr)
	if err != nil || port == "" {
		port = "8080"
	}
	if port != defaultPort {
		host += ":" + port
	}
	return scheme + "://" + host
}
