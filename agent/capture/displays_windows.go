//go:build windows

package capture

import (
	"image"
	"syscall"
	"unsafe"

	"github.com/kbinani/screenshot"
)

// Display describes one active display of the host desktop. The bounds
// are desktop coordinates in the process's DPI-virtualized window —
// the same space GetCursorPos and absolute injection read/write, so
// fraction math (cursor overlay, input remap) stays exact. Display
// indices follow the EnumDisplayMonitors callback order and double as
// the capture index (kbinani/screenshot enumerates the same way).
type Display struct {
	Index   int // enumeration position (== capture index)
	X, Y, W int // bounds: origin and size in desktop coordinates
	H       int
	Primary bool // the display the desktop origin (0,0) falls into
}

// Rect returns the display bounds as an image.Rectangle.
func (d Display) Rect() image.Rectangle {
	return image.Rect(d.X, d.Y, d.X+d.W, d.Y+d.H)
}

// captureBounds returns the pixel rectangle to capture for this
// display: the real panel resolution, which is NOT the DPI-virtualized
// bounds — GDI capture reads physical pixels (kbinani/screenshot does
// the same substitution and shares the enumeration order). Indices are
// enumeration positions, shared with Displays.
func captureBounds(index int) image.Rectangle {
	return screenshot.GetDisplayBounds(index)
}

// Displays enumerates the desktop monitors in the process's
// DPI-virtualized coordinate space; the primary one (desktop origin)
// is flagged.
func Displays() []Display {
	var out []Display
	pos := 0
	cb := syscall.NewCallback(func(hMon, hdc, lprc, lData uintptr) uintptr {
		i := pos
		pos++
		var mi monitorInfo
		mi.cbSize = uint32(unsafe.Sizeof(mi))
		if r, _, _ := procGetMonitorInfoW.Call(hMon, uintptr(unsafe.Pointer(&mi))); r == 0 {
			return 1 // unreadable: skip, keep the enumeration position
		}
		r := image.Rect(int(mi.rcMon.left), int(mi.rcMon.top), int(mi.rcMon.right), int(mi.rcMon.bottom))
		if r.Empty() {
			return 1
		}
		out = append(out, Display{
			Index:   i,
			X:       r.Min.X,
			Y:       r.Min.Y,
			W:       r.Dx(),
			H:       r.Dy(),
			Primary: image.Point{0, 0}.In(r),
		})
		return 1
	})
	_, _, _ = procEnumDisplayMonitors.Call(0, 0, cb, 0)
	return out
}

// primaryDisplayIndex returns the enumeration index of the display the
// desktop origin falls into, or 0 when nothing is enumerable (the
// historical default capture target).
func primaryDisplayIndex() int {
	for _, d := range Displays() {
		if d.Primary {
			return d.Index
		}
	}
	return 0
}

// displayByIndex looks up one display's bounds; ok=false when the index
// is out of range (stale selector, hot-unplugged monitor).
func displayByIndex(index int) (Display, bool) {
	for _, d := range Displays() {
		if d.Index == index {
			return d, true
		}
	}
	return Display{}, false
}

// monitorInfo mirrors MONITORINFO (virtualized monitor rectangle).
type monitorInfo struct {
	cbSize  uint32
	rcMon   dxgiRect
	rcWork  dxgiRect
	dwFlags uint32
}

var (
	procEnumDisplayMonitors = user32Cursor.NewProc("EnumDisplayMonitors")
	procGetMonitorInfoW     = user32Cursor.NewProc("GetMonitorInfoW")
)
