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
	"unicode/utf16"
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
	mouseVirtual   = 0x4000
	mouseAbsolute  = 0x8000
)

// Keyboard flags.
const (
	keyUp       = 0x0002
	keyExtended = 0x0001
	keyUnicode  = 0x0004
)

// vkPacket is the placeholder VK for KEYEVENTF_UNICODE injection: the
// scan field carries the UTF-16 unit instead of a scan code.
const vkPacket = 0xE7

// Modifier VKs that force a keydown back onto the VK path: shortcuts
// (Ctrl+S, Alt+Tab) must stay physical keys, not characters.
const (
	vkControl = 0x11
	vkMenu    = 0x12
)

var (
	user32        = syscall.NewLazyDLL("user32.dll")
	procSendInput = user32.NewProc("SendInput")
	procAsyncKeys = user32.NewProc("GetAsyncKeyState")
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

// modDown reports whether Ctrl or Alt is physically (or injected) down
// on the host right now. Var for tests.
var modDown = func() bool {
	for _, vk := range []uint16{vkControl, vkMenu} {
		r1, _, _ := procAsyncKeys.Call(uintptr(vk))
		if r1 != 0 && uint16(r1)&0x8000 != 0 {
			return true
		}
	}
	return false
}

// keyPlan is the decided injection for one keyboard event: either a
// physical VK press/release or a character typed through KEYEVENTF_UNICODE.
type keyPlan struct {
	vk    uint16
	ext   bool
	up    bool
	units []uint16 // non-nil: Unicode path (down+up injected together)
}

// planKey decides how one keyboard event injects (ADR-004 keyboard
// characters, ADR-006 §1). A keydown carrying Text types the exact
// character the controller's layout produced — layout-independent, so
// Cyrillic, accents and any code point survive — unless Ctrl or Alt is
// down, which means the keystroke is a shortcut and must stay on the
// VK path. Everything else maps KeyboardEvent.code to a VK as before.
func planKey(ev Event, modsDown bool) (keyPlan, error) {
	if ev.Kind == KindKeyDown && ev.Text != "" && !modsDown {
		return keyPlan{units: utf16.Encode([]rune(ev.Text))}, nil
	}
	vk, ext, ok := vkFor(ev.Key)
	if !ok {
		return keyPlan{}, fmt.Errorf("unsupported key %q", ev.Key)
	}
	return keyPlan{vk: vk, ext: ext, up: ev.Kind == KindKeyUp}, nil
}

// injectText types one character atomically: the UTF-16 units down, then
// up, in a single SendInput call so concurrent injections can't interleave.
func injectText(units []uint16) error {
	inputs := make([]winInput, 0, 2*len(units))
	for _, u := range units {
		var down, up winInput
		down.typ, up.typ = 1, 1 // INPUT_KEYBOARD
		binary.LittleEndian.PutUint16(down.payload[0:], vkPacket)
		binary.LittleEndian.PutUint16(down.payload[2:], u)
		binary.LittleEndian.PutUint32(down.payload[4:], keyUnicode)
		binary.LittleEndian.PutUint16(up.payload[0:], vkPacket)
		binary.LittleEndian.PutUint16(up.payload[2:], u)
		binary.LittleEndian.PutUint32(up.payload[4:], keyUnicode|keyUp)
		inputs = append(inputs, down, up)
	}
	return sendInputs(inputs)
}

// sendInputs submits a batch of INPUTs in one SendInput call.
func sendInputs(inputs []winInput) error {
	if len(inputs) == 0 {
		return nil
	}
	r1, _, callErr := procSendInput.Call(
		uintptr(len(inputs)),
		uintptr(unsafe.Pointer(&inputs[0])),
		uintptr(inputSize),
	)
	if r1 != uintptr(len(inputs)) {
		return fmt.Errorf("SendInput: %v", callErr)
	}
	return nil
}

// Inject applies one event (ADR-004).
func (winInjector) Inject(ev Event) error {
	var in winInput
	switch ev.Kind {
	case KindMouseMove:
		// Normalized 0..1 → absolute 0..65535 over the WHOLE virtual
		// desktop (MOUSEEVENTF_VIRTUALDESK): the session remaps a
		// display-relative fraction into virtual-desktop space before
		// dispatching, which is what makes multi-monitor sessions point
		// at the captured display instead of the primary one. The remap
		// is the identity on single-display hosts, so behavior there is
		// byte-identical to the old primary-only mapping.
		x := clamp01(ev.X) * 65535
		y := clamp01(ev.Y) * 65535
		in.setMouse(int32(x+0.5), int32(y+0.5), 0, mouseMove|mouseAbsolute|mouseVirtual)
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
		plan, err := planKey(ev, modDown())
		if err != nil {
			return err
		}
		if plan.units != nil {
			return injectText(plan.units)
		}
		flags := uint32(0)
		if plan.up {
			flags |= keyUp
		}
		if plan.ext {
			flags |= keyExtended
		}
		in.setKey(plan.vk, flags)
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
