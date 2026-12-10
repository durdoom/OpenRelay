// QR onboarding (ADR-008 follow-up): the TOTP enrollment URI renders as a
// half-block QR code straight to the terminal at first start, so the
// operator can scan it instead of hand-typing the secret. Rendering is
// presentation only — the secret stays in the store and the structured log.
package admin

import (
	"fmt"
	"io"

	qrcode "github.com/skip2/go-qrcode"
)

// RenderQR returns a compact half-block ("▀▄█") text rendering of the QR
// code for content, sized for a standard 80-column terminal.
func RenderQR(content string) (string, error) {
	qr, err := qrcode.New(content, qrcode.Low)
	if err != nil {
		return "", fmt.Errorf("qr encode: %w", err)
	}
	return qr.ToSmallString(false), nil
}

// PrintOnboarding writes the first-run enrollment sheet: the QR code plus
// the raw otpauth URI for manual entry. Callers print it when the TOTP
// secret is freshly created or when the -admin-qr flag asks for a re-print.
func (s *Server) PrintOnboarding(w io.Writer) error {
	uri := s.URI()
	qr, err := RenderQR(uri)
	if err != nil {
		return err
	}
	say := func(format string, args ...any) {
		_, _ = fmt.Fprintf(w, format+"\n", args...)
	}
	say("==================================================================")
	say("  Admin TOTP enrollment — scan this QR with your authenticator now")
	say("==================================================================")
	say("")
	for _, line := range splitLines(qr) {
		say("  %s", line)
	}
	say("")
	say("Manual entry URI (same secret):")
	say("  %s", uri)
	say("The 6-digit code rotates every 30 s. Re-print anytime with:")
	say("  openrelay-server -admin-qr")
	return nil
}

// splitLines splits s on "\n" and drops the trailing empty element so the
// caller can re-indent without a trailing blank line.
func splitLines(s string) []string {
	out := make([]string, 0, 32)
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}
