package identity

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenerateProducesValidIdentity(t *testing.T) {
	id, err := Generate("lab-box")
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if err := id.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if id.Name != "lab-box" {
		t.Fatalf("name %q", id.Name)
	}
	if len(id.DeviceID) != 32 {
		t.Fatalf("device id length %d", len(id.DeviceID))
	}
	seed, err := id.Seed()
	if err != nil || len(seed) != 32 {
		t.Fatalf("seed: %v (len %d)", err, len(seed))
	}
	pub, err := id.PublicKey()
	if err != nil || len(pub) != 32 {
		t.Fatalf("pubkey: %v (len %d)", err, len(pub))
	}
}

func TestGenerateIsUnique(t *testing.T) {
	a, err := Generate("a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := Generate("b")
	if err != nil {
		t.Fatal(err)
	}
	if a.DeviceID == b.DeviceID {
		t.Fatal("identities must be unique")
	}
}

func TestLoadOrCreateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	first, err := LoadOrCreate(dir, "box")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	second, err := LoadOrCreate(dir, "box")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if first.DeviceID != second.DeviceID || first.PrivateKey != second.PrivateKey {
		t.Fatal("identity must be stable across loads")
	}
}

func TestLoadRejectsCorruptFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreate(dir, "x"); err == nil {
		t.Fatal("expected error for corrupt identity file")
	}
}

func TestValidateDetectsIDDivergence(t *testing.T) {
	id, err := Generate("a")
	if err != nil {
		t.Fatal(err)
	}
	id.DeviceID = strings.Repeat("f", 32)
	if err := id.Validate(); err == nil {
		t.Fatal("expected divergence error")
	}
}
