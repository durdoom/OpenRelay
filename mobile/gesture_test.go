package mobile

import (
	"fmt"
	"testing"
	"time"

	"openrelay/agent/input"
)

// recorder records primitive calls instead of touching Android.
type recorder struct {
	calls []string
	err   error // returned by every primitive
	ready bool  // TextReady
}

func (r *recorder) rec(format string, args ...any) {
	r.calls = append(r.calls, fmt.Sprintf(format, args...))
}

func (r *recorder) tap(x, y int32) error {
	r.rec("tap(%d,%d)", x, y)
	return r.err
}

func (r *recorder) longClick(x, y int32) error {
	r.rec("longClick(%d,%d)", x, y)
	return r.err
}

func (r *recorder) swipe(x1, y1, x2, y2, ms int32) error {
	r.rec("swipe(%d,%d,%d,%d,%d)", x1, y1, x2, y2, ms)
	return r.err
}

func (r *recorder) scroll(x, y, dy int32) error {
	r.rec("scroll(%d,%d,%d)", x, y, dy)
	return r.err
}

func (r *recorder) commitText(text string) error {
	r.rec("text(%q)", text)
	return r.err
}

func (r *recorder) deleteBackward() error {
	r.rec("del()")
	return r.err
}

func (r *recorder) textReady() bool { return r.ready }

// manualClock makes long-press timing deterministic.
type manualClock struct {
	nowT      time.Time
	scheduled []scheduledTimer
}

type scheduledTimer struct {
	fireAt time.Time
	fn     func()
}

func newManualClock() *manualClock {
	return &manualClock{nowT: time.Unix(0, 0)}
}

func (c *manualClock) now() time.Time { return c.nowT }

func (c *manualClock) schedule(d time.Duration, fn func()) (cancel func()) {
	t := scheduledTimer{fireAt: c.nowT.Add(d), fn: fn}
	c.scheduled = append(c.scheduled, t)
	return func() {
		for i, s := range c.scheduled {
			if s.fireAt.Equal(t.fireAt) {
				c.scheduled = append(c.scheduled[:i], c.scheduled[i+1:]...)
				return
			}
		}
	}
}

// advance moves the clock and fires every timer due at the new time.
func (c *manualClock) advance(d time.Duration) {
	c.nowT = c.nowT.Add(d)
	var remaining []scheduledTimer
	for _, s := range c.scheduled {
		if !s.fireAt.After(c.nowT) {
			s.fn()
			continue
		}
		remaining = append(remaining, s)
	}
	c.scheduled = remaining
}

// newTestMapper wires a mapper with a 1080x2400 display, the recorder,
// the manual clock, and a note collector.
func newTestMapper(rec *recorder, clock *manualClock, notes *[]string) *pointerMapper {
	m := newPointerMapper(rec, func() (int32, int32) { return 1080, 2400 }, func(reason string) {
		*notes = append(*notes, reason)
	})
	m.now = clock.now
	m.schedule = clock.schedule
	return m
}

func mustInject(t *testing.T, m *pointerMapper, ev input.Event) {
	t.Helper()
	if err := m.Inject(ev); err != nil {
		t.Fatalf("Inject(%+v): %v", ev, err)
	}
}

func TestTapMapping(t *testing.T) {
	rec := &recorder{ready: true}
	clock := newManualClock()
	var notes []string
	m := newTestMapper(rec, clock, &notes)

	mustInject(t, m, input.Event{Kind: input.KindMouseDown, Button: 0, X: 0.5, Y: 0.5})
	clock.advance(100 * time.Millisecond)
	mustInject(t, m, input.Event{Kind: input.KindMouseUp, Button: 0, X: 0.5, Y: 0.5})

	// 0.5 of 1080 (max-1 scaled) → 540 (round(0.5*1079)=539.5→540? Actually
	// round(539.5) in Go is 540).
	if len(rec.calls) != 1 || rec.calls[0] != "tap(540,1200)" {
		t.Fatalf("calls = %v, want one tap(540,1200)", rec.calls)
	}
	if len(notes) != 0 {
		t.Fatalf("notes = %v, want none", notes)
	}
}

func TestDragMapping(t *testing.T) {
	rec := &recorder{ready: true}
	clock := newManualClock()
	var notes []string
	m := newTestMapper(rec, clock, &notes)

	mustInject(t, m, input.Event{Kind: input.KindMouseDown, Button: 0, X: 0.1, Y: 0.1})
	mustInject(t, m, input.Event{Kind: input.KindMouseMove, X: 0.5, Y: 0.5})
	clock.advance(50 * time.Millisecond)
	mustInject(t, m, input.Event{Kind: input.KindMouseUp, Button: 0, X: 0.9, Y: 0.9})

	if len(rec.calls) != 1 {
		t.Fatalf("calls = %v, want one swipe", rec.calls)
	}
	if rec.calls[0] != "swipe(108,240,971,2159,400)" {
		t.Fatalf("call = %q", rec.calls[0])
	}
}

func TestLongPressMapping(t *testing.T) {
	rec := &recorder{ready: true}
	clock := newManualClock()
	var notes []string
	m := newTestMapper(rec, clock, &notes)

	mustInject(t, m, input.Event{Kind: input.KindMouseDown, Button: 0, X: 0.5, Y: 0.5})
	clock.advance(longPressDuration + time.Millisecond) // timer fires while held
	mustInject(t, m, input.Event{Kind: input.KindMouseUp, Button: 0, X: 0.5, Y: 0.5})

	if len(rec.calls) != 1 || rec.calls[0] != "longClick(540,1200)" {
		t.Fatalf("calls = %v, want one longClick", rec.calls)
	}
}

func TestWheelMapping(t *testing.T) {
	rec := &recorder{ready: true}
	clock := newManualClock()
	var notes []string
	m := newTestMapper(rec, clock, &notes)

	mustInject(t, m, input.Event{Kind: input.KindMouseMove, X: 0.5, Y: 0.5})
	mustInject(t, m, input.Event{Kind: input.KindWheel, DY: -120})
	mustInject(t, m, input.Event{Kind: input.KindWheel, DY: 240})

	if len(rec.calls) != 2 {
		t.Fatalf("calls = %v, want two scrolls", rec.calls)
	}
	if rec.calls[0] != "scroll(540,1200,-120)" {
		t.Fatalf("call = %q, want scroll(540,1200,-120)", rec.calls[0])
	}
	if rec.calls[1] != "scroll(540,1200,240)" {
		t.Fatalf("call = %q, want scroll(540,1200,240)", rec.calls[1])
	}
}

func TestKeyMapping(t *testing.T) {
	rec := &recorder{ready: true}
	clock := newManualClock()
	var notes []string
	m := newTestMapper(rec, clock, &notes)

	mustInject(t, m, input.Event{Kind: input.KindKeyDown, Key: "KeyA"})
	mustInject(t, m, input.Event{Kind: input.KindKeyDown, Key: "Digit5"})
	mustInject(t, m, input.Event{Kind: input.KindKeyDown, Key: "Space"})
	mustInject(t, m, input.Event{Kind: input.KindKeyDown, Key: "Enter"})
	mustInject(t, m, input.Event{Kind: input.KindKeyUp, Key: "KeyA"}) // ignored

	want := []string{`text("a")`, `text("5")`, `text(" ")`, "text(\"\\n\")"}
	if len(rec.calls) != len(want) {
		t.Fatalf("calls = %v, want %v", rec.calls, want)
	}
	for i, w := range want {
		if rec.calls[i] != w {
			t.Fatalf("call[%d] = %q, want %q", i, rec.calls[i], w)
		}
	}
	if len(notes) != 0 {
		t.Fatalf("notes = %v, want none", notes)
	}
}

func TestUnsupportedKeySendsOneNote(t *testing.T) {
	rec := &recorder{ready: true}
	clock := newManualClock()
	var notes []string
	m := newTestMapper(rec, clock, &notes)

	for i := 0; i < 3; i++ {
		mustInject(t, m, input.Event{Kind: input.KindKeyDown, Key: "ShiftLeft"})
	}
	if len(rec.calls) != 0 {
		t.Fatalf("calls = %v, want none", rec.calls)
	}
	if len(notes) != 1 || notes[0] != "key-unsupported:ShiftLeft" {
		t.Fatalf("notes = %v, want one key-unsupported note", notes)
	}
}

func TestTextUnavailableSendsOneNote(t *testing.T) {
	rec := &recorder{ready: false} // IME off
	clock := newManualClock()
	var notes []string
	m := newTestMapper(rec, clock, &notes)

	for i := 0; i < 3; i++ {
		mustInject(t, m, input.Event{Kind: input.KindKeyDown, Key: "KeyA"})
	}
	if len(rec.calls) != 0 {
		t.Fatalf("calls = %v, want none", rec.calls)
	}
	if len(notes) != 1 || notes[0] != noteTextUnavailable {
		t.Fatalf("notes = %v, want one text-input-unavailable", notes)
	}
}

// TestKeyDownTextPreferred proves the ADR-006 §1 keydown-with-code-point
// extension: when the controller resolves the character (modifier state
// included), it is committed as-is; the physical-code table is only the
// fallback for codes without text.
func TestKeyDownTextPreferred(t *testing.T) {
	rec := &recorder{ready: true}
	clock := newManualClock()
	var notes []string
	m := newTestMapper(rec, clock, &notes)

	mustInject(t, m, input.Event{Kind: input.KindKeyDown, Key: "KeyA", Text: "Ж"})
	if len(rec.calls) != 1 || rec.calls[0] != `text("Ж")` {
		t.Fatalf("calls = %v, want text(\"Ж\")", rec.calls)
	}
	// Shifted punctuation has no physical-code mapping but arrives fine
	// with its code point.
	mustInject(t, m, input.Event{Kind: input.KindKeyDown, Key: "Digit1", Text: "!"})
	if len(rec.calls) != 2 || rec.calls[1] != `text("!")` {
		t.Fatalf("calls = %v, want text(\"!\")", rec.calls)
	}
	if len(notes) != 0 {
		t.Fatalf("notes = %v, want none", notes)
	}
	// No text → fallback table still works.
	mustInject(t, m, input.Event{Kind: input.KindKeyDown, Key: "Space"})
	if len(rec.calls) != 3 || rec.calls[2] != `text(" ")` {
		t.Fatalf("calls = %v, want text(\" \")", rec.calls)
	}
}

func TestRightButtonRejected(t *testing.T) {
	rec := &recorder{ready: true}
	clock := newManualClock()
	var notes []string
	m := newTestMapper(rec, clock, &notes)

	if err := m.Inject(input.Event{Kind: input.KindMouseDown, Button: input.ButtonRight, X: 0.5, Y: 0.5}); err == nil {
		t.Fatal("right button accepted")
	}
	if len(rec.calls) != 0 {
		t.Fatalf("calls = %v, want none", rec.calls)
	}
}

func TestResetClearsNoteThrottle(t *testing.T) {
	rec := &recorder{ready: false}
	clock := newManualClock()
	var notes []string
	m := newTestMapper(rec, clock, &notes)

	mustInject(t, m, input.Event{Kind: input.KindKeyDown, Key: "KeyA"})
	m.reset()
	mustInject(t, m, input.Event{Kind: input.KindKeyDown, Key: "KeyB"})

	if len(notes) != 2 {
		t.Fatalf("notes = %v, want one per session", notes)
	}
}

func TestScaleCoord(t *testing.T) {
	if got := scaleCoord(0, 1080); got != 0 {
		t.Fatalf("scaleCoord(0) = %d", got)
	}
	if got := scaleCoord(1, 1080); got != 1079 {
		t.Fatalf("scaleCoord(1) = %d", got)
	}
	if got := scaleCoord(0.5, 0); got != 0 {
		t.Fatalf("scaleCoord on zero size = %d", got)
	}
}

func TestKeyText(t *testing.T) {
	cases := map[string]struct {
		want string
		ok   bool
	}{
		"KeyZ":        {"z", true},
		"KeyQ":        {"q", true},
		"Digit0":      {"0", true},
		"Numpad9":     {"9", true},
		"Space":       {" ", true},
		"Enter":       {"\n", true},
		"NumpadEnter": {"\n", true},
		"ShiftLeft":   {"", false},
		"F5":          {"", false},
		"Backspace":   {"", false},
		"KeyAExtra":   {"", false}, // wrong length
		"Key":         {"", false}, // too short
	}
	for code, tc := range cases {
		got, ok := keyText(code)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("keyText(%q) = %q,%v want %q,%v", code, got, ok, tc.want, tc.ok)
		}
	}
}
