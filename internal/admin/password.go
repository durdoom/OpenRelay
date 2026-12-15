package admin

// Password hashing for the admin account (first-run setup): argon2id
// with conservative, mobile-friendly parameters. The encoded form is
// self-describing so parameters can drift up later without breaking
// existing hashes.

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

// argon2id parameters: 64 MiB, 3 passes, 1 lane. Pure-Go argon2 costs
// about a second on a small VPS core — fine for one admin login.
const (
	pwMemory  = 64 * 1024
	pwTime    = 3
	pwThreads = 1
	pwKeyLen  = 32
	pwSaltLen = 16
)

// HashPassword derives an argon2id hash encoded as
// argon2id$v=19$m=65536,t=3,p=1$<salt b64>$<hash b64>.
func HashPassword(pw string) (string, error) {
	salt := make([]byte, pwSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("password salt: %w", err)
	}
	key := argon2.IDKey([]byte(pw), salt, pwTime, pwMemory, pwThreads, pwKeyLen)
	return fmt.Sprintf("argon2id$v=19$m=%d,t=%d,p=%d$%s$%s",
		pwMemory, pwTime, pwThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key),
	), nil
}

// VerifyPassword reports whether pw matches the encoded hash. Any
// malformed hash verifies false.
func VerifyPassword(encoded, pw string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 5 || parts[0] != "argon2id" {
		return false
	}
	var m uint32
	var t uint32
	var p uint8
	if _, err := fmt.Sscanf(parts[2], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false
	}
	got := argon2.IDKey([]byte(pw), salt, t, m, p, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// errShortPassword is returned by the setup endpoint for weak secrets.
var errShortPassword = errors.New("password must be at least 8 characters")
