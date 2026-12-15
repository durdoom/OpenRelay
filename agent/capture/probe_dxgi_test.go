package capture

import (
	"testing"
)

// TestProbeDXGISpace checks the invariant the capture path relies on
// (roadmap multi-monitor): wherever a DXGI duplication is buildable for
// a display, its output geometry must equal the capture bounds of the
// same index — otherwise newDXGISourceAt must have refused and the GDI
// fallback taken over. Locked consoles deny DuplicateOutput, so the
// machine-dependent skip just reports the fallback.
func TestProbeDXGISpace(t *testing.T) {
	DeclareDPIAwareness() // physical desktop coordinates for the match
	idx := primaryDisplayIndex()
	phys := captureBounds(idx)
	t.Logf("capture bounds (display %d): %v", idx, phys)
	src, err := newDXGISourceAt(idx)
	if err != nil {
		t.Skipf("newDXGISourceAt: %v (GDI fallback active)", err)
	}
	defer src.destroy()
	if got := src.outputRect(); got != phys {
		t.Fatalf("DXGI output %v != capture bounds %v (would capture the wrong screen)", got, phys)
	}
	t.Logf("dxgi outputRect matches: %v", phys)
}
