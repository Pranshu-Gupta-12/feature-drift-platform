package authmiddleware

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestGenerateKey_ProducesValidBase64URLNoPadding(t *testing.T) {
	key, err := GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey returned an error: %v", err)
	}
	if key == "" {
		t.Fatal("GenerateKey returned an empty key")
	}
	if strings.ContainsAny(key, "+/=") {
		t.Fatalf("GenerateKey output contains standard-base64 or padding characters, expected base64url without padding: %q", key)
	}

	decoded, err := base64.RawURLEncoding.DecodeString(key)
	if err != nil {
		t.Fatalf("GenerateKey output does not decode as base64url without padding: %v", err)
	}
	if len(decoded) != 32 {
		t.Fatalf("expected 32 random bytes, decoded to %d bytes", len(decoded))
	}
}

func TestGenerateKey_ProducesUniqueKeys(t *testing.T) {
	seen := make(map[string]bool)
	for i := 0; i < 1000; i++ {
		key, err := GenerateKey()
		if err != nil {
			t.Fatalf("GenerateKey returned an error: %v", err)
		}
		if seen[key] {
			t.Fatalf("GenerateKey produced a duplicate key after %d generations: %q", i, key)
		}
		seen[key] = true
	}
}

func TestHashKey_IsDeterministic(t *testing.T) {
	raw := "some-raw-api-key-value"
	h1 := HashKey(raw)
	h2 := HashKey(raw)
	if h1 != h2 {
		t.Fatalf("HashKey is not deterministic: got %q and %q for the same input", h1, h2)
	}
}

func TestHashKey_DifferentInputsProduceDifferentHashes(t *testing.T) {
	h1 := HashKey("key-one")
	h2 := HashKey("key-two")
	if h1 == h2 {
		t.Fatal("HashKey produced the same hash for two different inputs")
	}
}

func TestHashKey_IsHexSHA256Length(t *testing.T) {
	h := HashKey("anything")
	// SHA-256 produces 32 bytes = 64 hex characters.
	if len(h) != 64 {
		t.Fatalf("expected a 64-character hex SHA-256 digest, got %d characters: %q", len(h), h)
	}
	for _, c := range h {
		if !strings.ContainsRune("0123456789abcdef", c) {
			t.Fatalf("HashKey output contains a non-hex character %q in %q", c, h)
		}
	}
}
