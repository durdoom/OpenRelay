// Command agent is the OpenRelay host agent. M0 scope: persistent identity
// and the signaling session; M1 adds view-only screen streaming; M3
// hardens access with argon2id device passwords and key-authenticated
// registration (ADR-005).
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"

	"openrelay/agent/client"
	"openrelay/agent/clipboard"
	"openrelay/agent/files"
	"openrelay/agent/identity"
	"openrelay/agent/input"
	"openrelay/agent/passcred"
	"openrelay/agent/session"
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
		password    = flag.String("password", "", "device password for view sessions (default: generated once, stored in <state>/password.json)")
		pin         = flag.String("pin", "", "deprecated alias for -password")
		fps         = flag.Int("fps", 15, "screen capture frame rate")
		quality     = flag.Int("jpeg-quality", 70, "JPEG quality 1..100 (floors adaptively under congestion)")
		maxWidth    = flag.Int("max-width", 1920, "downscale frames wider than this before encoding (0 = native resolution)")
		mode        = flag.String("mode", signaling.ModeAssisted, "device mode: managed or assisted (ADR-004)")
		allowInput  = flag.Bool("allow-input", false, "enable input control on an ASSISTED host (managed hosts always have it)")
		filesOn     = flag.Bool("files", true, "serve the file-transfer channel (uploads/downloads in <state>/Transfers, ADR-009)")
		maxTransMB  = flag.Int("max-transfer-mb", 2048, "per-file transfer size cap in MiB")
		termShell   = flag.String("term", "powershell.exe -NoProfile", "shell command line for the terminal channel, \"\" disables it (ADR-009)")
		audioOn     = flag.Bool("audio", true, "serve the audio channel (loopback of the host's playback, ADR-009)")
		showVer     = flag.Bool("version", false, "print version and exit")
		supervised  = flag.Bool("supervised", false, "set by the service supervisor: a binary self-update may swap and exit, knowing we will be restarted")
		updateDelay = flag.Duration("update-delay", 0, "override the auto-update initial delay (tests; default 2-5 min, then hourly)")
	)
	flag.Parse()
	if *showVer {
		fmt.Println("openrelay-agent", version.String())
		return nil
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
		err := runAsService(func(ctx context.Context) error {
			e := supervise(ctx, effectiveLogFile(*logFile, *stateDir))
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

	// Device password (ADR-005): explicit flag wins (and is persisted so
	// restarts keep it), otherwise load-or-generate from password.json.
	var pw, pwHash, pwSource string
	switch {
	case *password != "" && *pin != "":
		return fmt.Errorf("-password and -pin are mutually exclusive")
	case *password != "":
		pw, pwSource = *password, "-password flag"
	case *pin != "":
		log.Warn("-pin is deprecated, use -password (same semantics)")
		pw, pwSource = *pin, "-pin flag (deprecated)"
	default:
		var generated bool
		pw, pwHash, generated, err = passcred.LoadOrCreate(*stateDir)
		if err != nil {
			return err
		}
		pwSource = map[bool]string{true: "generated (stored in password.json)", false: "stored (password.json)"}[generated]
	}
	if pwHash == "" {
		if pwHash, err = passcred.Store(*stateDir, pw); err != nil {
			return err
		}
	}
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
		PasswordHash: pwHash,
		FPS:          *fps,
		Quality:      *quality,
		MaxWidth:     *maxWidth,
		Log:          log,
		Injector:     injector,
		Integrity:    integrityLevel(),
		Files:        filesStore,
		TermShell:    *termShell,
		Mode:         *mode,
		AllowInput:   *allowInput,
		Audio:        audioProvider(*audioOn),
		Clipboard:    clipboard.New(),
		DeviceID:     id.DeviceID,
	})

	log.Info("agent starting",
		"version", version.String(), "server", *server, "device", id.DeviceID, "name", id.Name,
		"mode", *mode, "input", map[bool]string{true: "enabled", false: "disabled"}[inputEnabled],
		"files", map[bool]string{true: filesStore.Dir(), false: "disabled"}[filesStore != nil],
		"term", map[bool]string{true: "enabled", false: "disabled"}[*termShell != ""])
	// Integrity matters for input: UIPI silently drops SendInput into
	// elevated targets from a medium-IL process.
	log.Info("process integrity",
		"il", integrityLevel(), "elevated", tokenElevated(),
		"elevated-input", map[bool]string{true: "works", false: "blocked-into-elevated"}[tokenElevated()])
	log.Info("device password (needed by the controller to start a view session)",
		"password", pw, "source", pwSource)

	run := func(ctx context.Context) error {
		return client.New(client.Options{
			ServerURL: *server,
			Identity:  id,
			Platform:  runtime.GOOS,
			Mode:      *mode,
			WoLMAC:    netinfo.PrimaryMAC(),
			Log:       log,
			Manager:   mgr,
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
