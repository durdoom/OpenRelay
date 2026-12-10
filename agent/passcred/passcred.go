// Package passcred manages host password credentials (ADR-005): argon2id
// hashing in PHC form, verification, and password generation. The hash
// never leaves the host; offers carry the plaintext password over the
// relay, and the host verifies it here.
package passcred

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

// Parameters (OWASP-recommended minimum for interactive logins: 19 MiB,
// t=2, p=1). Fixed for hashes this package produces; parsing accepts the
// general form so parameter upgrades stay possible.
const (
	saltLen  = 16
	keyLen   = 32
	defTime  = 2
	defMem   = 19456 // KiB
	defThrds = 1
)

const alphabet = "abcdefghjkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// b64 is the PHC-flavored base64 (standard alphabet, no padding).
var b64 = base64.RawStdEncoding

// Hash derives an argon2id PHC string for the password with a fresh salt.
func Hash(password string) (string, error) {
	if password == "" {
		return "", errors.New("empty password")
	}
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("salt: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt, defTime, defMem, defThrds, keyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, defMem, defTime, defThrds, b64.EncodeToString(salt),
		b64.EncodeToString(key)), nil
}

// Verify checks the password against a PHC hash in constant time.
func Verify(phc, password string) error {
	p, err := parsePHC(phc)
	if err != nil {
		return fmt.Errorf("bad stored hash: %w", err)
	}
	key := argon2.IDKey([]byte(password), p.salt, p.time, p.memory, p.threads, uint32(len(p.key)))
	if subtle.ConstantTimeCompare(key, p.key) != 1 {
		return errors.New("password mismatch")
	}
	return nil
}

type phcParts struct {
	salt, key    []byte
	time, memory uint32
	threads      uint8
}

// parsePHC parses the subset of PHC strings this project writes
// ($argon2id$v=19$m=...,t=...,p=...$salt$key).
func parsePHC(s string) (phcParts, error) {
	var p phcParts
	parts := strings.Split(s, "$")
	// ["", "argon2id", "v=19", "m=..,t=..,p=..", salt, key]
	if len(parts) != 6 || parts[0] != "" {
		return p, errors.New("malformed PHC string")
	}
	if parts[1] != "argon2id" {
		return p, fmt.Errorf("unsupported algorithm %q", parts[1])
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return p, fmt.Errorf("unsupported version %q", parts[2])
	}
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.memory, &p.time, &p.threads); err != nil {
		return p, fmt.Errorf("bad parameters %q", parts[3])
	}
	var err error
	if p.salt, err = b64.DecodeString(parts[4]); err != nil {
		return p, fmt.Errorf("bad salt: %w", err)
	}
	if p.key, err = b64.DecodeString(parts[5]); err != nil {
		return p, fmt.Errorf("bad key: %w", err)
	}
	if len(p.salt) < 8 || len(p.key) < 16 {
		return p, errors.New("salt or key too short")
	}
	return p, nil
}

// Generate returns a random password: 12 chars from an unambiguous
// alphabet (~70 bits of entropy).
func Generate() (string, error) {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("random: %w", err)
	}
	out := make([]byte, len(buf))
	for i, b := range buf {
		out[i] = alphabet[int(b)%len(alphabet)]
	}
	return string(out), nil
}
