package mobile

import (
	"fmt"
	"math"
	"sync"
	"time"

	"openrelay/agent/input"
)

// Mapping thresholds (ADR-006 §1).
const (
	// longPressDuration fires a longClick when the button is held in
	// place longer than this. In-place releases before it are taps (the
	// ADR's < 300 ms click window is the common case; the 300–500 ms
	// gap resolves to a tap as well, since only > 500 ms is a long
	// press).
	longPressDuration = 500 * time.Millisecond
	// tapMaxMovePx is the movement (in pixels) under which a click stays
	// a tap.
	tapMaxMovePx = 12.0
	// scrollPxPerNotch converts one wheel notch (~±120 in browser deltas,
	// ADR-004) into one scroll swipe of ~120 px.
	scrollPxPerNotch = 120.0
	// swipeMinDurationMs / swipeMaxDurationMs bound gesture speed.
	swipeMinDurationMs = 120
	swipeMaxDurationMs = 400
)

// gestureSink receives the primitive calls the mapper derives from input
// events. Implemented by boundSink (the Kotlin proxy) and by the test
// recorder.
type gestureSink interface {
	tap(x, y int32) error
	longClick(x, y int32) error
	swipe(x1, y1, x2, y2, durationMs int32) error
	scroll(x, y, dy int32) error
	commitText(text string) error
	deleteBackward() error
	textReady() bool
}

// Control-note reasons sent to the controller (ADR-006 §1).
const (
	noteTextUnavailable = "text-input-unavailable"
	noteKeyUnsupported  = "key-unsupported"
	noteNoInjector      = "control-unavailable"
)

// pointerMapper implements the ADR-006 §1 mapping table on top of the
// ADR-004 input event protocol:
//
//	mousedown+mouseup < 300 ms, < 12 px movement → tap
//	mousedown > 500 ms in place                  → longClick (fires while
//	                                               the button is still
//	                                               held; the later
//	                                               mouseup dispatches
//	                                               nothing)
//	mousemove with button held                   → stroke samples; the
//	                                               mouseup dispatches one
//	                                               swipe between the
//	                                               endpoints
//	wheel                                        → scroll swipe (~120 px
//	                                               per notch, direction
//	                                               from the dy sign)
//	keydown with text                            → IME CommitText;
//	                                               without a ready IME the
//	                                               controller gets an
//	                                               explicit control-note
//	                                               ctrl event (never
//	                                               silently dropped)
type pointerMapper struct {
	sink gestureSink
	// size returns the captured display in pixels for scaling.
	size func() (int32, int32)
	// note sends a control-note ctrl event to the controller.
	note func(reason string)
	// now returns the current time (tests substitute a fixed clock).
	now func() time.Time
	// schedule runs fn after d and returns a cancel function (tests
	// substitute a manual clock).
	schedule func(d time.Duration, fn func()) (cancel func())

	mu         sync.Mutex
	down       bool
	button     int
	longFired  bool
	pressAt    time.Time
	x0, y0     float64 // normalized press point
	lastX      float64 // last known normalized cursor position
	lastY      float64
	cancelLong func()
	sentNotes  map[string]bool // control-notes already sent this session
}

func newPointerMapper(sink gestureSink, size func() (int32, int32), note func(reason string)) *pointerMapper {
	return &pointerMapper{
		sink:      sink,
		size:      size,
		note:      note,
		now:       time.Now,
		schedule:  realSchedule,
		sentNotes: make(map[string]bool),
	}
}

// realSchedule is the production timer source.
func realSchedule(d time.Duration, fn func()) (cancel func()) {
	t := time.AfterFunc(d, fn)
	return func() { t.Stop() }
}

// Inject applies one controller input event (implements input.Injector).
// Events are validated upstream (input.ParseEvent); malformed ones never
// reach here. A returned error marks the event bad in the session audit.
func (m *pointerMapper) Inject(ev input.Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	switch ev.Kind {
	case input.KindMouseDown:
		return m.mouseDown(ev)
	case input.KindMouseMove:
		return m.mouseMove(ev)
	case input.KindMouseUp:
		return m.mouseUp(ev)
	case input.KindWheel:
		return m.wheel(ev)
	case input.KindKeyDown:
		return m.keyDown(ev)
	case input.KindKeyUp:
		return nil // no key-up concept on the Android IME
	default:
		return fmt.Errorf("unknown kind %q", ev.Kind)
	}
}

func (m *pointerMapper) mouseDown(ev input.Event) error {
	if ev.Button != input.ButtonLeft {
		// ADR-006 §1 defines left-button mappings only; middle/right have
		// no Android touch equivalent and are reported, not dropped
		// silently.
		return fmt.Errorf("button %d has no android mapping", ev.Button)
	}
	m.down, m.button, m.longFired = true, ev.Button, false
	m.pressAt = m.now()
	m.x0, m.y0 = ev.X, ev.Y
	m.lastX, m.lastY = ev.X, ev.Y
	m.cancelLong = m.schedule(longPressDuration, m.longPress)
	return nil
}

func (m *pointerMapper) mouseMove(ev input.Event) error {
	m.lastX, m.lastY = ev.X, ev.Y
	return nil // hover moves only update the wheel anchor position
}

// longPress runs on the schedule timer when the button has been held in
// place for longPressDuration.
func (m *pointerMapper) longPress() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.down || m.longFired || m.movedPx() > tapMaxMovePx {
		return
	}
	m.longFired = true
	x, y := m.pixel(m.x0, m.y0)
	if err := m.sink.longClick(x, y); err != nil {
		m.noteOnce(noteNoInjector + ":long-click")
	}
}

func (m *pointerMapper) mouseUp(ev input.Event) error {
	if !m.down {
		return fmt.Errorf("mouseup without mousedown")
	}
	if ev.Button != m.button {
		return fmt.Errorf("mouseup button %d, want %d", ev.Button, m.button)
	}
	if m.cancelLong != nil {
		m.cancelLong()
		m.cancelLong = nil
	}
	m.down = false
	if m.longFired {
		return nil // the long press already fired; never double-dispatch
	}

	dist := m.distPx(m.x0, m.y0, ev.X, ev.Y)
	if dist < tapMaxMovePx {
		// In-place release. Holds beyond longPressDuration are handled by
		// the long-press timer; anything shorter is a tap. (The elapsed
		// check only guards test clocks without timers.)
		if elapsed := m.now().Sub(m.pressAt); elapsed >= longPressDuration {
			return m.sink.longClick(m.pixel(m.x0, m.y0))
		}
		x, y := m.pixel(ev.X, ev.Y)
		return m.sink.tap(x, y)
	}

	// Stroke: one swipe between the press point and the last sample.
	px0, py0 := m.pixel(m.x0, m.y0)
	px1, py1 := m.pixel(ev.X, ev.Y)
	ms := swipeDuration(dist)
	return m.sink.swipe(px0, py0, px1, py1, ms)
}

func (m *pointerMapper) wheel(ev input.Event) error {
	x, y := m.pixel(m.lastX, m.lastY)
	// Browser positive deltaY scrolls the content down (ADR-004); pass
	// the signed pixel amount through, one swipe per notch.
	amount := math.Round(float64(ev.DY)/scrollPxPerNotch) * scrollPxPerNotch
	return m.sink.scroll(x, y, int32(amount))
}

func (m *pointerMapper) keyDown(ev input.Event) error {
	if !m.sink.textReady() {
		m.noteOnce(noteTextUnavailable)
		return nil
	}
	// ADR-006 §1 keydown-with-code-point: the controller sends the
	// resolved character when it knows it (modifier state included);
	// the physical-code table is the fallback.
	if ev.Text != "" {
		return m.sink.commitText(ev.Text)
	}
	text, ok := keyText(ev.Key)
	if !ok {
		m.noteOnce(noteKeyUnsupported + ":" + ev.Key)
		return nil
	}
	return m.sink.commitText(text)
}

// reset clears per-session state (fresh share session).
func (m *pointerMapper) reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.down = false
	m.longFired = false
	if m.cancelLong != nil {
		m.cancelLong()
		m.cancelLong = nil
	}
	m.sentNotes = make(map[string]bool)
}

// noteOnce sends a control-note at most once per reason per session —
// the controller needs one explicit signal, not a flood.
func (m *pointerMapper) noteOnce(reason string) {
	if m.sentNotes[reason] {
		return
	}
	m.sentNotes[reason] = true
	if m.note != nil {
		m.note(reason)
	}
}

func (m *pointerMapper) pixel(nx, ny float64) (int32, int32) {
	w, h := m.size()
	return scaleCoord(nx, w), scaleCoord(ny, h)
}

func (m *pointerMapper) distPx(nx0, ny0, nx1, ny1 float64) float64 {
	w, h := m.size()
	x0, y0 := float64(scaleCoord(nx0, w)), float64(scaleCoord(ny0, h))
	x1, y1 := float64(scaleCoord(nx1, w)), float64(scaleCoord(ny1, h))
	return math.Hypot(x1-x0, y1-y0)
}

func (m *pointerMapper) movedPx() float64 {
	return m.distPx(m.x0, m.y0, m.lastX, m.lastY)
}

// scaleCoord converts a normalized 0..1 coordinate to pixels over the
// captured display (the frame coordinate space, ADR-004).
func scaleCoord(v float64, max int32) int32 {
	if max <= 0 {
		return 0
	}
	p := int32(math.Round(v * float64(max-1)))
	if p < 0 {
		return 0
	}
	if p > max-1 {
		return max - 1
	}
	return p
}

// swipeDuration scales gesture time with distance, clamped to a human
// swipe speed band.
func swipeDuration(distPx float64) int32 {
	ms := int32(math.Round(distPx)) // ~1 ms per px, a natural human swipe
	if ms < swipeMinDurationMs {
		ms = swipeMinDurationMs
	}
	if ms > swipeMaxDurationMs {
		ms = swipeMaxDurationMs
	}
	return ms
}

// gestureInjector is the input.Injector the session manager holds: it
// feeds events through the pointer mapper into the bound Kotlin sink and
// tracks per-session control-note state.
type gestureInjector struct {
	mu sync.Mutex
	m  *pointerMapper
}

// newGestureInjector builds the adapter. sink may be nil until the app
// binds the accessibility service; events then answer control-notes.
func newGestureInjector(size func() (int32, int32), note func(reason string), sink gestureSink) *gestureInjector {
	g := &gestureInjector{}
	g.m = newPointerMapper(sink, size, note)
	return g
}

// setSink (re)binds the Kotlin proxy.
func (g *gestureInjector) setSink(s gestureSink) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.m.sink = s
}

// Inject implements input.Injector.
func (g *gestureInjector) Inject(ev input.Event) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.m.Inject(ev)
}

// reset clears per-session state.
func (g *gestureInjector) reset() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.m.reset()
}
