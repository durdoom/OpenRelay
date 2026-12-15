//go:build windows

// Pointer position for the controller-side cursor overlay: GDI capture
// never includes the cursor, so the session reports it out-of-band and the
// browser draws it on top of the stream.
package capture

import (
	"image"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32Cursor     = windows.NewLazySystemDLL("user32.dll")
	procGetCursorPos = user32Cursor.NewProc("GetCursorPos")
	procGetSysMetrix = user32Cursor.NewProc("GetSystemMetrics")
)

type cursorPoint struct{ X, Y int32 }

// CursorPos returns the pointer position normalized to this source's
// display (0..1), ok=false when it cannot be read. Both the position
// and the display bounds come from the process's DPI-virtualized
// desktop space (Displays / GetCursorPos), so the fraction is exact —
// including on non-primary displays of a multi-monitor setup.
func (s ScreenSource) CursorPos() (x, y float64, ok bool) {
	var pt cursorPoint
	r1, _, _ := procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	if r1 == 0 {
		return 0, 0, false
	}
	d := s.displayIndex()
	b := image.Rectangle{}
	for _, disp := range Displays() {
		if disp.Index == d {
			b = disp.Rect()
			break
		}
	}
	w, h := b.Dx(), b.Dy()
	if w == 0 || h == 0 {
		return 0, 0, false
	}
	x = float64(pt.X-int32(b.Min.X)) / float64(w)
	y = float64(pt.Y-int32(b.Min.Y)) / float64(h)
	if x < 0 {
		x = 0
	}
	if x > 1 {
		x = 1
	}
	if y < 0 {
		y = 0
	}
	if y > 1 {
		y = 1
	}
	return x, y, true
}
