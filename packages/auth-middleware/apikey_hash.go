package authmiddleware

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
)

// GenerateKey returns a new, cryptographically random raw API key: 32
// bytes from crypto/rand, base64url-encoded without padding, with no
// prefix (the EDD does not specify a prefix scheme, so none is
// invented). This is a format utility only — it establishes what a raw
// key looks like, nothing more. It does not persist anything, does not
// talk to PostgreSQL, and is NOT an API-key issuance endpoint (that
// remains explicitly out of scope — see README.md). The returned raw
// key exists only in the caller's memory; it is the caller's
// responsibility to show it to a user exactly once and never log or
// persist it anywhere.
func GenerateKey() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("authmiddleware: failed to generate random key: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// HashKey returns the deterministic SHA-256 hash of a raw API key,
// hex-encoded. This is the only form of an API key ever persisted
// (packages/db-schema's api_keys.hashed_key) or looked up against — the
// raw key itself must never be stored or logged anywhere.
//
// A fast, deterministic hash (rather than a salted password hash such
// as bcrypt/argon2/scrypt) is required here because api_keys.hashed_key
// is looked up by equality (packages/db-schema/migrations/0010) — a
// salted hash embeds a random per-hash salt and cannot support that
// lookup pattern at all.
func HashKey(rawKey string) string {
	sum := sha256.Sum256([]byte(rawKey))
	return hex.EncodeToString(sum[:])
}
