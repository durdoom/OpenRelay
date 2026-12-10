// Package capture grabs primary-display frames and encodes them as JPEG
// (ADR-003). The Source interface exists so tests can run the whole media
// path without a real screen.
package capture

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"

	"github.com/kbinani/screenshot"
)

// Source produces one RGBA frame per call. Implementations must be safe for
// single-goroutine use.
type Source interface {
	// Frame returns the current screen contents. It may return the same
	// slice mutated in place across calls.
	Frame() (image.Image, error)
}

// ScreenSource captures the primary display via the OS.
type ScreenSource struct{}

// Frame implements Source.
func (ScreenSource) Frame() (image.Image, error) {
	n := screenshot.NumActiveDisplays()
	if n <= 0 {
		return nil, fmt.Errorf("no active display")
	}
	b := screenshot.GetDisplayBounds(0)
	img, err := screenshot.CaptureRect(b)
	if err != nil {
		return nil, fmt.Errorf("capture: %w", err)
	}
	return img, nil
}

// Encoder turns frames into JPEG bytes.
type Encoder struct {
	Quality int
	buf     bytes.Buffer
}

// NewEncoder returns an encoder; quality is clamped to 1..100.
func NewEncoder(quality int) *Encoder {
	if quality < 1 {
		quality = 1
	}
	if quality > 100 {
		quality = 100
	}
	return &Encoder{Quality: quality}
}

// Encode JPEG-compresses one frame. The returned slice is owned by the
// encoder's internal buffer and is valid until the next Encode call —
// copy it if it must outlive that (the media loop copies when chunking).
func (e *Encoder) Encode(img image.Image) ([]byte, error) {
	e.buf.Reset()
	if err := jpeg.Encode(&e.buf, img, &jpeg.Options{Quality: e.Quality}); err != nil {
		return nil, fmt.Errorf("jpeg encode: %w", err)
	}
	return e.buf.Bytes(), nil
}

// Loop runs the capture→encode pipeline until ctx is done, calling onFrame
// with each JPEG payload (copied, owned by the callee). Errors from the
// source are counted and, after three consecutive failures, stop the loop;
// a single sporadic failure (e.g. a locked session) is skipped.
func Loop(ctx context.Context, src Source, fps int, enc *Encoder, onFrame func(jpeg []byte)) error {
	if fps < 1 {
		fps = 1
	}
	consecutiveErr := 0
	tick := newTicker(fps)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C():
			img, err := src.Frame()
			if err != nil {
				consecutiveErr++
				if consecutiveErr >= 3 {
					return fmt.Errorf("capture failed %d times: %w", consecutiveErr, err)
				}
				continue
			}
			consecutiveErr = 0
			j, err := enc.Encode(img)
			if err != nil {
				continue
			}
			out := make([]byte, len(j))
			copy(out, j)
			onFrame(out)
		}
	}
}
