package store

import (
	"context"
	"errors"
	"testing"
)

// TestDevicePreviews covers the previews toggle: the column defaults to
// on, SetDevicePreviews flips it, ErrNotFound for unknown ids.
func TestDevicePreviews(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	id := "33333333333333333333333333333333"
	if err := s.UpsertDevice(ctx, Device{ID: id, Name: "pc", Platform: "windows"}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	d, err := s.GetDevice(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !d.Previews {
		t.Fatal("previews must default to on")
	}
	if err := s.SetDevicePreviews(ctx, id, false); err != nil {
		t.Fatalf("set off: %v", err)
	}
	if d, err = s.GetDevice(ctx, id); err != nil {
		t.Fatalf("get after off: %v", err)
	}
	if d.Previews {
		t.Fatal("previews must be off after SetDevicePreviews(false)")
	}
	if err := s.SetDevicePreviews(ctx, "ffffffffffffffffffffffffffffffff", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown device: %v", err)
	}
	// Re-upsert must not resurrect the admin's choice (upsert does not
	// touch the column).
	if err := s.UpsertDevice(ctx, Device{ID: id, Name: "pc2", Platform: "windows"}); err != nil {
		t.Fatalf("re-upsert: %v", err)
	}
	if d, err = s.GetDevice(ctx, id); err != nil {
		t.Fatalf("get after re-upsert: %v", err)
	}
	if d.Previews {
		t.Fatal("re-upsert must not reset the previews toggle")
	}
}
