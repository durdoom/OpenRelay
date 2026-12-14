//go:build !windows

// Non-Windows stubs: services are a Windows concept here; on other
// platforms the agent always runs in the foreground under its signal
// context (systemd/launchd supervise the process instead). No session
// supervisor is needed: the service manager already places the process
// in an interactive session context where required.
package main

import (
	"context"
	"errors"
	"log/slog"
)

func runningAsService() bool { return false }

func runAsService(func(ctx context.Context) error) error {
	return errors.New("service mode is Windows-only")
}

func supervise(ctx context.Context, logFile string, log *slog.Logger) error {
	return errors.New("supervise is Windows-only")
}
