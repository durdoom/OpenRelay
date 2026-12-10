// Package identity manages the agent's persistent device identity: an
// Ed25519 keypair whose device id is derived from the public key, so the id
// can never drift from the key. From M3 the private key moves into
// TPM-backed storage where available; until then it lives in a 0600 file.
package identity

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Identity is the agent's long-term device identity.
type Identity struct {
	DeviceID   string `json:"device_id"`      // hex(sha256(pubkey)[:16]), 32 chars
	Name       string `json:"name,omitempty"` // human-readable device name
	PrivateKey string `json:"private_key"`    // base64 Ed25519 seed
	CreatedAt  string `json:"created_at"`     // RFC 3339
}

// Generate creates a fresh identity with the given display name.
func Generate(name string) (*Identity, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate key: %w", err)
	}
	return fromSeed(priv.Seed(), name, time.Now().UTC()), nil
}

func fromSeed(seed []byte, name string, created time.Time) *Identity {
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	sum := sha256.Sum256(pub)
	return &Identity{
		DeviceID:   hex.EncodeToString(sum[:16]),
		Name:       name,
		PrivateKey: base64.StdEncoding.EncodeToString(seed),
		CreatedAt:  created.Format(time.RFC3339),
	}
}

// LoadOrCreate loads the identity from <stateDir>/agent.json or creates and
// persists a new one.
func LoadOrCreate(stateDir, name string) (*Identity, error) {
	path := filepath.Join(stateDir, "agent.json")
	if b, err := os.ReadFile(path); err == nil {
		var id Identity
		if err := json.Unmarshal(b, &id); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		if err := id.Validate(); err != nil {
			return nil, fmt.Errorf("invalid identity in %s: %w", path, err)
		}
		return &id, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	id, err := Generate(name)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	if err := save(path, id); err != nil {
		return nil, err
	}
	return id, nil
}

func save(path string, id *Identity) error {
	b, err := json.MarshalIndent(id, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// Seed decodes the private seed bytes.
func (id *Identity) Seed() ([]byte, error) {
	b, err := base64.StdEncoding.DecodeString(id.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("decode seed: %w", err)
	}
	if len(b) != ed25519.SeedSize {
		return nil, fmt.Errorf("seed size %d, want %d", len(b), ed25519.SeedSize)
	}
	return b, nil
}

// PublicKey derives the public key for this identity.
func (id *Identity) PublicKey() (ed25519.PublicKey, error) {
	seed, err := id.Seed()
	if err != nil {
		return nil, err
	}
	return ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey), nil
}

// PublicKeyBase64 returns the raw 32-byte public key, base64 encoded (the
// hello wire format, ADR-005).
func (id *Identity) PublicKeyBase64() (string, error) {
	pub, err := id.PublicKey()
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(pub), nil
}

// Sign returns the Ed25519 signature over data using the device key.
func (id *Identity) Sign(data []byte) ([]byte, error) {
	seed, err := id.Seed()
	if err != nil {
		return nil, err
	}
	priv := ed25519.NewKeyFromSeed(seed)
	return ed25519.Sign(priv, data), nil
}

// Validate checks structural integrity: the stored device id must match the
// stored key.
func (id *Identity) Validate() error {
	raw, err := hex.DecodeString(id.DeviceID)
	if err != nil || len(raw) != 16 {
		return errors.New("device_id must be 32 hex chars (16 bytes)")
	}
	pub, err := id.PublicKey()
	if err != nil {
		return err
	}
	sum := sha256.Sum256(pub)
	if got := hex.EncodeToString(sum[:16]); got != id.DeviceID {
		return errors.New("device_id does not match stored key")
	}
	return nil
}
