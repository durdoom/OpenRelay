//go:build windows

// Windows self-replace, staged. The SCM keeps handles on the service
// binary, so nothing may rename the supervisor's image while the
// service is registered. The child therefore runs from a sidecar copy
// (agent.exe, managed by the supervisor - see supervisor_windows.go)
// and an update only STAGES the verified artifact as <exe>.new before
// exiting; the supervisor swaps the sidecar - with the child dead,
// nothing maps it - and respawns on the new build.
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
	staged := exe + ".new"
	_ = os.Remove(staged) // leftover from an interrupted cycle
	if err := os.Rename(newFile, staged); err != nil {
		return fmt.Errorf("stage new binary: %w", err)
	}
	return nil
}
