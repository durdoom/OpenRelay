// Command agent is the OpenRelay host agent: persistent identity, the
// signaling session (ADR-001), key-authenticated device registration
// (ADR-005), view streaming (ADR-003) and input execution (ADR-004).
// View access is gated by the hub: controllers need an admin-minted
// token (ADR-012) — the per-device password is retired.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"time"

	"openrelay/agent/capture"
	"openrelay/agent/client"
	"openrelay/agent/clipboard"
	"openrelay/agent/files"
	"openrelay/agent/identity"
	"openrelay/agent/input"
	"openrelay/agent/session"
	"openrelay/agent/worker"
	"openrelay/internal/logging"
	"openrelay/internal/netinfo"
	"openrelay/internal/signaling"
	"openrelay/internal/version"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "openrelay-agent:", err)
		os.Exit(1)
	}
}

// effectiveLogFile picks the log mirror target: explicit flag wins;
// as a Windows service stderr is invisible, so default to a file in
// the state directory.
func effectiveLogFile(flagValue, stateDir string) string {
	if flagValue != "" {
		return flagValue
	}
	if runningAsService() {
		return filepath.Join(stateDir, "agent.log")
	}
	return ""
}

func run() error {
	var (
		server      = flag.String("server", "", "signaling URL, e.g. ws://host:8080/ws (env OR_AGENT_SERVER)")
		stateDir    = flag.String("state", "", "agent state directory (default ./agent-state; env OR_AGENT_STATE)")
		name        = flag.String("name", "", "device name (default hostname; env OR_AGENT_NAME)")
		logLevel    = flag.String("log-level", "info", "debug|info|warn|error")
		logFile     = flag.String("log-file", "", "log file (default <state>/agent.log when running as a Windows service)")
		fps         = flag.Int("fps", 15, "screen capture frame rate")
		quality     = flag.Int("jpeg-quality", 70, "JPEG quality 1..100 (floors adaptively under congestion)")
		maxWidth    = flag.Int("max-width", 1920, "downscale frames wider than this before encoding (0 = native resolution)")
		mode        = flag.String("mode", signaling.ModeAssisted, "device mode: managed or assisted (ADR-004)")
		allowInput  = flag.Bool("allow-input", false, "enable input control on an ASSISTED host (managed hosts always have it)")
		filesOn     = flag.Bool("files", true, "serve the file-transfer channel (uploads/downloads in <state>/Transfers, ADR-009)")
		maxTransMB  = flag.Int("max-transfer-mb", 2048, "per-file transfer size cap in MiB")
		termShell   = flag.String("term", "powershell.exe -NoProfile", "shell command line for the terminal channel, \"\" disables it (ADR-009)")
		audioOn     = flag.Bool("audio", true, "serve the audio channel (loopback of the host's playback, ADR-009)")
		previewsOn  = flag.Bool("previews", true, "serve device-list preview thumbnails (small periodic screenshots on admin demand)")
		maxSession  = flag.Float64("max-session-min", 0, "hard-end every view session after this many minutes (0 = unlimited, ADR-013)")
		idleMin     = flag.Float64("idle-min", 0, "end sessions idle (no controller input/actions) for this many minutes (0 = off, ADR-013)")
		showVer     = flag.Bool("version", false, "print version and exit")
		supervised  = flag.Bool("supervised", false, "set by the service supervisor: a binary self-update may swap and exit, knowing we will be restarted")
		updateDelay = flag.Duration("update-delay", 0, "override the auto-update initial delay (tests; default 2-5 min, then hourly)")
		capWorker   = flag.Bool("capture-worker", false, "set by the spawn service: serve one capture-helper pipe (session targeting)")
		parentPipe  = flag.String("parent", "", "capture-worker: the parent's GUID-named pipe to serve")
	)
	flag.Parse()
	if *showVer {
		fmt.Println("openrelay-agent", version.String())
		return nil
	}
	// Physical desktop coordinates everywhere (multi-monitor): without
	// per-monitor awareness a scaled rig reports a DPI-virtualized
	// desktop and the DXGI capture fast path never engages.
	capture.DeclareDPIAwareness()
	// Capture-worker mode (session targeting): a helper process placed
	// inside a foreign login session by the service; it serves exactly
	// one parent pipe and exits when the pipe closes (EOF).
	if *capWorker {
		if *parentPipe == "" {
			return fmt.Errorf("-parent is required in capture-worker mode")
		}
		return worker.RunCaptureWorker(*parentPipe, logging.New(*logLevel, *logFile))
	}
	if *server == "" {
		*server = os.Getenv("OR_AGENT_SERVER")
	}
	if *stateDir == "" {
		*stateDir = os.Getenv("OR_AGENT_STATE")
	}
	if *name == "" {
		*name = os.Getenv("OR_AGENT_NAME")
	}
	if *server == "" {
		return fmt.Errorf("-server is required (or OR_AGENT_SERVER)")
	}
	if *stateDir == "" {
		*stateDir = "./agent-state"
	}
	if *name == "" {
		h, err := os.Hostname()
		if err != nil {
			return fmt.Errorf("hostname: %w", err)
		}
		*name = h
	}

	if runningAsService() {
		// Session 0 has no desktop: capture and input only work from the
		// interactive session, so the service supervises a child agent
		// process placed in the console session (see supervisor_windows.go).
		svcLog := logging.New(*logLevel, filepath.Join(*stateDir, "service.log"))
		svcLog.Info("supervisor starting", "version", version.String(), "server", *server)
		// Spawn service (session targeting): answers the console child's
		// requests to place capture helpers in foreign login sessions.
		go serveSpawns(filepath.Join(*stateDir, "worker.log"), svcLog)
		err := runAsService(func(ctx context.Context) error {
			e := supervise(ctx, effectiveLogFile(*logFile, *stateDir), svcLog)
			svcLog.Info("supervisor stopped", "reason", fmt.Sprint(e))
			return e
		})
		return err
	}

	log := logging.New(*logLevel, effectiveLogFile(*logFile, *stateDir))
	id, err := identity.LoadOrCreate(*stateDir, *name)
	if err != nil {
		return err
	}

	// View access (ADR-012): the hub only relays offers from controllers
	// holding an admin-minted token, so the agent verifies no password —
	// the argon2id device password and password.json are retired.
	if *mode != signaling.ModeManaged && *mode != signaling.ModeAssisted {
		return fmt.Errorf("-mode must be %q or %q", signaling.ModeManaged, signaling.ModeAssisted)
	}
	injector := input.NewInjector()
	if injector == nil {
		log = log.With("input", "unavailable on this platform")
	}
	inputEnabled := injector != nil && (*mode == signaling.ModeManaged || *allowInput)
	if *maxTransMB < 1 {
		return fmt.Errorf("-max-transfer-mb must be >= 1")
	}
	var filesStore *files.Store
	if *filesOn {
		filesStore = files.NewStore(filepath.Join(*stateDir, "Transfers"), int64(*maxTransMB)<<20)
	}
	mgr := session.NewManager(session.Config{
		FPS:           *fps,
		Quality:       *quality,
		MaxWidth:      *maxWidth,
		Log:           log,
		Injector:      injector,
		Integrity:     integrityLevel(),
		Files:         filesStore,
		TermShell:     *termShell,
		Mode:          *mode,
		AllowInput:    *allowInput,
		Audio:         audioProvider(*audioOn),
		Clipboard:     clipboard.New(),
		DeviceID:      id.DeviceID,
		MaxSessionDur: time.Duration(*maxSession * float64(time.Minute)),
		IdleTimeout:   time.Duration(*idleMin * float64(time.Minute)),
		// Session targeting: spawn capture helpers inside foreign login
		// sessions on explicit-session offers (nil off Windows).
		Helper: session.NewHelperSpawner(log),
	})

	log.Info("agent starting",
		"version", version.String(), "server", *server, "device", id.DeviceID, "name", id.Name,
		"mode", *mode, "input", map[bool]string{true: "enabled", false: "disabled"}[inputEnabled],
		"files", map[bool]string{true: filesStore.Dir(), false: "disabled"}[filesStore != nil],
		"term", map[bool]string{true: "enabled", false: "disabled"}[*termShell != ""],
		"max-session-min", *maxSession, "idle-min", *idleMin)
	// Integrity matters for input: UIPI silently drops SendInput into
	// elevated targets from a medium-IL process.
	log.Info("process integrity",
		"il", integrityLevel(), "elevated", tokenElevated(),
		"elevated-input", map[bool]string{true: "works", false: "blocked-into-elevated"}[tokenElevated()])

	var previewFn func() ([]byte, error)
	if *previewsOn {
		previewFn = func() ([]byte, error) { return capture.Thumbnail(capture.ThumbWidth, capture.ThumbQuality) }
	}
	run := func(ctx context.Context) error {
		return client.New(client.Options{
			ServerURL: *server,
			Identity:  id,
			Platform:  runtime.GOOS,
			Mode:      *mode,
			WoLMAC:    netinfo.PrimaryMAC(),
			Logins:    session.LoginSessions(),
			Log:       log,
			Manager:   mgr,
			Preview:   previewFn,
		}).Run(ctx)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	// Auto-update poll (ADR-011) rides the same lifetime as the client:
	// unsupervised Windows runs only report available updates, supervised
	// ones (service child, systemd/launchd) swap the binary and exit.
	sup := *supervised || runtime.GOOS != "windows"
	if *updateDelay > 0 {
		updateInitialDelay, updateInitialSpread = *updateDelay, 0
	}
	startUpdater(ctx, *server, filepath.Dir(exePath()), sup, log)
	return run(ctx)
}

// exePath resolves this binary's directory: update downloads land there
// so the final swap stays a same-volume rename.
func exePath() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return exe
}
