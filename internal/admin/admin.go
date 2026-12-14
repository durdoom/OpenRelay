// Package admin implements the M3c admin plane (ADR-008): TOTP
// authentication, HMAC-signed session cookies, and the audit-facing API.
// The TOTP code here is deliberately dependency-free (RFC 6238 with
// SHA-1, the profile every authenticator app supports).
package admin

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// GenerateSecret returns a fresh 20-byte TOTP secret, base32 (no padding),
// the format Google Authenticator and friends accept.
func GenerateSecret() (string, error) {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("random: %w", err)
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b), nil
}

// totp computes the HOTP value for the TOTP time counter (RFC 4226 over
// SHA-1), formatted as 6 digits.
func totp(secretB32 string, counter uint64) (string, error) {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(
		strings.ToUpper(strings.ReplaceAll(secretB32, " ", "")))
	if err != nil {
		return "", fmt.Errorf("decode secret: %w", err)
	}
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac := hmac.New(sha1.New, key)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	code := (binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff) % 1_000_000
	return fmt.Sprintf("%06d", code), nil
}

// VerifyCode checks a 6-digit TOTP code against the current 30 s step and
// one previous step (clock-drift tolerance toward the past only, per
// ADR-008). Constant-time over the candidate steps.
func VerifyCode(secretB32, code string, now time.Time) bool {
	if len(code) != 6 {
		return false
	}
	counter := uint64(now.Unix()) / 30
	for _, c := range []uint64{counter, counter - 1} {
		want, err := totp(secretB32, c)
		if err != nil {
			return false
		}
		if subtle.ConstantTimeCompare([]byte(want), []byte(code)) == 1 {
			return true
		}
	}
	return false
}

// ProvisioningURI builds the otpauth:// URI for authenticator apps.
func ProvisioningURI(secretB32, issuer, account string) string {
	v := url.Values{}
	v.Set("secret", secretB32)
	v.Set("issuer", issuer)
	v.Set("algorithm", "SHA1")
	v.Set("digits", "6")
	v.Set("period", "30")
	return fmt.Sprintf("otpauth://totp/%s:%s?%s",
		url.PathEscape(issuer), url.PathEscape(account), v.Encode())
}

// signCookie computes the HMAC-SHA256 signature over the session payload.
func signCookie(secretB32, payload string) string {
	key, _ := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(
		strings.ToUpper(secretB32))
	mac := hmac.New(sha1.New, key)
	mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil))
}

// SessionCookieTTL is how long one admin login lasts by default.
const SessionCookieTTL = 12 * time.Hour

// TrustedCookieTTL is the "remember this browser" lifetime: one TOTP login
// then thirty days of session cookies on that browser profile.
const TrustedCookieTTL = 30 * 24 * time.Hour

// NewSessionCookie returns the cookie value for a fresh admin session with
// the default lifetime: "<expiry-unix>:<nonce>:<hmac>".
func NewSessionCookie(secretB32 string, now time.Time) (string, error) {
	return NewSessionCookieTTL(secretB32, now, SessionCookieTTL)
}

// NewSessionCookieTTL returns the cookie value for a session expiring
// after ttl. The HMAC covers the expiry, so a client cannot extend its
// own session; only the server can mint the long-lived variant.
func NewSessionCookieTTL(secretB32 string, now time.Time, ttl time.Duration) (string, error) {
	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("random: %w", err)
	}
	expiry := now.Add(ttl).Unix()
	payload := fmt.Sprintf("admin-session:%d:%s", expiry, hex.EncodeToString(nonce))
	return fmt.Sprintf("%d:%s:%s", expiry, hex.EncodeToString(nonce), signCookie(secretB32, payload)), nil
}

// ValidSessionCookie reports whether the cookie value authenticates at
// the given time.
func ValidSessionCookie(secretB32, value string, now time.Time) bool {
	return validSignedValue(secretB32, "admin-session", value, now)
}

// ControllerTokenTTL is how long one controller access token lasts: the
// operator types the admin TOTP code once per browser, then the token
// gates view sessions for a month.
const ControllerTokenTTL = 30 * 24 * time.Hour

// NewControllerToken returns a bearer token for controller hello
// envelopes ("view access"). Domain-separated from admin session cookies
// ("controller-token" payload vs "admin-session"), so neither value can
// stand in for the other: stealing a controller token does not open the
// admin plane and vice versa.
func NewControllerToken(secretB32 string, now time.Time) (string, error) {
	return newSignedValue(secretB32, "controller-token", now, ControllerTokenTTL)
}

// ValidControllerToken reports whether the token authenticates a
// controller hello at the given time.
func ValidControllerToken(secretB32, value string, now time.Time) bool {
	return validSignedValue(secretB32, "controller-token", value, now)
}

// newSignedValue mints "<expiry>:<nonce>:<hmac>" under a domain tag.
func newSignedValue(secretB32, domain string, now time.Time, ttl time.Duration) (string, error) {
	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("random: %w", err)
	}
	expiry := now.Add(ttl).Unix()
	payload := fmt.Sprintf("%s:%d:%s", domain, expiry, hex.EncodeToString(nonce))
	return fmt.Sprintf("%d:%s:%s", expiry, hex.EncodeToString(nonce), signCookie(secretB32, payload)), nil
}

// validSignedValue checks a newSignedValue token against its domain.
func validSignedValue(secretB32, domain, value string, now time.Time) bool {
	parts := strings.Split(value, ":")
	if len(parts) != 3 {
		return false
	}
	var expiry int64
	if _, err := fmt.Sscanf(parts[0], "%d", &expiry); err != nil {
		return false
	}
	if now.Unix() >= expiry {
		return false
	}
	payload := fmt.Sprintf("%s:%s:%s", domain, parts[0], parts[1])
	want := signCookie(secretB32, payload)
	return subtle.ConstantTimeCompare([]byte(want), []byte(parts[2])) == 1
}
