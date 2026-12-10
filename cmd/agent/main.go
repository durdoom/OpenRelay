// Command agent is the OpenRelay host agent. M0 scope: persistent identity
// and the signaling session; M1 adds view-only screen streaming over WebRTC
// DataChannel guarded by a pairing PIN (ADR-003).
package main

import (
	"context"
	"crypto/rand"
	"flag"
	"fmt"
	"math/big"
	"os"
	"os/signal"
	"runtime"

	"openrelay/agent/client"
	"openrelay/agent/identity"
	"openrelay/agent/input"
	"openrelay/agent/session"
	"openrelay/internal/logging"
	"openrelay/internal/signaling"
	"openrelay/internal/version"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "openrelay-agent:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		server     = flag.String("server", "", "signaling URL, e.g. ws://host:8080/ws (env OR_AGENT_SERVER)")
		stateDir   = flag.String("state", "", "agent state directory (default ./agent-state; env OR_AGENT_STATE)")
		name       = flag.String("name", "", "device name (default hostname; env OR_AGENT_NAME)")
		logLevel   = flag.String("log-level", "info", "debug|info|warn|error")
		pin        = flag.String("pin", "", "pairing PIN for view sessions (default: generated, printed once)")
		fps        = flag.Int("fps", 15, "screen capture frame rate")
		quality    = flag.Int("jpeg-quality", 70, "JPEG quality 1..100")
		mode       = flag.String("mode", signaling.ModeAssisted, "device mode: managed or assisted (ADR-004)")
		allowInput = flag.Bool("allow-input", false, "enable input control on an ASSISTED host (managed hosts always have it)")
		showVer    = flag.Bool("version", false, "print version and exit")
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

	log := logging.New(*logLevel, "")
	id, err := identity.LoadOrCreate(*stateDir, *name)
	if err != nil {
		return err
	}

	pairingPIN := *pin
	if pairingPIN == "" {
		pairingPIN = generatedPIN()
	}
	if *mode != signaling.ModeManaged && *mode != signaling.ModeAssisted {
		return fmt.Errorf("-mode must be %q or %q", signaling.ModeManaged, signaling.ModeAssisted)
	}
	injector := input.NewInjector()
	if injector == nil {
		log = log.With("input", "unavailable on this platform")
	}
	inputEnabled := injector != nil && (*mode == signaling.ModeManaged || *allowInput)
	mgr := session.NewManager(session.Config{
		PIN:        pairingPIN,
		FPS:        *fps,
		Quality:    *quality,
		Log:        log,
		Injector:   injector,
		Mode:       *mode,
		AllowInput: *allowInput,
	})

	log.Info("agent starting",
		"version", version.String(), "server", *server, "device", id.DeviceID, "name", id.Name,
		"mode", *mode, "input", map[bool]string{true: "enabled", false: "disabled"}[inputEnabled])
	log.Info("pairing PIN (needed by the controller to start a view session)",
		"pin", pairingPIN, "source", map[bool]string{true: "-pin flag", false: "generated"}[*pin != ""])

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return client.New(client.Options{
		ServerURL: *server,
		Identity:  id,
		Platform:  runtime.GOOS,
		Mode:      *mode,
		Log:       log,
		Manager:   mgr,
	}).Run(ctx)
}

// generatedPIN returns a random 6-digit PIN. The agent only calls this when
// the operator did not pin one via -pin.
func generatedPIN() string {
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "000000"
	}
	return fmt.Sprintf("%06d", n.Int64())
}
