package capture

import (
	"image"
	"image/color"
	"testing"
	"time"
)

// TestLossBurstShortensKeyframeFloor: while a loss window is active the
// wall-clock keyframe floor drops from the configured 2 s to 500 ms, so
// a static desktop keeps re-keying through frame loss; after the window
// expires the configured floor applies again — the same wall-clock gap
// stays inside it and skips.
func TestLossBurstShortensKeyframeFloor(t *testing.T) {
	enc := NewEncoder(70)
	enc.KeyframeInterval = 0 // tick-counted interval must not interfere
	img := image.NewRGBA(image.Rect(0, 0, 64, 48))
	fill := color.RGBA{R: 10, G: 200, B: 30, A: 255}
	for i := 0; i < img.Bounds().Dx(); i++ {
		img.Set(i, 0, fill)
	}

	if _, err := enc.Encode(img); err != nil {
		t.Fatalf("first encode: %v", err)
	}
	if j, err := enc.Encode(img); err != nil || j != nil {
		t.Fatalf("static frame must skip while inside the configured floor (j %v err %v)", j, err)
	}

	// Flag a short loss window: the floor becomes 500 ms.
	enc.LossBurst(1 * time.Second)
	if !enc.LossActive() {
		t.Fatal("loss window must be active right after LossBurst")
	}
	time.Sleep(550 * time.Millisecond)
	j, err := enc.Encode(img)
	if err != nil {
		t.Fatalf("encode in loss window: %v", err)
	}
	if j == nil {
		t.Fatal("loss window must shorten the floor so the static frame re-keys at 500 ms")
	}
	// Right after the forced frame the next one skips again (fresh 500 ms).
	if j, err = enc.Encode(img); err != nil || j != nil {
		t.Fatalf("static frame must skip right after the loss-window keyframe (j %v err %v)", j, err)
	}

	// Window expiry restores the configured floor: the same ~1.15 s gap
	// that re-keyed inside the burst is now under the 2 s configured
	// floor and must skip.
	time.Sleep(600 * time.Millisecond)
	if enc.LossActive() {
		t.Fatal("loss window must expire")
	}
	time.Sleep(550 * time.Millisecond)
	if j, err = enc.Encode(img); err != nil || j != nil {
		t.Fatalf("after expiry the configured floor applies again (j %v err %v)", j, err)
	}
}
