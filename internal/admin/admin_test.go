package admin

import (
	"strings"
	"testing"
	"time"
)

// RFC 6238 test vectors (SHA-1 profile, secret "12345678901234567890").
var rfcdSecret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ" // base32 of the ASCII secret

func TestRFC6238Vectors(t *testing.T) {
	cases := []struct {
		unix int64
		want string
	}{
		{59, "287082"},
		{1111111109, "081804"},
		{1111111111, "050471"},
		{1234567890, "005924"},
		{2000000000, "279037"},
	}
	for _, c := range cases {
		now := time.Unix(c.unix, 0)
		if !VerifyCode(rfcdSecret, c.want, now) {
			t.Fatalf("RFC vector t=%d code=%s rejected", c.unix, c.want)
		}
	}
}

func TestVerifyCodeRejections(t *testing.T) {
	now := time.Unix(1111111109, 0)
	for _, bad := range []string{"", "12345", "1234567", "081805", "abcdef", "081804 "} {
		if VerifyCode(rfcdSecret, bad, now) {
			t.Fatalf("code %q must be rejected", bad)
		}
	}
	// Previous step is accepted (drift tolerance); two steps back is not.
	prev := totpAt(t, 1111111109-30)
	if !VerifyCode(rfcdSecret, prev, now) {
		t.Fatal("previous-step code must be accepted")
	}
	old := totpAt(t, 1111111109-60)
	if VerifyCode(rfcdSecret, old, now) {
		t.Fatal("two-steps-old code must be rejected")
	}
}

func totpAt(t *testing.T, unix int64) string {
	t.Helper()
	ctr := uint64(unix) / 30
	code, err := totp(rfcdSecret, ctr)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func TestGenerateSecretShape(t *testing.T) {
	s, err := GenerateSecret()
	if err != nil {
		t.Fatal(err)
	}
	if len(s) != 32 { // 20 bytes → 32 base32 chars, no padding
		t.Fatalf("secret length %d", len(s))
	}
	if strings.Contains(s, "=") {
		t.Fatal("padding must be omitted")
	}
	// Roundtrip: a code for the generated secret verifies.
	if !VerifyCode(s, totpAt2(t, s, time.Now()), time.Now()) {
		t.Fatal("generated secret must verify its own code")
	}
}

func totpAt2(t *testing.T, secret string, now time.Time) string {
	t.Helper()
	code, err := totp(secret, uint64(now.Unix())/30)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func TestSessionCookieRoundtrip(t *testing.T) {
	secret, _ := GenerateSecret()
	now := time.Unix(1_700_000_000, 0)
	val, err := NewSessionCookie(secret, now)
	if err != nil {
		t.Fatal(err)
	}
	if !ValidSessionCookie(secret, val, now.Add(time.Hour)) {
		t.Fatal("fresh cookie must validate an hour later")
	}
	if ValidSessionCookie(secret, val, now.Add(13*time.Hour)) {
		t.Fatal("cookie must expire after TTL")
	}
	if ValidSessionCookie("another-secret", val, now) {
		t.Fatal("cookie bound to its secret")
	}
	// Tampering with any field invalidates.
	if ValidSessionCookie(secret, val+"x", now.Add(time.Hour)) {
		t.Fatal("tampered cookie must fail")
	}
	if ValidSessionCookie(secret, strings.Replace(val, ":", "-expired:", 1), now.Add(time.Hour)) {
		t.Fatal("malformed cookie must fail")
	}
}

func TestProvisioningURI(t *testing.T) {
	got := ProvisioningURI("ABC234", "OpenRelay", "ops@example.com")
	for _, part := range []string{"otpauth://totp/", "secret=ABC234", "issuer=OpenRelay", "period=30", "digits=6"} {
		if !strings.Contains(got, part) {
			t.Fatalf("URI %q missing %q", got, part)
		}
	}
}

// TestControllerToken: roundtrip, expiry, secret binding, tamper — and
// domain separation: a controller token must never validate as an admin
// session cookie and vice versa (ADR-012).
func TestControllerToken(t *testing.T) {
	secret, _ := GenerateSecret()
	now := time.Unix(1_700_000_000, 0)
	tok, err := NewControllerToken(secret, now)
	if err != nil {
		t.Fatal(err)
	}
	if !ValidControllerToken(secret, tok, now.Add(29*24*time.Hour)) {
		t.Fatal("fresh token must validate within TTL")
	}
	if ValidControllerToken(secret, tok, now.Add(31*24*time.Hour)) {
		t.Fatal("token must expire after 30 days")
	}
	if ValidControllerToken("another-secret", tok, now) {
		t.Fatal("token bound to its secret")
	}
	if ValidControllerToken(secret, tok+"x", now.Add(time.Hour)) {
		t.Fatal("tampered token must fail")
	}
	cookie, err := NewSessionCookie(secret, now)
	if err != nil {
		t.Fatal(err)
	}
	if ValidControllerToken(secret, cookie, now.Add(time.Hour)) {
		t.Fatal("admin cookie must not work as a controller token")
	}
	if ValidSessionCookie(secret, tok, now.Add(time.Hour)) {
		t.Fatal("controller token must not work as an admin cookie")
	}
}
