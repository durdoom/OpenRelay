package passcred

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// credFile is the on-disk credential record in the agent state dir
// (ADR-005). Mode 0600, same threat model as agent.json which holds the
// device private seed: anyone who can read this file already owns the host.
// The plaintext is kept so the operator can retrieve the password on
// restart (hashes are not reversible); the hash is the integrity-checked
// working copy used for offer verification.
type credFile struct {
	Password  string `json:"password"`
	Hash      string `json:"hash"`
	CreatedAt string `json:"created_at"`
}

func credPath(stateDir string) string {
	return filepath.Join(stateDir, "password.json")
}

// Store hashes password and writes the credential file. Returns the hash
// for direct use in session.Config.
func Store(stateDir, password string) (string, error) {
	if password == "" {
		return "", errors.New("empty password")
	}
	hash, err := Hash(password)
	if err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(credFile{
		Password:  password,
		Hash:      hash,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode credentials: %w", err)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return "", fmt.Errorf("create state dir: %w", err)
	}
	if err := os.WriteFile(credPath(stateDir), b, 0o600); err != nil {
		return "", fmt.Errorf("write credentials: %w", err)
	}
	return hash, nil
}

// LoadOrCreate returns the stored password and its hash, generating fresh
// credentials when none exist yet. A stored file whose hash no longer
// matches its password is treated as corrupt and regenerated.
func LoadOrCreate(stateDir string) (password, hash string, generated bool, err error) {
	if b, readErr := os.ReadFile(credPath(stateDir)); readErr == nil {
		var cf credFile
		if jsonErr := json.Unmarshal(b, &cf); jsonErr == nil &&
			cf.Password != "" && cf.Hash != "" &&
			Verify(cf.Hash, cf.Password) == nil {
			return cf.Password, cf.Hash, false, nil
		}
		// Corrupt or tampered: fall through and regenerate.
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return "", "", false, fmt.Errorf("read credentials: %w", readErr)
	}
	password, err = Generate()
	if err != nil {
		return "", "", false, err
	}
	hash, err = Store(stateDir, password)
	if err != nil {
		return "", "", false, err
	}
	return password, hash, true, nil
}

// ConstTimeEqual is a helper for tests comparing derived secrets.
func ConstTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
