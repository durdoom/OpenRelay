//go:build !windows

// Unix self-replace: replacing (rename over) a running executable is
// allowed — the process keeps its mapped image and the new content is
// picked up by the next exec. exit(0) hands control back to the service
// manager: systemd Restart=always (Linux) or launchd KeepAlive (macOS).
package main

import (
	"fmt"
	"os"
)

func swapBinary(newFile string) error {
	exe, err := executablePath()
	if err != nil {
		return err
	}
	info, err := os.Stat(exe)
	if err != nil {
		return fmt.Errorf("stat running exe: %w", err)
	}
	if err := os.Chmod(newFile, info.Mode()); err != nil {
		return fmt.Errorf("chmod new binary: %w", err)
	}
	if err := os.Rename(newFile, exe); err != nil {
		return fmt.Errorf("replace exe: %w", err)
	}
	return nil
}
