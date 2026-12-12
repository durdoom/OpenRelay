//go:build windows

// Pointer position for the controller-side cursor overlay: GDI capture
// never includes the cursor, so the session reports it out-of-band and the
// browser draws it on top of the stream.
package capture

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32Cursor     = windows.NewLazySystemDLL("user32.dll")
	procGetCursorPos = user32Cursor.NewProc("GetCursorPos")
	procGetSysMetrix = user32Cursor.NewProc("GetSystemMetrics")
)

type cursorPoint struct{ X, Y int32 }

// CursorPos returns the pointer position normalized to the primary
// display (0..1), ok=false when it cannot be read. Both the position and
// the screen metrics come from the same (virtualized for a DPI-unaware
// process) coordinate space, so the fraction is exact.
func (ScreenSource) CursorPos() (x, y float64, ok bool) {
	var pt cursorPoint
	r1, _, _ := procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	if r1 == 0 {
		return 0, 0, false
	}
	w, _, _ := procGetSysMetrix.Call(0) // SM_CXSCREEN
	h, _, _ := procGetSysMetrix.Call(1) // SM_CYSCREEN
	if w == 0 || h == 0 {
		return 0, 0, false
	}
	x = float64(pt.X) / float64(w)
	y = float64(pt.Y) / float64(h)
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
