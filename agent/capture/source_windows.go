//go:build windows

package capture

import "log/slog"

// NewSource returns the best capture source for this desktop: DXGI
// Desktop Duplication when available (fast, frame-granular), falling
// back to the GDI ScreenSource elsewhere (RDP sessions, headless
// machines, exotic formats).
func NewSource() Source {
	src, err := newDXGISource()
	if err != nil {
		slog.Warn("desktop duplication unavailable, using GDI capture", "err", err)
		return ScreenSource{}
	}
	return src
}
