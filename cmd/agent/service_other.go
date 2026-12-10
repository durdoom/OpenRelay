//go:build !windows

// Non-Windows stubs: services are a Windows concept here; on other
// platforms the agent always runs in the foreground under its signal
// context (systemd/launchd supervise the process instead).
package main

import (
	"context"
	"errors"
)

func runningAsService() bool { return false }

func runAsService(func(ctx context.Context) error) error {
	return errors.New("service mode is Windows-only")
}
