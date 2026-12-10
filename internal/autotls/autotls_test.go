// Package autotls tests cover manager wiring; real issuance needs a
// public domain and is exercised at deployment time (ADR-007).
package autotls

import (
	"context"
	"io"
	"log/slog"
	"testing"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestNewSplitsDomains(t *testing.T) {
	m, err := New("Example.COM, other.example.org", t.TempDir(), testLogger())
	if err != nil {
		t.Fatal(err)
	}
	if err := m.HostPolicy(context.Background(), "example.com"); err != nil {
		t.Fatalf("whitelisted host rejected: %v", err)
	}
	if err := m.HostPolicy(context.Background(), "other.example.org"); err != nil {
		t.Fatalf("second whitelisted host rejected: %v", err)
	}
	if err := m.HostPolicy(context.Background(), "evil.example.net"); err == nil {
		t.Fatal("foreign host must be rejected by HostPolicy")
	}
}

func TestNewRejectsEmpty(t *testing.T) {
	if _, err := New("", t.TempDir(), testLogger()); err == nil {
		t.Fatal("empty domain list must be rejected")
	}
	if _, err := New("  ,  ", t.TempDir(), testLogger()); err == nil {
		t.Fatal("blank domain list must be rejected")
	}
	if _, err := New("example.com", "", testLogger()); err == nil {
		t.Fatal("empty cache dir must be rejected")
	}
}

func TestTLSConfigAndHTTPHandler(t *testing.T) {
	m, err := New("example.com", t.TempDir(), testLogger())
	if err != nil {
		t.Fatal(err)
	}
	cfg := TLSConfig(m)
	if cfg == nil || cfg.GetCertificate == nil {
		t.Fatal("TLSConfig must carry GetCertificate for autocert")
	}
	if HTTPHandler(m) == nil {
		t.Fatal("HTTPHandler must be non-nil")
	}
}

func TestSplitDomains(t *testing.T) {
	got := splitDomains("A.com, b.COM ,,c.net")
	want := []string{"a.com", "b.com", "c.net"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}
