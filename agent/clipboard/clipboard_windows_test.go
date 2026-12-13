//go:build windows

package clipboard

import (
	"strings"
	"testing"
)

// TestRoundTrip exercises the real Win32 clipboard: save the current
// text, write test strings, read them back, restore the original.
// Keep it short — the user's clipboard is swapped for milliseconds.
func TestRoundTrip(t *testing.T) {
	w := New()
	orig, err := w.ReadText()
	if err != nil {
		t.Fatalf("read original: %v", err)
	}
	restore := func() {
		if orig == "" {
			return
		}
		if err := w.WriteText(orig); err != nil {
			t.Logf("restore clipboard: %v", err)
		}
	}
	t.Cleanup(restore)

	sample := "OpenRelay clipboard probe — ¡héllo, UTF-16! ᨀ"
	if err := w.WriteText(sample); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := w.ReadText()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got != sample {
		t.Fatalf("round trip mismatch:\n got %q\nwant %q", got, sample)
	}

	// Empty string write: the clipboard then holds an empty text.
	if err := w.WriteText(""); err != nil {
		t.Fatalf("write empty: %v", err)
	}
	got, err = w.ReadText()
	if err != nil {
		t.Fatalf("read after empty write: %v", err)
	}
	if strings.ContainsRune(got, 0) {
		t.Fatalf("read text must not contain NUL padding: %q", got)
	}
}
