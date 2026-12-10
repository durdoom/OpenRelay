package input

import (
	"strings"
	"testing"
)

func TestParseEventValid(t *testing.T) {
	cases := []struct {
		json string
		want Event
	}{
		{`{"kind":"mousemove","x":0.5,"y":0.25}`, Event{Kind: "mousemove", X: 0.5, Y: 0.25}},
		{`{"kind":"mousedown","button":0}`, Event{Kind: "mousedown", Button: 0}},
		{`{"kind":"mouseup","button":2}`, Event{Kind: "mouseup", Button: 2}},
		{`{"kind":"wheel","dy":-120,"dx":0}`, Event{Kind: "wheel", DY: -120}},
		{`{"kind":"keydown","key":"KeyA"}`, Event{Kind: "keydown", Key: "KeyA"}},
		{`{"kind":"keyup","key":"ArrowLeft"}`, Event{Kind: "keyup", Key: "ArrowLeft"}},
		{`{"kind":"keydown","key":"KeyA","text":"Ж"}`, Event{Kind: "keydown", Key: "KeyA", Text: "Ж"}},
		{`{"kind":"keydown","key":"Digit1","text":"!"}`, Event{Kind: "keydown", Key: "Digit1", Text: "!"}},
	}
	for _, c := range cases {
		got, err := ParseEvent([]byte(c.json))
		if err != nil {
			t.Fatalf("ParseEvent(%s): %v", c.json, err)
		}
		if got != c.want {
			t.Fatalf("ParseEvent(%s) = %+v, want %+v", c.json, got, c.want)
		}
	}
}

func TestParseEventInvalid(t *testing.T) {
	cases := []string{
		``,
		`not json`,
		`{}`,
		`{"kind":"teleport","x":1}`,
		`{"kind":"mousemove","x":1.5,"y":0}`,
		`{"kind":"mousemove","x":0,"y":-0.1}`,
		`{"kind":"mousedown","button":3}`,
		`{"kind":"wheel"}`,
		`{"kind":"keydown"}`,
		`{"kind":"keydown","key":""}`,
		// §1 keydown-with-code-point guards.
		`{"kind":"keydown","key":"KeyA","text":"` + strings.Repeat("ж", 40) + `"}`,
		`{"kind":"keyup","key":"KeyA","text":"x"}`,
		`{"kind":"keydown","key":"KeyA","text":"line\u000abreak"}`,
	}
	for _, j := range cases {
		if _, err := ParseEvent([]byte(j)); err == nil {
			t.Fatalf("ParseEvent(%s): expected error", j)
		}
	}
}

func TestParseEventTooLarge(t *testing.T) {
	big := `{"kind":"keydown","key":"` + strings.Repeat("K", 1024) + `"}`
	if _, err := ParseEvent([]byte(big)); err == nil {
		t.Fatal("oversized event must be rejected")
	}
}

func TestVKMapping(t *testing.T) {
	cases := []struct {
		code     string
		wantVK   uint16
		wantExt  bool
		wantOkay bool
	}{
		{"KeyA", 0x41, false, true},
		{"KeyZ", 0x5A, false, true},
		{"Digit0", 0x30, false, true},
		{"Digit9", 0x39, false, true},
		{"Enter", 0x0D, false, true},
		{"Space", 0x20, false, true},
		{"Escape", 0x1B, false, true},
		{"ShiftLeft", 0xA0, false, true},
		{"ShiftRight", 0xA1, false, true},
		{"ControlRight", 0xA3, true, true},
		{"AltRight", 0xA5, true, true},
		{"ArrowLeft", 0x25, true, true},
		{"ArrowDown", 0x28, true, true},
		{"Delete", 0x2E, true, true},
		{"Insert", 0x2D, true, true},
		{"NumpadDivide", 0x6F, true, true},
		{"Numpad0", 0x60, false, true},
		{"F1", 0x70, false, true},
		{"F12", 0x7B, false, true},
		{"MetaLeft", 0x5B, true, true},
		{"ContextMenu", 0x5D, true, true},
		{"Semicolon", 0xBA, false, true},
		{"Backquote", 0xC0, false, true},
		{"NotAKey", 0, false, false},
		{"Key", 0, false, false},
	}
	for _, c := range cases {
		vk, ext, ok := vkFor(c.code)
		if ok != c.wantOkay || (ok && (vk != c.wantVK || ext != c.wantExt)) {
			t.Fatalf("vkFor(%s) = (%#x,%v,%v), want (%#x,%v,%v)",
				c.code, vk, ext, ok, c.wantVK, c.wantExt, c.wantOkay)
		}
	}
}

func TestVKMappingCoversCommonCodes(t *testing.T) {
	// Every code the web UI can reasonably send must resolve; typo-checks
	// the table against the documented KeyboardEvent.code set.
	for _, code := range []string{
		"KeyA", "KeyZ", "KeyM", "Digit1", "Backquote", "Minus", "Equal",
		"BracketLeft", "BracketRight", "Backslash", "Semicolon", "Quote",
		"Comma", "Period", "Slash", "Enter", "NumpadEnter", "Tab", "Space",
		"CapsLock", "Backspace", "Escape", "ContextMenu", "Insert", "Home",
		"PageUp", "Delete", "End", "PageDown", "ArrowRight", "ArrowLeft",
		"ArrowDown", "ArrowUp", "ControlLeft", "ControlRight", "ShiftLeft",
		"ShiftRight", "AltLeft", "AltRight", "MetaLeft", "MetaRight",
		"F1", "F5", "F12", "Numpad0", "Numpad9", "NumpadAdd", "NumpadDecimal",
	} {
		vk, _, ok := vkFor(code)
		if !ok || vk == 0 {
			t.Fatalf("missing VK mapping for %q", code)
		}
	}
}
