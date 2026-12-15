//go:build windows

package capture

import (
	"image"
	"image/color"
	"testing"
	"unsafe"
)

func TestGuidFromString(t *testing.T) {
	g, err := guidFromString("54ec77fa-1377-44e6-8c32-88fd5f44c84c")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if g.data1 != 0x54ec77fa || g.data2 != 0x1377 || g.data3 != 0x44e6 {
		t.Fatalf("head mismatch: %x %x %x", g.data1, g.data2, g.data3)
	}
	want := [8]byte{0x8c, 0x32, 0x88, 0xfd, 0x5f, 0x44, 0xc8, 0x4c}
	for i, w := range want {
		if g.data4[i] != w {
			t.Fatalf("data4[%d]: got %x want %x", i, g.data4[i], w)
		}
	}
	if _, err := guidFromString("54ec77fa1377-44e6-8c32-88fd5f44c84c"); err == nil {
		t.Fatal("bad length accepted")
	}
	if _, err := guidFromString("zzzzzzzz-1377-44e6-8c32-88fd5f44c84c"); err == nil {
		t.Fatal("bad hex accepted")
	}
}

// TestCopyRect: dirty-rect regions arrive BGRA with an undefined alpha
// (AMD iGPU drivers leave 0), which would render black in the JPEG
// encoder's premultiplied path. The copy must swap R/B, force the
// alpha opaque, honor the padded row pitch and clip to the frame.
func TestCopyRect(t *testing.T) {
	w, h := 10, 4 // even width -> rect fully covered by the 8-byte loop
	pitch := 64   // padded
	buf := make([]byte, pitch*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			o := y*pitch + x*4
			buf[o], buf[o+1], buf[o+2], buf[o+3] = byte(x), byte(2*x), byte(3*x), 0 // A=0!
		}
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	// Rect partially out of bounds on every side except top-left.
	copyRect(d3d11Mapped{data: unsafe.Pointer(&buf[0]), rowPitch: uint32(pitch)},
		dxgiRect{left: -2, top: -1, right: int32(w + 3), bottom: int32(h + 2)}, dst)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := dst.RGBAAt(x, y)
			if c.R != uint8(3*x) || c.G != uint8(2*x) || c.B != uint8(x) {
				t.Fatalf("swap wrong at (%d,%d): got %v", x, y, c)
			}
			if c.A != 255 {
				t.Fatalf("alpha not opaque at (%d,%d): %v", x, y, c)
			}
		}
	}
	// A fully outside rect must be a no-op.
	dst2 := image.NewRGBA(image.Rect(0, 0, w, h))
	copyRect(d3d11Mapped{data: unsafe.Pointer(&buf[0]), rowPitch: uint32(pitch)},
		dxgiRect{left: 100, top: 100, right: 110, bottom: 110}, dst2)
	if !dst2.Opaque() && dst2.At(0, 0).(color.RGBA).R != 0 {
		t.Fatal("outside rect changed pixels")
	}
}

// TestNewSourceSmoke: on a real console session NewSource must hand
// back a working DXGI source; Frame must return a screen-sized frame.
// In session 0 / RDP this skips (GDI fallback is the answer there).
func TestNewSourceSmoke(t *testing.T) {
	if raceEnabled {
		// checkptr rejects kbinani/screenshot's monitor callback (used
		// by the GDI rebase path) — a third-party checkptr limitation,
		// not a race in this code.
		t.Skip("screenshot library trips checkptr under -race")
	}
	DeclareDPIAwareness() // physical coordinates so the DXGI match succeeds
	src := NewSource()
	dx, ok := src.(*dxgiSource)
	if !ok {
		t.Skip("DXGI unavailable here (GDI fallback returned)")
	}
	img, err := src.Frame()
	if err != nil {
		t.Fatalf("first frame: %v", err)
	}
	if img.Bounds().Dx() < 640 {
		t.Fatalf("suspiciously small frame: %v", img.Bounds())
	}
	// Second frame: static desktop reuses the buffer; no crash, no error.
	if _, err := src.Frame(); err != nil {
		t.Fatalf("second frame: %v", err)
	}
	if dx.clean == nil {
		t.Fatal("buffer not populated")
	}
	// Cursor-free frames: the desktop must be fully opaque for JPEG.
	if !dx.clean.Opaque() {
		t.Fatal("frame alpha not opaque")
	}
}
