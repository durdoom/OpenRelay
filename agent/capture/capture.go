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

// ScreenSource captures one display via the OS (the first display when
// Display is left zero, the historical default). Frames do not contain
// the pointer: its position rides along as cursor messages and the
// browser renders (and locally echoes) the pointer itself.
type ScreenSource struct {
	// Display is the index into the platform display enumeration
	// (capture.Displays); out-of-range values fall back to 0.
	Display int
}

// Frame implements Source: one cursor-free capture of the display.
func (s ScreenSource) Frame() (image.Image, error) {
	img, err := s.rawFrame()
	if err != nil {
		return nil, err
	}
	return img, nil
}

// rawFrame is Frame with the concrete type, for sources (DXGI) that
// composite their own buffers from captures.
func (s ScreenSource) rawFrame() (*image.RGBA, error) {
	d := s.displayIndex()
	if _, ok := displayByIndex(d); !ok && d != 0 {
		d = 0
	}
	b := captureBounds(d)
	if b.Empty() {
		return nil, fmt.Errorf("no active display")
	}
	img, err := screenshot.CaptureRect(b)
	if err != nil {
		return nil, fmt.Errorf("capture: %w", err)
	}
	return img, nil
}

// displayIndex is the display this source captures, with the zero
// fallback to the first display.
func (s ScreenSource) displayIndex() int {
	if s.Display < 0 {
		return 0
	}
	return s.Display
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
	// Tiles enables tile-delta encoding (tiles.go): only changed 32px
	// tiles ship, keyframes stay plain JPEGs. Safe to flip anytime —
	// the first Tiles encode without a baseline ships a full frame.
	Tiles bool
	// Congested, when set, is polled by Loop after a visible change:
	// true means the outbound queue is backing up, and pacing steps
	// fps down (a wide frame interval) before quality would. The
	// session wires it to the frame sink's BufferedAmount.
	Congested func() bool
	// LastCapMs and LastEncMs carry the most recent tick's capture and
	// encode durations for the stream's perf envelope. Plain fields:
	// Loop and its callback run on one goroutine.
	LastCapMs int
	LastEncMs int

	buf          bytes.Buffer
	lastHash     uint64
	hasHash      bool
	sinceSent    int
	lastSent     time.Time
	hasTiles     bool
	tileW, tileH int
	tileQ        int // JPEG quality the tile baseline was built at
	tileHashes   []uint64
	pend         *tilePending // state update awaiting CommitTiles
	// keyReq is the cross-goroutine keyframe-on-demand flag: a
	// controller that lost sync asks for the next Encode to ship a full
	// frame (ADR-010 loss recovery). Consumed at Encode entry — the
	// static-skip decision below would otherwise be a tick late.
	keyReq atomic.Bool
	// boostUntil is a wall-clock deadline (unix nano) during which the
	// effective keyframe floor drops to keyframeLossInterval: repeated
	// keyframe requests mean the link drops frames, and recovering each
	// loss through a request round-trip turns one drop into a visible
	// stall — keyframes every 500 ms ride it out instead.
	boostUntil atomic.Int64
}

// keyframeFloor is the wall-clock resend floor used by NewEncoder.
const keyframeFloor = 2 * time.Second

// keyframeLossInterval replaces keyframeFloor inside a loss window.
const keyframeLossInterval = 500 * time.Millisecond

// LossBurst flags a lossy window for the next d: the wall-clock keyframe
// floor shortens to keyframeLossInterval, so a lost keyframe is followed
// by another one within half a second instead of waiting out the regular
// floor plus a request round-trip. Session calls this when keyframe
// requests pile up (two in ten seconds).
func (e *Encoder) LossBurst(d time.Duration) {
	e.boostUntil.Store(time.Now().Add(d).UnixNano())
}

// LossActive reports whether a loss window is in effect.
func (e *Encoder) LossActive() bool {
	return time.Now().Before(time.Unix(0, e.boostUntil.Load()))
}

// keyframeFloorNow is the effective wall-clock keyframe floor: the
// configured one, or the loss-window interval while a burst is active.
func (e *Encoder) keyframeFloorNow() time.Duration {
	if e.LossActive() {
		return keyframeLossInterval
	}
	return e.KeyframeIntervalTime
}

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
	e.hasTiles = false
	e.pend = nil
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
		e.hasTiles = false // keyframe request: rebuild the tile baseline
		e.pend = nil       // and drop any uncommitted delta state
	}
	src := decimated(img, e.MaxWidth)
	if e.Tiles {
		if rgba, ok := src.(*image.RGBA); ok {
			return e.encodeTiles(rgba)
		}
		// Non-RGBA frames cannot take the tile path (pixHash and the
		// tile reads need Pix); ship a full frame instead.
		e.hasTiles = false
	}
	h := pixHash(src)
	since := e.sinceSent
	e.sinceSent++
	if e.hasHash && h == e.lastHash {
		static := e.KeyframeInterval <= 0 || since < e.KeyframeInterval
		if floor := e.keyframeFloorNow(); floor > 0 && time.Since(e.lastSent) >= floor {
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
//
// Pacing is reactive: the first frame goes out immediately, a send on
// wake (input arrived on the host) triggers an immediate capture instead
// of waiting up to a whole period, and after any visible change the loop
// keeps polling at burst cadence (150 ms, but never slower than the
// configured period) while the screen keeps changing — menus animate at
// ~7 fps instead of one frame per idle period — then settles back to the
// idle period on the first static frame.
func Loop(ctx context.Context, src Source, fps int, enc *Encoder, wake <-chan struct{}, onFrame func(jpeg []byte)) error {
	if fps < 1 {
		fps = 1
	}
	period := time.Second / time.Duration(fps)
	consecutiveErr := 0
	var lastWarn time.Time
	delaying := false // failure backoff owns the next delay when true

	// capture runs one source→encode→deliver cycle; it reports whether
	// the screen visibly changed (a frame went out) and how big the
	// payload was, so the caller can pick the pacing. Per-leg durations
	// land on the encoder for the perf envelope.
	capture := func() (bool, int) {
		t0 := time.Now()
		img, err := src.Frame()
		capMs := int(time.Since(t0).Milliseconds())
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
				case <-time.After(time.Second):
				}
				delaying = true
			}
			return false, 0
		}
		consecutiveErr = 0
		t1 := time.Now()
		j, err := enc.Encode(img)
		enc.LastCapMs, enc.LastEncMs = capMs, int(time.Since(t1).Milliseconds())
		if err != nil {
			return false, 0
		}
		if j == nil {
			// Static screen: no frame to ship, but the callback still
			// runs so cursor/control updates keep flowing.
			onFrame(nil)
			return false, 0
		}
		out := make([]byte, len(j))
		copy(out, j)
		onFrame(out)
		return true, len(j)
	}

	capture() // primer: a fresh controller wants the first frame now
	delay := period
	timer := time.NewTimer(period)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
			// Input arrived on the host: show it now, not on the next
			// idle tick. Coalesced (capacity-1 channel), so a burst of
			// events costs one capture.
			changed, size := capture()
			delay = nextDelay(enc, changed, size, period)
		case <-timer.C:
			changed, size := capture()
			if delaying {
				delay = time.Second // failure backoff already slept
				delaying = false
			} else {
				delay = nextDelay(enc, changed, size, period)
			}
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(delay)
	}
}

// Pacing after one capture tick. A visible change used to mean one
// fixed burst cadence; now the payload size decides: tile deltas are
// so cheap that motion can be followed at ~14 fps, while full frames
// keep the bandwidth-guard cadence. Congestion overrides both — fps
// steps down before quality does (the mirror of the quality ladder).
const (
	// fastFollowDelay follows cheap (tile-delta) motion at ~14 fps.
	fastFollowDelay = 70 * time.Millisecond
	// burstDelay is the reactive cadence after a heavy (full-frame)
	// change: fast enough to follow menu animations on a slow-capture
	// host, slow enough not to turn one keystroke into a capture storm.
	burstDelay = 150 * time.Millisecond
	// congestedDelay steps fps down while the outbound queue is backed
	// up (≈4 fps until it drains).
	congestedDelay = 250 * time.Millisecond
	// smallFrameBytes marks a payload cheap enough to fast-follow: a
	// handful of tile JPEGs, versus a full-frame keyframe JPEG which is
	// typically 100+ KB.
	smallFrameBytes = 24 * 1024
)

// nextDelay picks the interval until the next capture tick: the idle
// period when nothing changed; otherwise min(period, ladder) — a fast
// configured fps keeps following at its own cadence, a slow one gets
// the ladder as a motion boost. Congestion lifts the pace up to the
// step-down cadence: fps yields before quality does.
func nextDelay(enc *Encoder, changed bool, size int, period time.Duration) time.Duration {
	if !changed {
		return period
	}
	ladder := burstDelay
	if size <= smallFrameBytes {
		ladder = fastFollowDelay
	}
	delay := ladder
	if delay > period {
		delay = period
	}
	if enc != nil && enc.Congested != nil && enc.Congested() && delay < congestedDelay {
		delay = congestedDelay
	}
	return delay
}
