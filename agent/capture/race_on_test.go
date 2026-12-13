//go:build race

package capture

// raceEnabled marks -race builds: checkptr then rejects the unsafe
// monitor-callback arithmetic inside kbinani/screenshot, so tests that
// call it must skip.
const raceEnabled = true
