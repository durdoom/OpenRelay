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
	go func() { done <- Loop(ctx, src, 30, enc, func(j []byte) { got <- j }) }()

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
	go func() { done <- Loop(ctx, src, 50, NewEncoder(50), func(j []byte) { got <- j }) }()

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
