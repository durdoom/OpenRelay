//go:build !windows

package capture

// CursorPos reports no cursor on platforms without the windows pointer
// API; sessions simply send no cursor messages.
func (ScreenSource) CursorPos() (float64, float64, bool) { return 0, 0, false }
