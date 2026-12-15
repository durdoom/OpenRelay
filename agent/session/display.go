// Multi-monitor support (roadmap): a session captures the display the
// offer names, the answer advertises the host's monitors for the
// controller's selector, and a mid-session "switch-display" request
// swaps the capture source without tearing the session down. Mouse
// input travels as fractions of the SHOWN display, so the session
// remaps it into the virtual-desktop space the injector writes before
// dispatching — the identity on single-display hosts.
package session

import (
	"fmt"
	"image"
	"sync"

	"openrelay/agent/capture"
	"openrelay/internal/signaling"
)

// dispGeo is the session's input geometry: the captured display's
// bounds and the whole virtual desktop, both in the same
// (DPI-virtualized on Windows) desktop coordinate space the cursor
// source reads and absolute injection writes.
type dispGeo struct {
	disp image.Rectangle // the captured display
	virt image.Rectangle // the whole virtual desktop (zero = no remap)
}

// remapToVirtual maps one axis of a display-relative fraction into a
// virtual-desktop fraction — the coordinate space of absolute mouse
// injection with MOUSEEVENTF_VIRTUALDESK. dLo/dLen are the display's
// axis origin and span, vLo/vLen the virtual desktop's. Identity when
// the display fills the virtual desktop (single-display hosts) or when
// there is no virtual geometry (non-Windows).
func remapToVirtual(n float64, dLo, dLen, vLo, vLen int) float64 {
	if vLen <= 0 || dLen <= 0 {
		return n
	}
	return (float64(dLo) + n*float64(dLen) - float64(vLo)) / float64(vLen)
}

// clampUnit pins a fraction to 0..1.
func clampUnit(f float64) float64 {
	if f < 0 {
		return 0
	}
	if f > 1 {
		return 1
	}
	return f
}

// displayChoice is the resolved offer display: the capture source, the
// input geometry (nil when the host has no enumerable desktop), the
// canonical display index, and the selector snapshot for the answer.
type displayChoice struct {
	src      capture.Source
	geo      *dispGeo
	idx      int
	displays []signaling.DisplayInfo
}

// pickDisplay resolves a requested display into a capture source and
// geometry. The manager's default source (real capture for display 0 /
// primary, or the test override) is reused when it already targets the
// request; everything else builds a fresh source for the display.
// Real captures deny an out-of-range index instead of silently
// streaming a different screen than the selector promised.
func pickDisplay(defaultSrc capture.Source, requested int) (displayChoice, error) {
	ds := capture.Displays()
	ch := displayChoice{idx: requested}
	if len(ds) > 0 {
		ch.displays = make([]signaling.DisplayInfo, 0, len(ds))
		for _, d := range ds {
			ch.displays = append(ch.displays, signaling.DisplayInfo{
				Index: d.Index, X: d.X, Y: d.Y, W: d.W, H: d.H, Primary: d.Primary,
			})
		}
	}

	// Which enumeration index does the request mean? Display 0 keeps
	// the historical "primary display" semantics even when the
	// enumeration orders it differently.
	target := -1
	for _, d := range ds {
		if d.Index == requested {
			target = d.Index
			break
		}
	}
	if target == -1 && requested == 0 {
		for _, d := range ds {
			if d.Primary {
				target = d.Index
				break
			}
		}
	}

	if len(ds) == 0 && requested == 0 {
		// Nothing enumerable (service session on a headless box): the
		// manager's startup source still works or fails per-frame
		// exactly as before multi-monitor; no geometry, no remap.
		ch.src, ch.idx = defaultSrc, 0
		return ch, nil
	}
	if target == -1 {
		return ch, fmt.Errorf("no display %d", requested)
	}

	if defaultSrc != nil && requested == 0 {
		// Test override (Config.Source): fixed source regardless of
		// display; geometry is still real when enumerable.
		for _, d := range ds {
			if d.Index == target {
				ch.geo = &dispGeo{disp: d.Rect(), virt: capture.VirtualBounds()}
			}
		}
		ch.src = defaultSrc
		return ch, nil
	}

	src, err := capture.NewSourceFor(target)
	if err != nil {
		return ch, err
	}
	for _, d := range ds {
		if d.Index == target {
			ch.geo = &dispGeo{disp: d.Rect(), virt: capture.VirtualBounds()}
		}
	}
	ch.src, ch.idx = src, target
	return ch, nil
}

// cursorDelegate is the cursor interface the wrapper mirrors from the
// live capture source.
type cursorDelegate interface {
	CursorPos() (float64, float64, bool)
}

// switchSource is a capture.Source whose backing source can be swapped
// mid-session (display switching): the capture loop holds one wrapper
// for the session's lifetime while switches replace the delegate under
// a lock. CursorPos mirrors the live delegate — a delegate without
// cursor support reads as "no cursor".
type switchSource struct {
	mu  sync.Mutex
	cur capture.Source
}

func (s *switchSource) set(src capture.Source) {
	s.mu.Lock()
	s.cur = src
	s.mu.Unlock()
}

func (s *switchSource) Frame() (image.Image, error) {
	s.mu.Lock()
	src := s.cur
	s.mu.Unlock()
	return src.Frame()
}

// CursorPos mirrors the current delegate's pointer position.
func (s *switchSource) CursorPos() (float64, float64, bool) {
	s.mu.Lock()
	src := s.cur
	s.mu.Unlock()
	if cs, ok := src.(cursorDelegate); ok {
		return cs.CursorPos()
	}
	return 0, 0, false
}
