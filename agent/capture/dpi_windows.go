package capture

import (
	"sync"

	"golang.org/x/sys/windows"
)

var dpiOnce sync.Once

// DeclareDPIAwareness opts this process into per-monitor DPI awareness:
// every desktop coordinate the capture path reads (monitor enumeration,
// cursor position, DXGI output geometry) is then physical pixels.
// Without it a scaled rig reports a DPI-virtualized desktop, and the
// physical capture bounds disagree with the DXGI output geometry — so
// the duplication fast path always refuses and GDI takes over. The
// setting is process-wide and idempotent: the agent calls it once at
// startup; capture tests call it to exercise the fast path.
func DeclareDPIAwareness() {
	dpiOnce.Do(func() {
		user32 := windows.NewLazySystemDLL("user32.dll")
		setCtx := user32.NewProc("SetProcessDpiAwarenessContext")
		if err := setCtx.Find(); err == nil {
			// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 is the pseudo
			// handle -4 (not a real pointer): Win10 1703+, the best
			// available context.
			if r, _, _ := setCtx.Call(^uintptr(3)); r != 0 {
				return
			}
		}
		// Win 8.1+: shcore!SetProcessDpiAwareness(2 = per monitor).
		shcore := windows.NewLazySystemDLL("shcore.dll")
		if err := shcore.NewProc("SetProcessDpiAwareness").Find(); err == nil {
			if r, _, _ := shcore.NewProc("SetProcessDpiAwareness").Call(2); r == 0 {
				return
			}
		}
		// Vista+ last resort: system DPI aware.
		_, _, _ = user32.NewProc("SetProcessDPIAware").Call()
	})
}
