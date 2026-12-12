// Package capture grabs primary-display frames and encodes them as JPEG
// (ADR-003). The Source interface exists so tests can run the whole media
// path without a real screen.
package capture

import (
	"bytes"
	"context"
	"fmt"
	"hash/fnv"
	"image"
	"image/jpeg"
	"log/slog"
	"sync/atomic"
	"time"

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
	// MaxWidth downscales frames wider than it by an integer factor
	// before encoding (0 disables). A 2x box-decimation of a 2880-wide
	// 200%-DPI desktop yields the logical 1440x900 — a quarter of the
	// bytes per frame — which is what keeps the stream ahead of a WiFi
	// link and the picture behind the cursor, not seconds behind it.
	MaxWidth int
	// KeyframeInterval is how many ticks a static screen may skip before
	// an identical frame is sent anyway (loss recovery on the lossy
	// video channel). <=0 disables forced resends.
	KeyframeInterval int
	// KeyframeIntervalTime is the wall-clock floor for forced resends:
	// KeyframeInterval counts ticks, so a host with a slow capture loop
	// (big panel, busy CPU) silently stretches the 2 s recovery promise
	// into tens of seconds. When both a tick budget and this much time
	// have passed since the last sent frame, one ships regardless.
	// <=0 disables the time floor (unit tests use tick semantics).
	KeyframeIntervalTime time.Duration

	buf       bytes.Buffer
	lastHash  uint64
	hasHash   bool
	sinceSent int
	lastSent  time.Time
	// keyReq is the cross-goroutine keyframe-on-demand flag: a
	// controller that lost sync asks for the next Encode to ship a full
	// frame (ADR-010 loss recovery). Consumed at Encode entry — the
	// static-skip decision below would otherwise be a tick late.
	keyReq atomic.Bool
}

// keyframeFloor is the wall-clock resend floor used by NewEncoder.
const keyframeFloor = 2 * time.Second

// NewEncoder returns an encoder; quality is clamped to 1..100.
func NewEncoder(quality int) *Encoder {
	if quality < 1 {
		quality = 1
	}
	if quality > 100 {
		quality = 100
	}
	return &Encoder{Quality: quality, KeyframeIntervalTime: keyframeFloor}
}

// Invalidate drops the static-skip hash so the next Encode ships a full
// frame even if the pixels are unchanged — keyframe on demand: a
// controller that lost stream sync asks for one instead of waiting up to
// the whole KeyframeInterval (ADR-010 loss recovery). Same-goroutine
// form; cross-goroutine callers use RequestKeyframe.
func (e *Encoder) Invalidate() {
	e.hasHash = false
}

// RequestKeyframe flags the encoder from any goroutine: the next Encode
// ships a full frame regardless of the static-skip hash (consumed at
// Encode entry, before the skip decision).
func (e *Encoder) RequestKeyframe() {
	e.keyReq.Store(true)
}

// Encode JPEG-compresses one frame. The returned slice is owned by the
// encoder's internal buffer and is valid until the next Encode call —
// copy it if it must outlive that (the media loop copies when chunking).
// A pixel-identical frame (after downscaling) returns (nil, nil): the
// desktop is static, so the bytes and the encode CPU are better spent on
// nothing; callers keep sending cursor/control updates, and a keyframe
// goes out every KeyframeInterval ticks so a lost frame on the lossy
// video channel can never wedge the view on stale content.
func (e *Encoder) Encode(img image.Image) ([]byte, error) {
	if e.keyReq.CompareAndSwap(true, false) {
		e.hasHash = false
	}
	src := decimated(img, e.MaxWidth)
	h := pixHash(src)
	since := e.sinceSent
	e.sinceSent++
	if e.hasHash && h == e.lastHash {
		static := e.KeyframeInterval <= 0 || since < e.KeyframeInterval
		if e.KeyframeIntervalTime > 0 && time.Since(e.lastSent) >= e.KeyframeIntervalTime {
			static = false // wall-clock floor: slow ticks must not stretch recovery
		}
		if static {
			return nil, nil
		}
	}
	e.lastHash = h
	e.hasHash = true
	e.sinceSent = 0
	e.lastSent = time.Now()

	e.buf.Reset()
	if err := jpeg.Encode(&e.buf, src, &jpeg.Options{Quality: e.Quality}); err != nil {
		return nil, fmt.Errorf("jpeg encode: %w", err)
	}
	return e.buf.Bytes(), nil
}

// decimated returns img box-decimated so its width fits maxWidth
// (integer factor; non-RGBA images pass through untouched).
func decimated(img image.Image, maxWidth int) image.Image {
	rgba, ok := img.(*image.RGBA)
	if !ok || maxWidth <= 0 {
		return img
	}
	f := decimateFactor(rgba.Bounds().Dx(), maxWidth)
	if f <= 1 {
		return img
	}
	return decimate(rgba, f)
}

// decimateFactor returns the integer block size that brings width down to
// max (1 = no scaling); e.g. 2880 -> max 1920 gives 2 (to 1440).
func decimateFactor(width, max int) int {
	if max <= 0 || width <= max {
		return 1
	}
	return (width + max - 1) / max
}

// decimate averages f x f blocks of src into a smaller RGBA (box filter).
func decimate(src *image.RGBA, f int) *image.RGBA {
	w := src.Bounds().Dx() / f
	h := src.Bounds().Dy() / f
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var r, g, b, n int
			for dy := 0; dy < f; dy++ {
				row := src.Pix[src.PixOffset(x*f, y*f+dy):]
				for dx := 0; dx < f; dx++ {
					r += int(row[dx*4])
					g += int(row[dx*4+1])
					b += int(row[dx*4+2])
					n++
				}
			}
			i := (y*w + x) * 4
			out.Pix[i] = uint8(r / n)
			out.Pix[i+1] = uint8(g / n)
			out.Pix[i+2] = uint8(b / n)
			out.Pix[i+3] = 255
		}
	}
	return out
}

// pixHash hashes the pixel bytes (post-decimation, so a full-screen
// re-render at native resolution that decimates identically is still
// detected as unchanged).
func pixHash(img image.Image) uint64 {
	rgba, ok := img.(*image.RGBA)
	if !ok {
		return 0
	}
	h := fnv.New64a()
	_, _ = h.Write(rgba.Pix)
	return h.Sum64()
}

// Loop runs the capture→encode pipeline until ctx is done, calling onFrame
// with each JPEG payload (copied, owned by the callee). A nil payload means
// the frame was pixel-identical to the previous one (static screen): no
// bytes to ship, cursor/control updates still flow. Source failures are
// routine, not fatal: a UAC secure desktop, a lock screen or a display
// mode change makes GDI capture fail for seconds at a time, and killing
// the loop there would freeze the stream forever with the data channel
// still open. Instead the loop keeps retrying — at capture rate for the
// first few failures, then throttled to one try per second until the
// source recovers (frames resume automatically).
func Loop(ctx context.Context, src Source, fps int, enc *Encoder, onFrame func(jpeg []byte)) error {
	if fps < 1 {
		fps = 1
	}
	consecutiveErr := 0
	var lastWarn time.Time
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
				// A locked workstation (secure desktop) fails BitBlt for
				// as long as it lasts — silent retries there cost hours
				// of "why is the stream empty" debugging, so surface the
				// condition, throttled.
				if consecutiveErr >= 3 && time.Since(lastWarn) >= 10*time.Second {
					lastWarn = time.Now()
					slog.Warn("screen capture failing; retrying",
						"consecutive", consecutiveErr, "err", err)
				}
				// Back off to 1 Hz while the source is failing so a
				// minutes-long lock screen costs almost no CPU.
				if consecutiveErr > 3 {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(time.Second):
					}
				}
				continue
			}
			consecutiveErr = 0
			j, err := enc.Encode(img)
			if err != nil {
				continue
			}
			if j == nil {
				// Static screen: no frame to ship, but the callback still
				// runs so cursor/control updates keep flowing.
				onFrame(nil)
				continue
			}
			out := make([]byte, len(j))
			copy(out, j)
			onFrame(out)
		}
	}
}
