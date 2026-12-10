// Package pin implements the M1 interim pairing check (ADR-003): a short
// shared secret the controller includes in its offer and the host verifies
// in constant time. M3 replaces this with per-device argon2id passwords.
package pin

import "crypto/subtle"

// Normalize trims whitespace and drops interior spaces so "123 456" and
// "123456" match. An empty result is invalid (Check rejects it).
func Normalize(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			continue
		}
		out = append(out, c)
	}
	return string(out)
}

// Check compares expected and got in constant time. An empty expected PIN
// disables pairing entirely (never do this outside throwaway dev runs).
func Check(expected, got string) bool {
	if expected == "" {
		return true
	}
	g := Normalize(got)
	e := Normalize(expected)
	if len(g) == 0 || len(g) != len(e) {
		// PIN length is not secret (it is visible on the wire in the offer),
		// so a plain length check before the constant-time compare is fine.
		return false
	}
	return subtle.ConstantTimeCompare([]byte(g), []byte(e)) == 1
}
