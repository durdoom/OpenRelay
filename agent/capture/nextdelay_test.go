package capture

import (
	"testing"
	"time"
)

// TestNextDelay pins the pacing ladder: motion paces at min(period,
// ladder) - a fast configured fps keeps its own cadence, a slow one is
// boosted for motion - and congestion lifts the delay to the step-down
// cadence regardless of both.
func TestNextDelay(t *testing.T) {
	fast := 66 * time.Millisecond  // fps 15
	slow := 500 * time.Millisecond // fps 2
	cases := []struct {
		name    string
		changed bool
		size    int
		period  time.Duration
		cong    bool
		want    time.Duration
	}{
		{"static", false, 0, fast, false, fast},
		{"fast config keeps own cadence on cheap frames", true, 4000, fast, false, fast},
		{"boundary at small-frame limit", true, smallFrameBytes, fast, false, fast},
		{"fast config keeps own cadence on heavy frames", true, smallFrameBytes + 1, fast, false, fast},
		{"big keyframe at fast config", true, 200_000, fast, false, fast},
		{"slow config boosts motion to follow", true, 4000, slow, false, fastFollowDelay},
		{"slow config heavy frames follow at burst", true, 200_000, slow, false, burstDelay},
		{"congestion steps down at fast config", true, 4000, fast, true, congestedDelay},
		{"congestion steps down over burst", true, 200_000, slow, true, congestedDelay},
		{"congestion steps down at high fps", true, 200_000, 40 * time.Millisecond, true, congestedDelay},
	}
	for _, tc := range cases {
		var enc *Encoder
		if tc.cong {
			enc = &Encoder{Congested: func() bool { return true }}
		}
		got := nextDelay(enc, tc.changed, tc.size, tc.period)
		if got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
