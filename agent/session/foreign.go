// Session targeting, parent side: the Manager's hook for obtaining a
// capture helper inside a foreign login session (session targeting).
// Implemented on Windows (service spawn RPC + named-pipe handshake);
// nil elsewhere, which denies explicit-session offers.
package session

import (
	"context"
	"errors"
	"image"
	"time"

	"openrelay/agent/worker"
	"openrelay/internal/signaling"
)

// HelperSpawner connects to (spawning when needed) a capture helper
// inside the login session wtsID, ready for a stream. sessionID is the
// offer's session string (for logs). Implementations must be safe for
// concurrent use; the caller Closes the helper with its view session.
type HelperSpawner interface {
	Ensure(ctx context.Context, sessionID string, wtsID uint32) (*worker.Helper, error)
}

// foreignCtl adapts the helper pipe to the frameCtl control surface:
// cross-goroutine encoder requests become pipe control messages.
type foreignCtl struct{ h *worker.Helper }

func (f foreignCtl) RequestKeyframe()      { f.h.Keyframe() }
func (f foreignCtl) Invalidate()           { f.h.Keyframe() }
func (foreignCtl) LossBurst(time.Duration) {}

// foreignDeniedErr marks denials the controller should see verbatim as
// the session-denied reason (no-session, spawn-denied, ...); anything
// else collapses to "helper-failed".
type foreignDeniedErr struct{ reason string }

func (e foreignDeniedErr) Error() string { return e.reason }

func denyReason(err error) string {
	var de foreignDeniedErr
	if errors.As(err, &de) {
		return de.reason
	}
	return "helper-failed"
}

// foreignDisplayChoice builds the offer's display choice from a
// helper's handshake data: the helper session's display list rides
// into the answer, and the chosen display's geometry remaps mouse
// input. idx is -1 when the requested display does not exist (deny).
func foreignDisplayChoice(h *worker.Helper, requested int) displayChoice {
	ds := h.Displays()
	ch := displayChoice{idx: -1, displays: ds}
	for _, d := range ds {
		// Display 0 keeps the historical "primary display" semantics.
		if d.Index == requested || (requested == 0 && d.Primary) {
			ch.idx = d.Index
			break
		}
	}
	if ch.idx >= 0 {
		ch.geo = foreignGeo(h, ds, ch.idx)
	}
	return ch
}

// foreignGeo builds the input geometry for one of the helper's
// displays: its bounds plus the session's virtual-desktop space
// (zero virt = no remap on single-display helpers).
func foreignGeo(h *worker.Helper, ds []signaling.DisplayInfo, idx int) *dispGeo {
	for _, d := range ds {
		if d.Index != idx {
			continue
		}
		disp := image.Rect(d.X, d.Y, d.X+d.W, d.Y+d.H)
		virt := image.Rectangle{}
		if x, y, w, hgt, ok := h.VirtBounds(); ok {
			virt = image.Rect(x, y, x+w, y+hgt)
		}
		return &dispGeo{disp: disp, virt: virt}
	}
	return nil
}
