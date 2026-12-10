package passcred

import (
	"strings"
	"testing"
)

func TestHashVerifyRoundtrip(t *testing.T) {
	h, err := Hash("hunter2!")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Fatalf("unexpected PHC prefix: %s", h)
	}
	if err := Verify(h, "hunter2!"); err != nil {
		t.Fatalf("correct password rejected: %v", err)
	}
	if err := Verify(h, "hunter3!"); err == nil {
		t.Fatal("wrong password accepted")
	}
}

func TestHashFreshSalts(t *testing.T) {
	h1, err := Hash("same")
	if err != nil {
		t.Fatal(err)
	}
	h2, err := Hash("same")
	if err != nil {
		t.Fatal(err)
	}
	if h1 == h2 {
		t.Fatal("two hashes of one password must differ (fresh salts)")
	}
	if err := Verify(h1, "same"); err != nil {
		t.Fatalf("verify h1: %v", err)
	}
	if err := Verify(h2, "same"); err != nil {
		t.Fatalf("verify h2: %v", err)
	}
}

func TestVerifyTamperedHash(t *testing.T) {
	h, err := Hash("pw")
	if err != nil {
		t.Fatal(err)
	}
	// Flip one char of the encoded key (last segment).
	i := strings.LastIndex(h, "$")
	tampered := h[:i+1] + string('A'-h[i+1]) + h[i+2:]
	if err := Verify(tampered, "pw"); err == nil {
		t.Fatal("tampered hash must not verify")
	}
}

func TestParseRejectsGarbage(t *testing.T) {
	for _, s := range []string{
		"",
		"argon2id",
		"$argon2id$v=19$m=1,t=1,p=1$onlysalt",
		"$argon2i$v=19$m=19456,t=2,p=1$abcd$abcd",
		"$argon2id$v=16$m=19456,t=2,p=1$abcdefgh$aaaaaaaaaaaaaaaa",
		"$argon2id$v=19$m=19456,t=2,p=1$!!!$!!!!",
		"$argon2id$v=19$badparams$abcdefgh$aaaaaaaaaaaaaaaa",
	} {
		if err := Verify(s, "x"); err == nil {
			t.Fatalf("Verify(%q) must fail", s)
		}
	}
}

func TestHashEmpty(t *testing.T) {
	if _, err := Hash(""); err == nil {
		t.Fatal("empty password must be rejected")
	}
}

func TestGenerateShape(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		pw, err := Generate()
		if err != nil {
			t.Fatal(err)
		}
		if len(pw) != 12 {
			t.Fatalf("len %d, want 12", len(pw))
		}
		for _, r := range pw {
			if !strings.ContainsRune(alphabet, r) {
				t.Fatalf("char %q outside alphabet", r)
			}
		}
		seen[pw] = true
	}
	if len(seen) < 45 {
		t.Fatalf("suspiciously many collisions: %d unique of 50", len(seen))
	}
}
