// Package input defines the controller→host input event protocol carried as
// text frames on the media DataChannel (ADR-004), and the host-side
// injection interface. Parsing and validation are platform-independent;
// actual injection is Windows-only today (SendInput, no CGO).
package input

import (
	"encoding/json"
	"fmt"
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
}

// maxEventBytes bounds one text frame; legitimate events are tiny.
const maxEventBytes = 512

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
