// Command agent is the OpenRelay host agent. M0 scope: persistent identity
// and the signaling session (register + inbound envelope logging); capture,
// input, and WebRTC land in M1/M2.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime"

	"openrelay/agent/client"
	"openrelay/agent/identity"
	"openrelay/internal/logging"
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
		server   = flag.String("server", "", "signaling URL, e.g. ws://host:8080/ws (env OR_AGENT_SERVER)")
		stateDir = flag.String("state", "", "agent state directory (default ./agent-state; env OR_AGENT_STATE)")
		name     = flag.String("name", "", "device name (default hostname; env OR_AGENT_NAME)")
		logLevel = flag.String("log-level", "info", "debug|info|warn|error")
		showVer  = flag.Bool("version", false, "print version and exit")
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
	log.Info("agent starting",
		"version", version.String(), "server", *server, "device", id.DeviceID, "name", id.Name)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return client.New(client.Options{
		ServerURL: *server,
		Identity:  id,
		Platform:  runtime.GOOS,
		Log:       log,
	}).Run(ctx)
}
