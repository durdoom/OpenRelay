package mobile

import (
	"image"
	"testing"
	"time"
)

func TestFrameSourcePutAndPull(t *testing.T) {
	s := newFrameSource()
	// Row stride padded to 20 bytes over a 4x2 frame (16 bytes/row).
	buf := make([]byte, 40)
	for i := range buf {
		buf[i] = byte(i)
	}
	if err := s.put(4, 2, 20, 4, buf); err != nil {
		t.Fatalf("put: %v", err)
	}
	img, err := s.Frame()
	if err != nil {
		t.Fatalf("Frame: %v", err)
	}
	rgba, ok := img.(*image.RGBA)
	if !ok {
		t.Fatalf("Frame returned %T, want *image.RGBA", img)
	}
	if b := rgba.Bounds(); b.Dx() != 4 || b.Dy() != 2 {
		t.Fatalf("bounds %v, want 4x2", b)
	}
	if rgba.Stride != 20 {
		t.Fatalf("stride %d, want 20", rgba.Stride)
	}
	if rgba.Pix[0] != 0 || rgba.Pix[16] != 16 {
		t.Fatalf("pixels not copied: %v", rgba.Pix)
	}
	w, h := s.dims()
	if w != 4 || h != 2 {
		t.Fatalf("dims %dx%d, want 4x2", w, h)
	}
}

func TestFrameSourceNoFrameTimesOut(t *testing.T) {
	s := newFrameSource()
	start := time.Now()
	if _, err := s.Frame(); err == nil {
		t.Fatal("expected error before any frame")
	}
	if d := time.Since(start); d > maxFrameWait+time.Second {
		t.Fatalf("Frame blocked %v, want ≤ %v", d, maxFrameWait)
	}
}

func TestFrameSourceStopUnblocks(t *testing.T) {
	s := newFrameSource()
	done := make(chan struct{})
	go func() {
		_, _ = s.Frame()
		close(done)
	}()
	// Wait until the goroutine is parked in Frame, then stop.
	time.Sleep(20 * time.Millisecond)
	s.stop()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Frame did not unblock after stop")
	}
}

func TestFrameSourceLatestWins(t *testing.T) {
	s := newFrameSource()
	first := make([]byte, 32)
	second := make([]byte, 32)
	for i := range second {
		second[i] = 0xFF
	}
	if err := s.put(4, 2, 16, 4, first); err != nil {
		t.Fatalf("put: %v", err)
	}
	if err := s.put(4, 2, 16, 4, second); err != nil {
		t.Fatalf("put: %v", err)
	}
	img, err := s.Frame()
	if err != nil {
		t.Fatalf("Frame: %v", err)
	}
	if img.(*image.RGBA).Pix[0] != 0xFF {
		t.Fatal("latest frame not served")
	}
}
