package passcred

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestStoreLoadRoundtrip(t *testing.T) {
	dir := t.TempDir()
	hash, err := Store(dir, "operator-secret")
	if err != nil {
		t.Fatal(err)
	}
	pw, gotHash, generated, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	if generated {
		t.Fatal("must load, not generate")
	}
	if pw != "operator-secret" || gotHash != hash {
		t.Fatalf("roundtrip mismatch: pw=%q hash-eq=%v", pw, gotHash == hash)
	}
	if err := Verify(gotHash, "operator-secret"); err != nil {
		t.Fatalf("verify: %v", err)
	}
}

func TestLoadOrCreateGenerates(t *testing.T) {
	dir := t.TempDir()
	pw, hash, generated, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !generated || len(pw) != 12 {
		t.Fatalf("generated=%v len=%d", generated, len(pw))
	}
	if err := Verify(hash, pw); err != nil {
		t.Fatal(err)
	}
	// Stable on reload.
	pw2, _, generated2, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	if generated2 || pw2 != pw {
		t.Fatalf("reload changed password: %q vs %q", pw2, pw)
	}
	// File must be 0600 (POSIX; Windows does not expose the permission
	// bits through Stat).
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(dir, "password.json"))
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Fatalf("cred file mode %o, want 600", mode)
		}
	}
}

func TestCorruptFileRegenerated(t *testing.T) {
	dir := t.TempDir()
	if _, err := Store(dir, "first"); err != nil {
		t.Fatal(err)
	}
	// Tamper: swap the password, breaking hash integrity.
	p := filepath.Join(dir, "password.json")
	if err := os.WriteFile(p, []byte(`{"password":"evil","hash":"x","created_at":""}`), 0o600); err != nil {
		t.Fatal(err)
	}
	pw, hash, generated, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !generated {
		t.Fatal("corrupt credentials must be regenerated")
	}
	if pw == "evil" || Verify(hash, pw) != nil {
		t.Fatal("regenerated credentials must be self-consistent")
	}
}
