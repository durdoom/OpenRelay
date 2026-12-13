package capture

import (
	"context"
	"errors"
	"image"
	"image/color"
	"sync/atomic"
	"testing"
	"time"
)

// wakeSource serves distinct frames for the first n calls, then holds
// the LAST changed pixel forever (a real static screen: identical to
// what was shipped, not a revert to an older image).
type wakeSource struct {
	changed atomic.Int64 // remaining changed frames
	calls   atomic.Int64
	last    atomic.Int64 // pixel value of the previous frame
}

func (s *wakeSource) Frame() (image.Image, error) {
	n := s.calls.Add(1)
	v := s.last.Load()
	if s.changed.Add(-1) >= 0 {
		v = int64(n) * 17 // distinct per call
	}
	s.last.Store(v)
	img := image.NewRGBA(image.Rect(0, 0, 32, 32))
	img.Set(3, 3, color.RGBA{R: uint8(v), G: uint8(v), B: uint8(v), A: 255})
	return img, nil
}

// markChanged makes the next n Frame() calls produce changed frames.
func (s *wakeSource) markChanged(n int64) { s.changed.Store(n) }

// TestLoopWakeCapturesImmediately: when input arrives on the host the
// session pokes the wake channel; the loop must capture right away
// instead of waiting out the idle period.
func TestLoopWakeCapturesImmediately(t *testing.T) {
	src := &wakeSource{}
	src.markChanged(2) // primer + wake capture ship frames
	enc := NewEncoder(70)
	enc.KeyframeIntervalTime = 0
	wake := make(chan struct{}, 1)
	got := make(chan struct{}, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Loop(ctx, src, 1, enc, wake, func(j []byte) { got <- struct{}{} })
	}()

	select {
	case <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("no primer frame")
	}
	// At fps=1 the next idle capture is a full second away; the wake
	// must produce the second frame well before that.
	time.Sleep(100 * time.Millisecond)
	before := src.calls.Load()
	wake <- struct{}{}
	start := time.Now()
	select {
	case <-got:
	case <-time.After(2 * time.Second):
		t.Fatalf("wake did not trigger a capture (calls=%d)", src.calls.Load())
	}
	if elapsed := time.Since(start); elapsed > 400*time.Millisecond {
		t.Fatalf("wake capture took %v, want <400ms", elapsed)
	}
	if calls := src.calls.Load(); calls <= before {
		t.Fatalf("no new Frame call after wake (%d)", calls)
	}
	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("loop: %v", err)
	}
}

// TestLoopBurstAfterChange: after a visible change the loop keeps
// polling at burst cadence while the screen keeps changing (menu
// animations), then settles back to the idle period on a static frame.
func TestLoopBurstAfterChange(t *testing.T) {
	src := &wakeSource{}
	src.markChanged(3) // primer + two burst frames ship, then static
	enc := NewEncoder(70)
	enc.KeyframeIntervalTime = 0
	got := make(chan struct{}, 8)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Loop(ctx, src, 2, enc, nil, func(j []byte) {
			if j != nil {
				got <- struct{}{}
			}
		})
	}()

	// Primer at t=0, then burst frames at ~150ms cadence: frames 2 and 3
	// must arrive well inside one idle period (500ms at fps=2).
	start := time.Now()
	for i := 0; i < 3; i++ {
		select {
		case <-got:
		case <-time.After(3 * time.Second):
			t.Fatalf("frame %d missing (calls=%d)", i+1, src.calls.Load())
		}
	}
	if elapsed := time.Since(start); elapsed > 900*time.Millisecond {
		t.Fatalf("burst cadence too slow: %v for 3 frames", elapsed)
	}
	// The 4th capture sees a static screen; the next ship must then
	// wait for the keyframe interval or idle period, not burst again.
	select {
	case <-got:
		t.Fatal("static screen must not ship more frames")
	case <-time.After(400 * time.Millisecond):
	}
	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("loop: %v", err)
	}
}

// TestLoopImmediatePrimer: the first frame goes out right away, not
// after a full idle period.
func TestLoopImmediatePrimer(t *testing.T) {
	src := &wakeSource{}
	src.markChanged(1)
	enc := NewEncoder(70)
	enc.KeyframeIntervalTime = 0
	got := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Loop(ctx, src, 1, enc, nil, func(j []byte) { got <- struct{}{} })
	}()
	select {
	case <-got:
	case <-time.After(time.Second):
		t.Fatal("primer frame must ship immediately")
	}
	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("loop: %v", err)
	}
}

// TestLoopContextCancel: the loop exits with ctx.Err when cancelled вЂ”
// regression guard for the reworked delay-based pacing (the failure
// backoff path sleeps inside capture and must not swallow cancellation).
func TestLoopContextCancel(t *testing.T) {
	src := &wakeSource{}
	enc := NewEncoder(70)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Loop(ctx, src, 1000, enc, nil, func([]byte) {})
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("loop error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("loop did not exit on cancel")
	}
}
