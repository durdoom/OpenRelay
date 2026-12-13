package capture

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"sync/atomic"
	"testing"
	"time"
)

type stubSource struct {
	calls atomic.Int64
}

func (s *stubSource) Frame() (image.Image, error) {
	s.calls.Add(1)
	img := image.NewRGBA(image.Rect(0, 0, 64, 32))
	for x := range 64 {
		for y := range 32 {
			img.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 7, A: 255})
		}
	}
	return img, nil
}

type flakySource struct {
	n      atomic.Int64
	fails  int64 // fail the first n calls, then succeed
	called atomic.Int64
}

func (f *flakySource) Frame() (image.Image, error) {
	i := f.n.Add(1)
	f.called.Store(i)
	if i <= f.fails {
		return nil, fmt.Errorf("capture boom %d", i)
	}
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	return img, nil
}

func TestLoopProducesJPEGFrames(t *testing.T) {
	src := &stubSource{}
	enc := NewEncoder(70)
	got := make(chan []byte, 8)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Loop(ctx, src, 30, enc, nil, func(j []byte) { got <- j }) }()

	select {
	case j := <-got:
		if len(j) == 0 {
			t.Fatal("empty jpeg")
		}
		_, err := jpeg.Decode(bytes.NewReader(j))
		if err != nil {
			t.Fatalf("jpeg decode: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no frames produced")
	}
	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("loop error: %v", err)
	}
}

// A UAC secure desktop or lock screen fails capture continuously for
// seconds — the loop must survive that and resume frames when the source
// recovers, never dying from consecutive failures.
func TestLoopSurvivesConsecutiveErrorsAndRecovers(t *testing.T) {
	src := &flakySource{fails: 6}
	got := make(chan []byte, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Loop(ctx, src, 50, NewEncoder(50), nil, func(j []byte) { got <- j }) }()

	select {
	case j := <-got:
		if len(j) == 0 {
			t.Fatal("empty jpeg after recovery")
		}
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatalf("no frame after source recovery (calls=%d)", src.called.Load())
	}
	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("loop error: %v", err)
	}
}

func TestEncoderQualityClamp(t *testing.T) {
	if NewEncoder(0).Quality != 1 {
		t.Fatal("low clamp")
	}
	if NewEncoder(500).Quality != 100 {
		t.Fatal("high clamp")
	}
}

// A 200%-DPI desktop arrives 2880 wide; the encoder must box-decimate it
// to the logical width (factor 2 -> 1440) so each frame costs a quarter
// of the bytes.
func TestEncoderDownscalesWideFrames(t *testing.T) {
	enc := NewEncoder(70)
	enc.MaxWidth = 1920
	img := image.NewRGBA(image.Rect(0, 0, 2880, 1800))
	for y := 0; y < 1800; y += 97 {
		for x := 0; x < 2880; x += 53 {
			img.Set(x, y, color.RGBA{R: uint8(x % 255), G: uint8(y % 255), B: 9, A: 255})
		}
	}
	j, err := enc.Encode(img)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if j == nil {
		t.Fatal("first frame must not be skipped")
	}
	dec, err := jpeg.Decode(bytes.NewReader(j))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if w := dec.Bounds().Dx(); w != 1440 {
		t.Fatalf("decoded width %d, want 1440", w)
	}
	if h := dec.Bounds().Dy(); h != 900 {
		t.Fatalf("decoded height %d, want 900", h)
	}
	// Frames already at or below the cap are untouched.
	if f := decimateFactor(1920, 1920); f != 1 {
		t.Fatalf("factor at cap = %d, want 1", f)
	}
	if f := decimateFactor(3840, 1920); f != 2 {
		t.Fatalf("factor 4k = %d, want 2", f)
	}
	enc2 := NewEncoder(70)
	enc2.MaxWidth = 0
	j2, err := enc2.Encode(img)
	if err != nil {
		t.Fatalf("native encode: %v", err)
	}
	dec2, _ := jpeg.Decode(bytes.NewReader(j2))
	if dec2.Bounds().Dx() != 2880 {
		t.Fatalf("native width %d, want 2880", dec2.Bounds().Dx())
	}
}

// A static desktop must not be re-encoded: identical frames collapse to
// nil payloads, a changed frame resumes, and a keyframe is forced after
// KeyframeInterval ticks so a lost frame cannot wedge the view.
func TestEncoderSkipsStaticFramesAndForceKeyframe(t *testing.T) {
	enc := NewEncoder(70)
	enc.KeyframeInterval = 3
	img := image.NewRGBA(image.Rect(0, 0, 32, 32))
	img.Set(5, 5, color.RGBA{R: 200, A: 255})

	// Primer frame: the first encode always goes out (the view starts
	// empty, and the hash baseline is only established by sending it).
	j, err := enc.Encode(img)
	if err != nil {
		t.Fatalf("primer encode: %v", err)
	}
	if j == nil {
		t.Fatal("first frame must always be encoded")
	}
	for i := 0; i < 3; i++ {
		j, err := enc.Encode(img)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if j != nil {
			t.Fatalf("tick %d: static frame must be skipped", i)
		}
	}
	j, err = enc.Encode(img) // keyframe interval elapsed -> forced resend
	if err != nil {
		t.Fatalf("keyframe encode: %v", err)
	}
	if j == nil {
		t.Fatal("keyframe interval must force a resend")
	}

	// Invalidate (keyframe on demand) must ship the next frame even
	// while the screen is static and the interval has not elapsed.
	enc.KeyframeInterval = 0 // interval alone would never fire here
	if j, err = enc.Encode(img); err != nil || j != nil {
		t.Fatalf("static frame must skip after the forced resend (err %v)", err)
	}
	enc.Invalidate()
	j, err = enc.Encode(img)
	if err != nil {
		t.Fatalf("encode after invalidate: %v", err)
	}
	if j == nil {
		t.Fatal("Invalidate must force the next frame out")
	}
	// And the skip is re-armed afterwards (hash re-established).
	if j, err = enc.Encode(img); err != nil || j != nil {
		t.Fatalf("static frame must skip again after the invalidated frame (err %v)", err)
	}

	// RequestKeyframe is the cross-goroutine form (flag consumed at the
	// next Encode entry, before the skip decision).
	enc.RequestKeyframe()
	j, err = enc.Encode(img)
	if err != nil {
		t.Fatalf("encode after request: %v", err)
	}
	if j == nil {
		t.Fatal("RequestKeyframe must force the next frame out")
	}
	if j, err = enc.Encode(img); err != nil || j != nil {
		t.Fatalf("static frame must skip after the requested frame (err %v)", err)
	}

	img.Set(6, 5, color.RGBA{R: 40, G: 90, B: 200, A: 255}) // one pixel moves
	j, err = enc.Encode(img)
	if err != nil {
		t.Fatalf("encode changed: %v", err)
	}
	if j == nil {
		t.Fatal("changed frame must be encoded")
	}

	enc2 := NewEncoder(70) // KeyframeInterval 0: never resend statics
	for i := 0; i < 10; i++ {
		j, err := enc2.Encode(img)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if i > 0 && j != nil {
			t.Fatalf("tick %d: no keyframe expected when disabled", i)
		}
	}
}

// TestEncoderKeyframeTimeFloor: a static screen ships a keyframe once the
// wall-clock floor elapses even if the tick budget has not — a slow
// capture loop must not stretch the 2 s recovery promise (the Lenovo GDI
// loop runs ~700 ms ticks, turning a 30-tick interval into ~21 s).
func TestEncoderKeyframeTimeFloor(t *testing.T) {
	enc := NewEncoder(70)
	enc.KeyframeInterval = 1000 // tick budget far away
	enc.KeyframeIntervalTime = 30 * time.Millisecond
	img := image.NewRGBA(image.Rect(0, 0, 32, 32))
	img.Set(5, 5, color.RGBA{R: 200, A: 255})

	if j, err := enc.Encode(img); err != nil || j == nil {
		t.Fatalf("primer frame (err %v)", err)
	}
	var shipped bool
	for i := 0; i < 4; i++ {
		time.Sleep(15 * time.Millisecond)
		j, err := enc.Encode(img)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if j != nil {
			shipped = true
			break
		}
	}
	if !shipped {
		t.Fatal("time floor must force a static resend within ~45 ms")
	}
}
