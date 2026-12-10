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

type errSource struct{ n int }

func (e *errSource) Frame() (image.Image, error) {
	e.n++
	return nil, fmt.Errorf("capture boom %d", e.n)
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

func TestLoopStopsAfterConsecutiveErrors(t *testing.T) {
	src := &errSource{}
	got := make(chan []byte, 1)
	err := Loop(context.Background(), src, 50, NewEncoder(50), func(j []byte) { got <- j })
	if err == nil {
		t.Fatal("want error after consecutive failures")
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
