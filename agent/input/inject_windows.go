//go:build windows

// SendInput-based injection (ADR-004): pure Go via syscall.NewLazyDLL; the
// INPUT structure is packed by hand so no unsafe struct mapping is needed.
// Layouts assumed: x64/arm64 (pointer size 8, INPUT = 4+4 pad + 32-byte
// union).
package input

import (
	"encoding/binary"
	"fmt"
	"syscall"
	"unsafe"
)

// Windows mouse flags.
const (
	mouseMove      = 0x0001
	mouseLeftDown  = 0x0002
	mouseLeftUp    = 0x0004
	mouseRightDown = 0x0008
	mouseRightUp   = 0x0010
	mouseMiddleDn  = 0x0020
	mouseMiddleUp  = 0x0040
	mouseWheel     = 0x0800
	mouseAbsolute  = 0x8000
)

// Keyboard flags.
const (
	keyUp       = 0x0002
	keyExtended = 0x0001
)

var (
	user32        = syscall.NewLazyDLL("user32.dll")
	procSendInput = user32.NewProc("SendInput")
)

// winInput mirrors user32 INPUT (x64/arm64): type at 0, 4 bytes padding,
// then the 32-byte union. Mouse and keyboard views overlay the union via
// explicit little-endian writes at fixed offsets:
//
//	mouse:    dx@0 dy@4 data@8 flags@12 time@16 extra@24
//	keyboard: vk@0  scan@2  flags@4 time@8  extra@16
type winInput struct {
	typ     uint32
	_       uint32
	payload [32]byte
}

const inputSize = uint32(unsafe.Sizeof(winInput{}))

func (w *winInput) setMouse(dx, dy int32, data, flags uint32) {
	w.typ = 0 // INPUT_MOUSE
	b := w.payload[:]
	binary.LittleEndian.PutUint32(b[0:], uint32(dx))
	binary.LittleEndian.PutUint32(b[4:], uint32(dy))
	binary.LittleEndian.PutUint32(b[8:], data)
	binary.LittleEndian.PutUint32(b[12:], flags)
	// time (16) and extraInfo (24) stay zero.
}

func (w *winInput) setKey(vk uint16, flags uint32) {
	w.typ = 1 // INPUT_KEYBOARD
	b := w.payload[:]
	binary.LittleEndian.PutUint16(b[0:], vk)
	binary.LittleEndian.PutUint16(b[2:], 0) // scan
	binary.LittleEndian.PutUint32(b[4:], flags)
	// time (8) and extraInfo (16) stay zero.
}

// winInjector injects on the interactive desktop via user32!SendInput.
type winInjector struct{}

// NewInjector returns the platform injector; nil when the platform cannot
// inject (non-Windows today). A nil Injector disables input control.
func NewInjector() Injector { return winInjector{} }

// Inject applies one event (ADR-004).
func (winInjector) Inject(ev Event) error {
	var in winInput
	switch ev.Kind {
	case KindMouseMove:
		// Normalized 0..1 → absolute 0..65535 over the primary monitor,
		// the same space M1 captures (MOUSEEVENTF_ABSOLUTE without
		// VIRTUALDESK).
		x := clamp01(ev.X) * 65535
		y := clamp01(ev.Y) * 65535
		in.setMouse(int32(x+0.5), int32(y+0.5), 0, mouseMove|mouseAbsolute)
	case KindMouseDown, KindMouseUp:
		down := ev.Kind == KindMouseDown
		switch ev.Button {
		case ButtonLeft:
			f := pick(down, mouseLeftDown, mouseLeftUp)
			in.setMouse(0, 0, 0, f)
		case ButtonMiddle:
			f := pick(down, mouseMiddleDn, mouseMiddleUp)
			in.setMouse(0, 0, 0, f)
		case ButtonRight:
			f := pick(down, mouseRightDown, mouseRightUp)
			in.setMouse(0, 0, 0, f)
		default:
			return fmt.Errorf("button %d out of range", ev.Button)
		}
	case KindWheel:
		// Browser positive deltaY scrolls down; Windows positive wheel is
		// forward (up) — negate.
		data := uint32(uint32(-ev.DY))
		in.setMouse(0, 0, data, mouseWheel)
	case KindKeyDown, KindKeyUp:
		vk, ext, ok := vkFor(ev.Key)
		if !ok {
			return fmt.Errorf("unsupported key %q", ev.Key)
		}
		flags := uint32(0)
		if ev.Kind == KindKeyUp {
			flags |= keyUp
		}
		if ext {
			flags |= keyExtended
		}
		in.setKey(vk, flags)
	default:
		return fmt.Errorf("unknown kind %q", ev.Kind)
	}

	r1, _, callErr := procSendInput.Call(
		uintptr(1),
		uintptr(unsafe.Pointer(&in)),
		uintptr(inputSize),
	)
	if r1 != 1 {
		return fmt.Errorf("SendInput: %v", callErr)
	}
	return nil
}

func clamp01(v float64) float64 {
	switch {
	case v < 0:
		return 0
	case v > 1:
		return 1
	default:
		return v
	}
}

func pick(down bool, downF, upF uint32) uint32 {
	if down {
		return downF
	}
	return upF
}
