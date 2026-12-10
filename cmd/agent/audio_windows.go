//go:build windows

package main

import "openrelay/agent/audio"

// audioProvider honors the -audio flag: on Windows the or-audio channel
// captures the host's playback via WASAPI loopback (ADR-009 M4c);
// -audio=false disables it.
func audioProvider(enabled bool) audio.Provider {
	if !enabled {
		return nil
	}
	return audio.LoopbackProvider
}
