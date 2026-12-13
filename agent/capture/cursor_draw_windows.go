//go:build windows

// Pointer embedding: GDI capture never includes the cursor, so after the
// BitBlt the current cursor shape is composited onto the frame — the
// controller sees the host pointer as part of the picture (like any
// desktop-sharing tool), moving with the frames instead of relying on
// the browser-side overlay. The position overlay stays as a fallback for
// sources that cannot embed (and carries the HUD round-trip echo).
package capture

import (
	"image"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procGetCursorInfo = user32Cursor.NewProc("GetCursorInfo")
	procGetIconInfo   = user32Cursor.NewProc("GetIconInfo")
	procGetDC         = user32Cursor.NewProc("GetDC")
	procReleaseDC     = user32Cursor.NewProc("ReleaseDC")

	gdi32            = windows.NewLazySystemDLL("gdi32.dll")
	procGetDIBits    = gdi32.NewProc("GetDIBits")
	procGetObjectW   = gdi32.NewProc("GetObjectW")
	procDeleteObject = gdi32.NewProc("DeleteObject")
)

const cursorShowing = 1

type cursorInfo struct {
	cbSize   uint32
	flags    uint32
	hCursor  uintptr
	ptScreen cursorPoint
}

type iconInfo struct {
	fIcon    int32
	xHotspot uint32
	yHotspot uint32
	hbmMask  uintptr
	hbmColor uintptr
}

type bitmapHdr struct {
	biSize          uint32
	biWidth         int32
	biHeight        int32
	biPlanes        uint16
	biBitCount      uint16
	biCompression   uint32
	biSizeImage     uint32
	biXPelsPerMeter int32
	biYPelsPerMeter int32
	biClrUsed       uint32
	bbiClrImportant uint32
}

type bitmapObj struct {
	bmType       int32
	bmWidth      int32
	bmHeight     int32
	bmWidthBytes int32
	bmPlanes     uint16
	bmBitsPixel  uint16
	bmBits       uintptr
}

// drawCursor composites the current cursor onto rgba (screen-sized,
// top-down BGRA as produced by the GDI capture) and returns the drawn
// rectangle (clipped to the frame) so callers can undo it later.
// Best-effort: any failure leaves the frame untouched.
func drawCursor(rgba *image.RGBA) image.Rectangle {
	var ci cursorInfo
	ci.cbSize = uint32(unsafe.Sizeof(ci))
	if r, _, _ := syscall.SyscallN(procGetCursorInfo.Addr(), uintptr(unsafe.Pointer(&ci))); r == 0 {
		return image.Rectangle{}
	}
	if ci.flags&cursorShowing == 0 || ci.hCursor == 0 {
		return image.Rectangle{}
	}
	var ii iconInfo
	if r, _, _ := syscall.SyscallN(procGetIconInfo.Addr(), ci.hCursor, uintptr(unsafe.Pointer(&ii))); r == 0 {
		return image.Rectangle{}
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
		return image.Rectangle{}
	}
	defer func() { _, _, _ = procReleaseDC.Call(0, dc) }()

	pt := scaleCursorPoint(ci.ptScreen, rgba.Rect.Dx(), rgba.Rect.Dy())
	if ii.hbmColor != 0 {
		return drawColorCursor(rgba, dc, &ii, pt)
	}
	return drawMonoCursor(rgba, dc, &ii, pt)
}

// scaleCursorPoint maps the pointer position from the coordinate space
// GetCursorInfo reports (DPI-virtualized for a DPI-unaware process) into
// the captured frame's pixel space (physical — the GDI BitBlt ignores
// virtualization, so a 200% display arrives 2x the logical size).
// Without this the drawn cursor lands at 1/scale of the real position
// on any display scaling above 100%.
func scaleCursorPoint(pt cursorPoint, frameW, frameH int) cursorPoint {
	w, _, _ := procGetSysMetrix.Call(0) // SM_CXSCREEN
	h, _, _ := procGetSysMetrix.Call(1) // SM_CYSCREEN
	return mapPoint(pt, frameW, frameH, int(w), int(h))
}

// mapPoint rescales pt from the reported (virtualized) screen space to
// the frame's pixel space; identity when they already agree.
func mapPoint(pt cursorPoint, frameW, frameH, screenW, screenH int) cursorPoint {
	if screenW <= 0 || screenH <= 0 || screenW == frameW {
		return pt
	}
	return cursorPoint{
		X: int32(float64(pt.X) * float64(frameW) / float64(screenW)),
		Y: int32(float64(pt.Y) * float64(frameH) / float64(screenH)),
	}
}

// drawAt clips the cursor rectangle against the frame and reports the
// clipped rectangle (empty when the cursor is entirely outside).
func drawAt(rgba *image.RGBA, ii *iconInfo, w, h int, pt cursorPoint) image.Rectangle {
	r := image.Rect(int(pt.X)-int(ii.xHotspot), int(pt.Y)-int(ii.yHotspot),
		int(pt.X)-int(ii.xHotspot)+w, int(pt.Y)-int(ii.yHotspot)+h)
	return r.Intersect(rgba.Rect)
}

func drawColorCursor(rgba *image.RGBA, dc uintptr, ii *iconInfo, pt cursorPoint) image.Rectangle {
	w, h, ok := bitmapSize(ii.hbmColor)
	if !ok {
		return image.Rectangle{}
	}
	pix, ok := dibBits(dc, ii.hbmColor, w, h, 32)
	if !ok {
		return image.Rectangle{}
	}
	clip := drawAt(rgba, ii, w, h, pt)
	if clip.Empty() {
		return image.Rectangle{}
	}
	for y := 0; y < h; y++ {
		dy := int(pt.Y) - int(ii.yHotspot) + y
		if dy < clip.Min.Y || dy >= clip.Max.Y {
			continue
		}
		for x := 0; x < w; x++ {
			dx := int(pt.X) - int(ii.xHotspot) + x
			if dx < clip.Min.X || dx >= clip.Max.X {
				continue
			}
			si := (y*w + x) * 4
			a := int(pix[si+3])
			if a == 0 {
				continue // fully transparent
			}
			di := dy*rgba.Stride + dx*4
			if a == 255 {
				rgba.Pix[di], rgba.Pix[di+1], rgba.Pix[di+2] = pix[si+2], pix[si+1], pix[si]
				rgba.Pix[di+3] = 255
				continue
			}
			// src-over with straight alpha (BGRA source, RGBA frame)
			inv := 255 - a
			rgba.Pix[di] = uint8((int(pix[si+2])*a + int(rgba.Pix[di])*inv) / 255)
			rgba.Pix[di+1] = uint8((int(pix[si+1])*a + int(rgba.Pix[di+1])*inv) / 255)
			rgba.Pix[di+2] = uint8((int(pix[si])*a + int(rgba.Pix[di+2])*inv) / 255)
			rgba.Pix[di+3] = uint8(a + int(rgba.Pix[di+3])*inv/255)
		}
	}
	return clip
}

func drawMonoCursor(rgba *image.RGBA, dc uintptr, ii *iconInfo, pt cursorPoint) image.Rectangle {
	w, h, ok := bitmapSize(ii.hbmMask)
	if !ok { // mono masks stack the XOR half over the AND half
		return image.Rectangle{}
	}
	h /= 2
	pix, ok := dibBits(dc, ii.hbmMask, w, 2*h, 1)
	if !ok {
		return image.Rectangle{}
	}
	clip := drawAt(rgba, ii, w, h, pt)
	if clip.Empty() {
		return image.Rectangle{}
	}
	rowBytes := (w + 31) / 32 * 4
	for y := 0; y < h; y++ {
		dy := int(pt.Y) - int(ii.yHotspot) + y
		if dy < clip.Min.Y || dy >= clip.Max.Y {
			continue
		}
		for x := 0; x < w; x++ {
			dx := int(pt.X) - int(ii.xHotspot) + x
			if dx < clip.Min.X || dx >= clip.Max.X {
				continue
			}
			// Doubled-height mono mask: upper half = AND, lower = XOR.
			xor := bit(pix, (h+y)*rowBytes, x)
			and := bit(pix, y*rowBytes, x)
			di := dy*rgba.Stride + dx*4
			switch {
			case and == 0 && xor == 0: // black
				rgba.Pix[di], rgba.Pix[di+1], rgba.Pix[di+2] = 0, 0, 0
			case and == 0 && xor == 1: // white
				rgba.Pix[di], rgba.Pix[di+1], rgba.Pix[di+2] = 255, 255, 255
			case and == 1 && xor == 1: // invert
				rgba.Pix[di] ^= 0xFF
				rgba.Pix[di+1] ^= 0xFF
				rgba.Pix[di+2] ^= 0xFF
			} // and==1 && xor==0: transparent
		}
	}
	return clip
}

// bit reads bit x of the 1bpp row starting at pix[base].
func bit(pix []uint8, base int, x int) int {
	return int(pix[base+x/8]>>(7-uint(x)%8)) & 1
}

// bitmapSize returns the dimensions of an HBITMAP.
func bitmapSize(hbm uintptr) (w, h int, ok bool) {
	var bm bitmapObj
	if r, _, _ := syscall.SyscallN(procGetObjectW.Addr(), hbm, uintptr(unsafe.Sizeof(bm)), uintptr(unsafe.Pointer(&bm))); r == 0 {
		return 0, 0, false
	}
	return int(bm.bmWidth), int(bm.bmHeight), true
}

// dibBits copies a top-down DIB of the requested size and depth out of
// an HBITMAP (BGRA byte order at 32bpp).
func dibBits(dc uintptr, hbm uintptr, w, h, bpp int) ([]uint8, bool) {
	hdr := bitmapHdr{
		biSize:        uint32(unsafe.Sizeof(bitmapHdr{})),
		biWidth:       int32(w),
		biHeight:      int32(-h), // negative: top-down rows
		biPlanes:      1,
		biBitCount:    uint16(bpp),
		biCompression: 0, // BI_RGB
	}
	rowBytes := (w*bpp + 31) / 32 * 4
	buf := make([]uint8, rowBytes*h)
	r, _, _ := syscall.SyscallN(procGetDIBits.Addr(), dc, hbm, 0,
		uintptr(h), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&hdr)), 0)
	if r == 0 {
		return nil, false
	}
	return buf, true
}
