// Package input defines the controller→host input event protocol carried as
// text frames on the media DataChannel (ADR-004), and the host-side
// injection interface. Parsing and validation are platform-independent;
// actual injection is Windows-only today (SendInput, no CGO).
package input

import (
	"encoding/json"
	"fmt"
	"unicode"
	"unicode/utf8"
)

// Event kinds.
const (
	KindMouseMove = "mousemove"
	KindMouseDown = "mousedown"
	KindMouseUp   = "mouseup"
	KindWheel     = "wheel"
	KindKeyDown   = "keydown"
	KindKeyUp     = "keyup"
)

// Button numbers (browser convention).
const (
	ButtonLeft   = 0
	ButtonMiddle = 1
	ButtonRight  = 2
)

// Event is one controller input event. Coordinates are normalized 0..1 over
// the captured display so both sides stay resolution-independent.
type Event struct {
	Kind   string  `json:"kind"`
	X      float64 `json:"x,omitempty"`
	Y      float64 `json:"y,omitempty"`
	Button int     `json:"button,omitempty"`
	DX     int     `json:"dx,omitempty"`
	DY     int     `json:"dy,omitempty"`
	Key    string  `json:"key,omitempty"`
	// Text carries the resolved code point for keydown (ADR-006 §1
	// keydown-with-code-point): the exact character the controller's
	// layout produced, including modifier state. The Windows injector
	// types it via KEYEVENTF_UNICODE — layout-independent, so Cyrillic,
	// accents and any code point survive a controller/host layout
	// mismatch — unless Ctrl or Alt is down (shortcuts stay VK-based).
	// The Android host commits it through the OpenRelay IME.
	Text string `json:"text,omitempty"`
	// TS is the controller's monotonic send timestamp (ms). The host
	// echoes it in the next cursor envelope so the controller can
	// measure the input round trip (stream HUD); purely observational.
	TS int64 `json:"ts,omitempty"`
}

// maxEventBytes bounds one text frame; legitimate events are tiny.
const maxEventBytes = 512

// maxTextBytes bounds the keydown code point (ADR-006 §1): single runes
// are the norm, short strings cover composed input.
const maxTextBytes = 64

// ParseEvent decodes and validates one input event from a text frame.
func ParseEvent(data []byte) (Event, error) {
	if len(data) == 0 || len(data) > maxEventBytes {
		return Event{}, fmt.Errorf("event size %d out of range", len(data))
	}
	var ev Event
	if err := json.Unmarshal(data, &ev); err != nil {
		return Event{}, fmt.Errorf("decode: %w", err)
	}
	switch ev.Kind {
	case KindMouseMove:
		if ev.X < 0 || ev.X > 1 || ev.Y < 0 || ev.Y > 1 {
			return Event{}, fmt.Errorf("coordinates (%f,%f) outside 0..1", ev.X, ev.Y)
		}
	case KindMouseDown, KindMouseUp:
		if ev.Button < ButtonLeft || ev.Button > ButtonRight {
			return Event{}, fmt.Errorf("button %d out of range", ev.Button)
		}
	case KindWheel:
		if ev.DX == 0 && ev.DY == 0 {
			return Event{}, fmt.Errorf("wheel delta is zero")
		}
	case KindKeyDown, KindKeyUp:
		if ev.Key == "" {
			return Event{}, fmt.Errorf("missing key")
		}
		if ev.Text != "" {
			if !utf8.ValidString(ev.Text) || len(ev.Text) > maxTextBytes {
				return Event{}, fmt.Errorf("text must be valid UTF-8 up to %d bytes", maxTextBytes)
			}
			for _, r := range ev.Text {
				if unicode.IsControl(r) {
					return Event{}, fmt.Errorf("text must not contain control characters")
				}
			}
			if ev.Kind != KindKeyDown {
				return Event{}, fmt.Errorf("text is only valid on keydown")
			}
		}
	default:
		return Event{}, fmt.Errorf("unknown kind %q", ev.Kind)
	}
	return ev, nil
}

// Injector applies one event to the host. Implementations must be safe for
// concurrent use.
type Injector interface {
	Inject(ev Event) error
}

// InjectorFunc adapts a function to the Injector interface.
type InjectorFunc func(ev Event) error

// Inject implements Injector.
func (f InjectorFunc) Inject(ev Event) error { return f(ev) }
