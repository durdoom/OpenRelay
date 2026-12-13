//go:build !windows

package capture

import "image"

// CursorPos reports no cursor on platforms without the windows pointer
// API; sessions simply send no cursor messages.
func (ScreenSource) CursorPos() (float64, float64, bool) { return 0, 0, false }

// drawCursor is a no-op off Windows: the platform capture either
// includes the pointer or there is nothing to composite.
func drawCursor(*image.RGBA) {}
