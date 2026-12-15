//go:build !windows

package capture

import (
	"image"

	"github.com/kbinani/screenshot"
)

// Display describes one active display of the host desktop. The bounds
// are desktop coordinates in the process's (possibly DPI-virtualized)
// window — the same space cursor reads and absolute injection use, so
// fraction math (cursor overlay, input remap) stays exact. Display
// indices follow the platform monitor enumeration and double as the
// capture index.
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
// display. Off Windows the enumeration bounds are the capture bounds.
func captureBounds(index int) image.Rectangle {
	return screenshot.GetDisplayBounds(index)
}

// Displays enumerates the active displays; the primary one (desktop
// origin) is flagged. An empty result means the desktop is not
// enumerable (headless, service session).
func Displays() []Display {
	n := screenshot.NumActiveDisplays()
	out := make([]Display, 0, n)
	for i := 0; i < n; i++ {
		b := screenshot.GetDisplayBounds(i)
		if b.Empty() {
			continue
		}
		out = append(out, Display{
			Index:   i,
			X:       b.Min.X,
			Y:       b.Min.Y,
			W:       b.Dx(),
			H:       b.Dy(),
			Primary: image.Point{0, 0}.In(b),
		})
	}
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
