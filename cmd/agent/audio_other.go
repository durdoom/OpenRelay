//go:build !windows

package main

import "openrelay/agent/audio"

// audioProvider returns nil on non-Windows builds: no capture support,
// the or-audio channel answers unsupported (ADR-009 M4c).
func audioProvider(bool) audio.Provider { return nil }
