//go:build windows

package capture

import "log/slog"

// NewSource returns the best capture source for the primary display:
// DXGI Desktop Duplication when available (fast, frame-granular),
// falling back to the GDI ScreenSource elsewhere (RDP sessions,
// headless machines, exotic formats).
func NewSource() Source {
	return newSourceFor(primaryDisplayIndex())
}

// NewSourceFor returns the best capture source for display index
// (the platform enumeration order capture.Displays reports). An
// out-of-range index is an error — the caller denies the session
// instead of silently capturing a different screen than promised.
func NewSourceFor(index int) (Source, error) {
	if _, ok := displayByIndex(index); !ok {
		return nil, ErrNoSuchDisplay
	}
	return newSourceFor(index), nil
}

// newSourceFor builds the source without re-checking the index: DXGI
// for the requested output, GDI fallback otherwise. It never returns
// nil.
func newSourceFor(index int) Source {
	src, err := newDXGISourceAt(index)
	if err != nil {
		slog.Warn("desktop duplication unavailable, using GDI capture", "display", index, "err", err)
		return ScreenSource{Display: index}
	}
	return src
}

// ErrNoSuchDisplay reports an out-of-range display index.
var ErrNoSuchDisplay = errNoDisplay{}

type errNoDisplay struct{}

func (errNoDisplay) Error() string { return "no such display" }
