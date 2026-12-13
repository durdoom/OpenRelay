//go:build windows

package capture

import (
	"image"
	"image/color"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procCreateCursor = user32Cursor.NewProc("CreateCursor")
	procDestroyIcon  = user32Cursor.NewProc("DestroyIcon")
)

// TestDrawCursorMono builds an 8x8 monochrome cursor (black left half,
// white right half, one inverted pixel) with hotspot (2,1) and checks
// the GDI mask compositing lands exactly where expected. CreateCursor
// mask rows are WORD-aligned.
func TestDrawCursorMono(t *testing.T) {
	const w, h = 8, 8
	rowBytes := 2 // 8 bits -> WORD-aligned rows
	and := make([]byte, rowBytes*h)
	xor := make([]byte, rowBytes*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			// AND=0 on the cursor body (opaque), 1 outside.
			setBit(and, y*rowBytes, x, x >= w-2)
			// XOR: left half black (0), right half white (1).
			setBit(xor, y*rowBytes, x, x >= w/2)
		}
	}
	// One inverted pixel: AND=1, XOR=1 at (6,3).
	setBit(and, 3*rowBytes, 6, true)
	setBit(xor, 3*rowBytes, 6, true)

	hc, _, _ := syscall.SyscallN(procCreateCursor.Addr(), 0, 2, 1, w, h,
		uintptr(unsafe.Pointer(&and[0])), uintptr(unsafe.Pointer(&xor[0])))
	if hc == 0 {
		t.Fatal("CreateCursor failed")
	}
	defer func() { _, _, _ = syscall.SyscallN(procDestroyIcon.Addr(), hc) }()

	rgba := image.NewRGBA(image.Rect(0, 0, 64, 32))
	for i := range rgba.Pix {
		rgba.Pix[i] = 0x40 // dim gray background
	}
	var ci cursorInfo
	ci.cbSize = uint32(unsafe.Sizeof(ci))
	ci.flags = cursorShowing
	ci.hCursor = hc
	ci.ptScreen = cursorPoint{X: 10 + 2, Y: 5 + 1} // pos + hotspot origin
	drawCursorAt(t, rgba, &ci)

	px := func(x, y int) color.RGBA { return rgba.RGBAAt(x, y) }
	// Body left half (local x 0..3) -> black.
	if got := px(10, 5); got.R != 0 || got.G != 0 || got.B != 0 {
		t.Fatalf("body black pixel: %v", got)
	}
	// Body right half (local x 4..5) -> white.
	if got := px(14, 7); got.R != 255 || got.G != 255 || got.B != 255 {
		t.Fatalf("body white pixel: %v", got)
	}
	// The inverted pixel (local 6,3, AND=1 XOR=1): 0x40 -> 0xBF.
	if got := px(16, 8); got.R != 0xBF {
		t.Fatalf("inverted pixel: %v", got)
	}
	// Outside the drawn area -> untouched background.
	if got := px(9, 4); got.R != 0x40 {
		t.Fatalf("background pixel changed: %v", got)
	}
	if got := px(30, 20); got.R != 0x40 {
		t.Fatalf("far background pixel changed: %v", got)
	}
}

func setBit(buf []byte, base int, x int, v bool) {
	if v {
		buf[base+x/8] |= 1 << (7 - uint(x)%8)
	}
}

// drawCursorAt runs the real cursor path with a fixed CURSORINFO (the
// system cursor is wherever the desktop left it).
func drawCursorAt(t *testing.T, rgba *image.RGBA, ci *cursorInfo) {
	t.Helper()
	var ii iconInfo
	if r, _, _ := syscall.SyscallN(procGetIconInfo.Addr(), ci.hCursor, uintptr(unsafe.Pointer(&ii))); r == 0 {
		t.Fatal("GetIconInfo failed")
	}
	defer func() {
		if ii.hbmMask != 0 {
			_, _, _ = procDeleteObject.Call(ii.hbmMask)
		}
		if ii.hbmColor != 0 {
			_, _, _ = procDeleteObject.Call(ii.hbmColor)
		}
	}()
	dc, _, _ := procGetDC.Call(0)
	if dc == 0 {
		t.Fatal("GetDC failed")
	}
	defer func() { _, _, _ = procReleaseDC.Call(0, dc) }()
	if ii.hbmColor != 0 {
		drawColorCursor(rgba, dc, &ii, ci.ptScreen)
		return
	}
	drawMonoCursor(rgba, dc, &ii, ci.ptScreen)
}

// TestScreenSourceEmbedsCursor: the Windows source declares embedded
// cursors so the session tags the envelopes.
func TestScreenSourceEmbedsCursor(t *testing.T) {
	var src captureSource = ScreenSource{}
	if !src.CursorEmbedded() {
		t.Fatal("windows ScreenSource must report embedded cursors")
	}
}

// TestScaleCursorPoint: GetCursorInfo reports DPI-virtualized coords,
// the captured frame is physical pixels. A 200% display (virtualized
// 1440x900, frame 2880x1800) must map a cursor at the virtual center
// to the physical center; matching spaces stay untouched; a metrics
// failure (0) must not divide by zero.
func TestScaleCursorPoint(t *testing.T) {
	pt := mapPoint(cursorPoint{X: 720, Y: 450}, 2880, 1800, 1440, 900)
	if pt.X != 1440 || pt.Y != 900 {
		t.Fatalf("200%% scale: got %v, want {1440 900}", pt)
	}
	pt = mapPoint(cursorPoint{X: 720, Y: 450}, 1440, 900, 1440, 900)
	if pt.X != 720 || pt.Y != 450 {
		t.Fatalf("100%% scale: got %v, want unchanged", pt)
	}
	pt = mapPoint(cursorPoint{X: 500, Y: 300}, 2560, 1440, 0, 0)
	if pt.X != 500 || pt.Y != 300 {
		t.Fatalf("zero metrics: got %v, want unchanged", pt)
	}
}

// captureSource narrows capture.Source for the capability assertion
// (the test only needs the method set).
type captureSource interface {
	Frame() (image.Image, error)
	CursorEmbedded() bool
}

var _ = windows.NewLazySystemDLL // keep import anchored if procs move
