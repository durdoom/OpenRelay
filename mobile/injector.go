package mobile

// Injector is the Go → Kotlin injection seam (ADR-006 §1). gomobile
// generates a Java interface that ControlAccessibilityService (gestures)
// and OpenRelayIme (text) implement; the Go core calls it through the
// pointer mapper. All coordinates are absolute pixels on the captured
// display. Implementations must be safe for concurrent use and must not
// block: gestures are asynchronous on the Android side.
type Injector interface {
	// Tap performs a short click at (x, y).
	Tap(x, y int32) error
	// LongClick performs a press-and-hold at (x, y).
	LongClick(x, y int32) error
	// Swipe strokes from (x1, y1) to (x2, y2) over durationMs.
	Swipe(x1, y1, x2, y2, durationMs int32) error
	// Scroll flicks at (x, y): dy > 0 scrolls the content down (finger
	// moves up), matching browser wheel deltas (ADR-004).
	Scroll(x, y, dy int32) error
	// Pinch scales with two fingers around (cx, cy), from startRadius to
	// endRadius over durationMs.
	Pinch(cx, cy, startRadius, endRadius, durationMs int32) error
	// CommitText inserts text through the OpenRelay IME.
	CommitText(text string) error
	// DeleteBackward removes the character before the IME cursor.
	DeleteBackward() error
	// TextReady reports whether the IME can commit text right now.
	TextReady() bool
}

// boundSink adapts the bound Injector to the internal gestureSink.
type boundSink struct {
	b Injector
}

func (s boundSink) tap(x, y int32) error { return s.b.Tap(x, y) }

func (s boundSink) longClick(x, y int32) error { return s.b.LongClick(x, y) }

func (s boundSink) swipe(x1, y1, x2, y2, durationMs int32) error {
	return s.b.Swipe(x1, y1, x2, y2, durationMs)
}

func (s boundSink) scroll(x, y, dy int32) error { return s.b.Scroll(x, y, dy) }

// pinch awaits the controller-side pinch extension event (ADR-006 §1);
// the core input parser has no pinch kind yet, so the mapper cannot
// reach it — the primitive stays available on the bound interface.
func (s boundSink) commitText(text string) error { return s.b.CommitText(text) }

func (s boundSink) deleteBackward() error { return s.b.DeleteBackward() }

func (s boundSink) textReady() bool {
	if s.b == nil {
		return false
	}
	return s.b.TextReady()
}
