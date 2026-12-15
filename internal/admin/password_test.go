package admin

import (
	"strings"
	"testing"
)

func TestPasswordHashRoundtrip(t *testing.T) {
	enc, err := HashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(enc, "argon2id$v=19$m=65536,t=3,p=1$") {
		t.Fatalf("encoded form: %q", enc)
	}
	if !VerifyPassword(enc, "correct horse battery") {
		t.Fatal("correct password must verify")
	}
	if VerifyPassword(enc, "wrong horse") {
		t.Fatal("wrong password must not verify")
	}
	// Two hashes of the same password differ (fresh salt).
	enc2, err := HashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if enc == enc2 {
		t.Fatal("salts must differ")
	}
}

func TestVerifyPasswordMalformed(t *testing.T) {
	for _, bad := range []string{
		"",
		"plaintext",
		"argon2id$v=19$m=65536,t=3,p=1",        // no salt/hash
		"argon2i$v=19$m=65536,t=3,p=1$AA$AA",   // wrong variant
		"argon2id$v=19$m=x,t=3,p=1$AA$AA",      // bad params
		"argon2id$v=19$m=65536,t=3,p=1$!!!$AA", // bad salt b64
	} {
		if VerifyPassword(bad, "pw") {
			t.Fatalf("malformed hash %q must not verify", bad)
		}
	}
}
