package mobile

import (
	"fmt"
	"image"
	"sync"
	"time"
)

// maxFrameWait bounds how long a capture pull blocks waiting for a fresh
// frame before returning the latest known one. It keeps the session
// capture loop responsive to teardown while tolerating idle stretches
// (e.g. screen off) without killing the loop.
const maxFrameWait = 250 * time.Millisecond

// frameSource bridges Android MediaProjection frames (pushed from Kotlin
// via Host.Frame) into the pull-based capture.Source the shared session
// pipeline expects (ADR-006 §1). Latest frame wins: a slow encoder drops
// frames instead of growing a queue, mirroring desktop backpressure.
// Images are immutable once stored, so the encoder can read the previous
// frame while Kotlin pushes the next.
type frameSource struct {
	mu     sync.Mutex
	img    *image.RGBA
	gen    uint64
	notify chan struct{}
	stopCh chan struct{}
}

func newFrameSource() *frameSource {
	return &frameSource{notify: make(chan struct{}, 1), stopCh: make(chan struct{})}
}

// put stores one RGBA_8888 buffer as the latest frame. width/height are
// the logical size; rowStride/pixelStride describe the buffer layout
// (ImageReader values). The pixels are copied into a fresh image.
func (s *frameSource) put(width, height, rowStride, pixelStride int32, data []byte) error {
	if width <= 0 || height <= 0 {
		return fmt.Errorf("frame size %dx%d out of range", width, height)
	}
	if pixelStride != 4 {
		return fmt.Errorf("pixel stride %d, want 4 (RGBA_8888)", pixelStride)
	}
	if rowStride < width*pixelStride {
		return fmt.Errorf("row stride %d < width*4 %d", rowStride, width*pixelStride)
	}
	need := int(rowStride) * int(height)
	if len(data) < need {
		return fmt.Errorf("frame buffer %d bytes, want at least %d", len(data), need)
	}

	img := &image.RGBA{
		Pix:    make([]byte, need),
		Stride: int(rowStride),
		Rect:   image.Rect(0, 0, int(width), int(height)),
	}
	copy(img.Pix, data[:need])

	s.mu.Lock()
	s.img = img
	s.gen++
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
	return nil
}

// Frame implements capture.Source: it returns the latest known frame
// immediately, waiting at most maxFrameWait only before the first frame
// arrives. Re-serving an unchanged frame matches the desktop pull loop
// (the capture ticker decides the rate); errors only happen while no
// frame has ever arrived or after stop().
func (s *frameSource) Frame() (image.Image, error) {
	s.mu.Lock()
	img := s.img
	s.mu.Unlock()
	if img != nil {
		return img, nil
	}
	select {
	case <-s.stopCh:
		return nil, fmt.Errorf("capture source stopped")
	case <-s.notify:
	case <-time.After(maxFrameWait):
		return nil, fmt.Errorf("no frame from the Android capture pipeline yet")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.img == nil {
		return nil, fmt.Errorf("no frame from the Android capture pipeline yet")
	}
	return s.img, nil
}

// dims returns the latest frame's pixel size (0, 0 before the first
// frame). Used to scale normalized input coordinates to pixels.
func (s *frameSource) dims() (int32, int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.img == nil {
		return 0, 0
	}
	b := s.img.Bounds()
	return int32(b.Dx()), int32(b.Dy())
}

// stop releases waiters; subsequent pulls error out. Safe to call twice.
func (s *frameSource) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.stopCh:
	default:
		close(s.stopCh)
	}
}
