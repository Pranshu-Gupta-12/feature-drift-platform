package authmiddleware

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
)

// This file provides a deterministic, entirely local OIDC provider
// fixture — a fake issuer serving real OIDC discovery metadata and a
// real JWKS over HTTP on 127.0.0.1, with a locally generated RSA key
// signing test tokens. Per the approved Task 10 testing requirement to
// "prefer deterministic local test keys / test OIDC provider fixtures
// rather than depending on a real external IdP during tests," no test
// in this package makes any network call beyond localhost.
//
// The JWT-signing code here is TEST-ONLY: it exists to construct input
// for the real OIDCAuthenticator.Authenticate/go-oidc verification path
// under test. Task 10 never issues tokens in production — only an
// external IdP does that — so this is not "hand-rolled protocol
// cryptography" shipped as product code; it is a minimal fixture
// generator, entirely inside a _test.go file.

func generateTestRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("failed to generate test RSA key: %v", err)
	}
	return key
}

func b64url(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

// signTestJWT builds and RS256-signs a minimal JWT for tests.
func signTestJWT(t *testing.T, key *rsa.PrivateKey, kid string, claims map[string]interface{}) string {
	t.Helper()

	header := map[string]interface{}{"alg": "RS256", "typ": "JWT", "kid": kid}
	headerJSON, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("failed to marshal test JWT header: %v", err)
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("failed to marshal test JWT claims: %v", err)
	}

	signingInput := b64url(headerJSON) + "." + b64url(claimsJSON)
	hashed := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, hashed[:])
	if err != nil {
		t.Fatalf("failed to sign test JWT: %v", err)
	}

	return signingInput + "." + b64url(sig)
}

// signTestJWTWrongKey signs with a DIFFERENT key than the one whose
// public half is published in the test provider's JWKS — used to
// construct an invalid-signature test case.
func signTestJWTWrongKey(t *testing.T, wrongKey *rsa.PrivateKey, kid string, claims map[string]interface{}) string {
	return signTestJWT(t, wrongKey, kid, claims)
}

func rsaPublicJWK(key *rsa.PrivateKey, kid string) map[string]interface{} {
	pub := key.PublicKey
	eBytes := big.NewInt(int64(pub.E)).Bytes()
	return map[string]interface{}{
		"kty": "RSA",
		"kid": kid,
		"use": "sig",
		"alg": "RS256",
		"n":   b64url(pub.N.Bytes()),
		"e":   b64url(eBytes),
	}
}

// testOIDCProvider is a local, deterministic fake OIDC provider: real
// HTTP discovery + JWKS endpoints, backed by a locally generated key.
type testOIDCProvider struct {
	Server *httptest.Server
	Key    *rsa.PrivateKey
	KID    string
	Issuer string // == Server.URL, set after the server starts
}

// newTestOIDCProvider starts a local HTTP server serving OIDC discovery
// metadata and a JWKS containing key's public half under kid. The
// server is closed automatically via t.Cleanup.
func newTestOIDCProvider(t *testing.T, key *rsa.PrivateKey, kid string) *testOIDCProvider {
	t.Helper()

	p := &testOIDCProvider{Key: key, KID: kid}
	mux := http.NewServeMux()

	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"issuer":                                p.Issuer,
			"authorization_endpoint":                p.Issuer + "/auth",
			"token_endpoint":                        p.Issuer + "/token",
			"jwks_uri":                              p.Issuer + "/jwks",
			"response_types_supported":              []string{"id_token"},
			"subject_types_supported":               []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})

	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"keys": []map[string]interface{}{rsaPublicJWK(key, kid)},
		})
	})

	p.Server = httptest.NewServer(mux)
	p.Issuer = p.Server.URL
	t.Cleanup(p.Server.Close)
	return p
}
