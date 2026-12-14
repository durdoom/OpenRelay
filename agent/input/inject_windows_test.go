//go:build windows

package input

import "testing"

func TestPlanKeyTextVsVK(t *testing.T) {
	cases := []struct {
		name        string
		ev          Event
		modsDown    bool
		wantUnicode bool
	}{
		{"cyrillic char", Event{Kind: KindKeyDown, Key: "KeyA", Text: "ж"}, false, true},
		{"ascii char", Event{Kind: KindKeyDown, Key: "KeyA", Text: "a"}, false, true},
		{"shifted char", Event{Kind: KindKeyDown, Key: "Digit1", Text: "!"}, false, true},
		{"space", Event{Kind: KindKeyDown, Key: "Space", Text: " "}, false, true},
		{"shortcut text falls back to VK", Event{Kind: KindKeyDown, Key: "KeyS", Text: "s"}, true, false},
		{"keyup ignores text", Event{Kind: KindKeyUp, Key: "KeyA", Text: "a"}, false, false},
		{"control key", Event{Kind: KindKeyDown, Key: "Enter"}, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := planKey(c.ev, c.modsDown)
			if err != nil {
				t.Fatalf("planKey: %v", err)
			}
			if got.units != nil != c.wantUnicode {
				t.Fatalf("unicode path = %v, want %v (plan %+v)", got.units != nil, c.wantUnicode, got)
			}
			if got.units != nil && got.up {
				t.Fatal("unicode plan must not carry an up flag (down+up are injected together)")
			}
		})
	}
}

func TestPlanKeySurrogatePair(t *testing.T) {
	// U+1D11E musical symbol: one rune, two UTF-16 units.
	got, err := planKey(Event{Kind: KindKeyDown, Key: "KeyX", Text: "𝄞"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.units) != 2 || got.units[0] != 0xD834 || got.units[1] != 0xDD1E {
		t.Fatalf("surrogate units = %v", got.units)
	}
}

func TestPlanKeyMultiChar(t *testing.T) {
	got, err := planKey(Event{Kind: KindKeyDown, Key: "KeyX", Text: "ab"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.units) != 2 || got.units[0] != 'a' || got.units[1] != 'b' {
		t.Fatalf("units = %v", got.units)
	}
}

func TestPlanKeyUnsupportedCode(t *testing.T) {
	if _, err := planKey(Event{Kind: KindKeyDown, Key: "MediaPlay"}, false); err == nil {
		t.Fatal("expected error for unmapped code")
	}
}

func TestInjectTextBuildsDownUpBatch(t *testing.T) {
	// injectText goes straight to SendInput; on a test box without an
	// interactive desktop it may still succeed (session 0 tests) — the
	// contract checked here is the batch shape via planKey, so this test
	// only guards that injectText on empty input is a no-op.
	if err := injectText(nil); err != nil {
		t.Fatalf("empty inject must be a no-op, got %v", err)
	}
}
