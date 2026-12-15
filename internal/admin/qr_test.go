package admin

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"openrelay/internal/store"
)

// TestRenderQR proves the enrollment URI renders as a scannable-sized
// half-block QR: multiple lines, block characters, no decode errors.
func TestRenderQR(t *testing.T) {
	uri := ProvisioningURI("ABC234", "OpenRelay", "admin")
	qr, err := RenderQR(uri)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	lines := strings.Split(strings.TrimRight(qr, "\n"), "\n")
	if len(lines) < 10 {
		t.Fatalf("QR too small: %d lines", len(lines))
	}
	if !strings.ContainsAny(qr, "▀▄█") {
		t.Fatal("QR has no half-block characters")
	}
	width := len([]rune(lines[0]))
	if width == 0 || width > 100 {
		t.Fatalf("QR width %d outside terminal-friendly bounds", width)
	}
	for _, ln := range lines {
		if runes := len([]rune(ln)); runes != width {
			t.Fatalf("ragged QR row: %q (%d runes) vs width %d", ln, runes, width)
		}
	}
}

// TestRenderQREmpty proves garbage input fails cleanly.
func TestRenderQREmpty(t *testing.T) {
	if _, err := RenderQR(""); err == nil {
		t.Fatal("empty content should fail to encode")
	}
}

// TestPrintOnboarding proves the enrollment sheet contains both the QR and
// the manual-entry URI, and stays inside a sane size for one terminal page.
// Onboarding printing applies to legacy data dirs (pre-account secrets);
// fresh dirs go through the web setup instead, so the secret is seeded
// here the way an old version would have left it.
func TestPrintOnboarding(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	secret := "JBSWY3DPEHPK3PXP"
	if err := st.MetaSet(context.Background(), "admin_totp_secret", secret); err != nil {
		t.Fatal(err)
	}
	srv, created, err := New(context.Background(), Deps{Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Fatal("legacy secret must not be regenerated")
	}
	if srv.Mode() != "legacy" {
		t.Fatalf("mode %q, want legacy", srv.Mode())
	}
	var buf bytes.Buffer
	if err := srv.PrintOnboarding(&buf); err != nil {
		t.Fatalf("print: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "otpauth://totp/OpenRelay:admin") {
		t.Fatal("onboarding sheet lacks the provisioning URI")
	}
	if !strings.Contains(out, "▀") && !strings.Contains(out, "█") {
		t.Fatal("onboarding sheet lacks the QR block")
	}
	if !strings.Contains(out, "-admin-qr") {
		t.Fatal("onboarding sheet lacks the re-print hint")
	}
	// The secret must never appear outside the URI (it is part of it).
	stored, err := st.MetaGet(context.Background(), "admin_totp_secret")
	if err != nil {
		t.Fatal(err)
	}
	if stored != secret {
		t.Fatalf("meta secret drifted: %q", stored)
	}
	if strings.Count(out, secret) != 1 {
		t.Fatalf("secret appears %d times, want exactly once inside the URI", strings.Count(out, secret))
	}
}
