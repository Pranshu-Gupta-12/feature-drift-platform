package authmiddleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

const (
	testClientID  = "test-client-id"
	testKID       = "test-key-1"
	testTenantID  = "22222222-2222-2222-2222-222222222222"
	testSubject   = "user-abc-123"
	testTenantKey = "tenant_id"
	testRoleKey   = "role"
	testScopeKey  = "scope"
)

func baseClaims(issuer string) map[string]interface{} {
	now := time.Now()
	return map[string]interface{}{
		"iss": issuer,
		"sub": testSubject,
		"aud": testClientID,
		"exp": now.Add(time.Hour).Unix(),
		"iat": now.Unix(),
	}
}

// setupOIDCAuthenticator spins up a local test provider and returns a
// real OIDCAuthenticator constructed via the actual NewOIDCAuthenticator
// discovery path (not a bypass) — so every test using it exercises
// genuine OIDC discovery against a local, deterministic fixture, never
// a real external IdP.
func setupOIDCAuthenticator(t *testing.T) (*OIDCAuthenticator, *testOIDCProvider) {
	t.Helper()
	key := generateTestRSAKey(t)
	provider := newTestOIDCProvider(t, key, testKID)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	auth, err := NewOIDCAuthenticator(ctx, OIDCConfig{
		IssuerURL:   provider.Issuer,
		ClientID:    testClientID,
		TenantClaim: testTenantKey,
		RoleClaim:   testRoleKey,
		ScopeClaim:  testScopeKey,
	})
	if err != nil {
		t.Fatalf("NewOIDCAuthenticator (discovery against local test provider) failed: %v", err)
	}
	return auth, provider
}

func requestWithBearer(token string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	return r
}

// validClaims returns a full, valid claim set (tenant + valid role) —
// a convenient starting point for tests that mutate one field.
func validClaims(issuer string) map[string]interface{} {
	c := baseClaims(issuer)
	c[testTenantKey] = testTenantID
	c[testRoleKey] = "viewer"
	return c
}

// ============================================================
// A. Configuration
// ============================================================

func TestNewOIDCAuthenticator_ValidConfig_Succeeds(t *testing.T) {
	auth, _ := setupOIDCAuthenticator(t)
	if auth == nil {
		t.Fatal("expected a non-nil OIDCAuthenticator after successful discovery")
	}
}

func TestNewOIDCAuthenticator_RequiresConfig(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	cases := []struct {
		name string
		cfg  OIDCConfig
	}{
		{"missing issuer", OIDCConfig{ClientID: "c", TenantClaim: "t", RoleClaim: "r", ScopeClaim: "s"}},
		{"missing client id", OIDCConfig{IssuerURL: "https://example.invalid", TenantClaim: "t", RoleClaim: "r", ScopeClaim: "s"}},
		{"missing tenant claim", OIDCConfig{IssuerURL: "https://example.invalid", ClientID: "c", RoleClaim: "r", ScopeClaim: "s"}},
		{"missing role claim", OIDCConfig{IssuerURL: "https://example.invalid", ClientID: "c", TenantClaim: "t", ScopeClaim: "s"}},
		{"missing scope claim", OIDCConfig{IssuerURL: "https://example.invalid", ClientID: "c", TenantClaim: "t", RoleClaim: "r"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewOIDCAuthenticator(ctx, tc.cfg)
			if err == nil {
				t.Fatalf("expected NewOIDCAuthenticator to reject config (%s), got no error", tc.name)
			}
		})
	}
}

// ============================================================
// B. Discovery
// ============================================================

func TestNewOIDCAuthenticator_DiscoveryFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// No server listening on this local port — discovery must fail.
	_, err := NewOIDCAuthenticator(ctx, OIDCConfig{
		IssuerURL:   "http://127.0.0.1:1",
		ClientID:    testClientID,
		TenantClaim: testTenantKey,
		RoleClaim:   testRoleKey,
		ScopeClaim:  testScopeKey,
	})
	if err == nil {
		t.Fatal("expected discovery against an unreachable issuer to fail")
	}
}

// ============================================================
// C. Authorization header / bearer extraction
// ============================================================

func TestOIDCAuthenticator_MissingAuthorizationHeader_Fails(t *testing.T) {
	auth, _ := setupOIDCAuthenticator(t)
	_, err := auth.Authenticate(requestWithBearer(""))
	if err != ErrAuthenticationFailed {
		t.Fatalf("expected ErrAuthenticationFailed for a missing header, got %v", err)
	}
}

func TestOIDCAuthenticator_MalformedAuthorizationHeader_Fails(t *testing.T) {
	auth, _ := setupOIDCAuthenticator(t)

	malformed := []string{"garbage-no-scheme", ":::", "Bearer\t\n"}
	for _, h := range malformed {
		t.Run(h, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			r.Header.Set("Authorization", h)
			_, err := auth.Authenticate(r)
			if err != ErrAuthenticationFailed {
				t.Errorf("expected ErrAuthenticationFailed for malformed header %q, got %v", h, err)
			}
		})
	}
}

func TestOIDCAuthenticator_NonBearerScheme_Fails(t *testing.T) {
	auth, _ := setupOIDCAuthenticator(t)

	r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	r.Header.Set("Authorization", "Basic dXNlcjpwYXNz")
	_, err := auth.Authenticate(r)
	if err != ErrAuthenticationFailed {
		t.Fatalf("expected ErrAuthenticationFailed for Basic auth scheme, got %v", err)
	}
}

func TestOIDCAuthenticator_EmptyBearerToken_Fails(t *testing.T) {
	auth, _ := setupOIDCAuthenticator(t)

	for _, h := range []string{"Bearer", "Bearer "} {
		t.Run(h, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			r.Header.Set("Authorization", h)
			_, err := auth.Authenticate(r)
			if err != ErrAuthenticationFailed {
				t.Errorf("expected ErrAuthenticationFailed for empty bearer token %q, got %v", h, err)
			}
		})
	}
}

func TestOIDCAuthenticator_ValidBearerToken_Succeeds(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)
	token := signTestJWT(t, provider.Key, testKID, validClaims(provider.Issuer))

	_, err := auth.Authenticate(requestWithBearer(token))
	if err != nil {
		t.Fatalf("expected successful authentication with a valid bearer token, got: %v", err)
	}
}

// ============================================================
// D. JWT validation
// ============================================================

func TestOIDCAuthenticator_MalformedJWT_Fails(t *testing.T) {
	auth, _ := setupOIDCAuthenticator(t)

	malformedTokens := []string{
		"not-a-jwt-at-all",
		"only.two-parts",
		"...",
		"a.b.c.d",
		"!!!.###.$$$",
	}
	for _, tok := range malformedTokens {
		t.Run(tok, func(t *testing.T) {
			_, err := auth.Authenticate(requestWithBearer(tok))
			if err != ErrAuthenticationFailed {
				t.Errorf("expected ErrAuthenticationFailed for malformed JWT %q, got %v", tok, err)
			}
		})
	}
}

func TestOIDCAuthenticator_InvalidSignature_Fails(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)
	wrongKey := generateTestRSAKey(t)

	token := signTestJWTWrongKey(t, wrongKey, testKID, validClaims(provider.Issuer))

	_, err := auth.Authenticate(requestWithBearer(token))
	if err != ErrAuthenticationFailed {
		t.Fatalf("expected ErrAuthenticationFailed for a token signed with the wrong key, got %v", err)
	}
}

func TestOIDCAuthenticator_WrongIssuer_Fails(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)

	claims := validClaims("https://a-completely-different-issuer.invalid")
	token := signTestJWT(t, provider.Key, testKID, claims)

	_, err := auth.Authenticate(requestWithBearer(token))
	if err != ErrAuthenticationFailed {
		t.Fatalf("expected ErrAuthenticationFailed for a token with the wrong issuer, got %v", err)
	}
}

func TestOIDCAuthenticator_WrongAudience_Fails(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)

	claims := validClaims(provider.Issuer)
	claims["aud"] = "a-different-client-id"
	token := signTestJWT(t, provider.Key, testKID, claims)

	_, err := auth.Authenticate(requestWithBearer(token))
	if err != ErrAuthenticationFailed {
		t.Fatalf("expected ErrAuthenticationFailed for a token with the wrong audience, got %v", err)
	}
}

func TestOIDCAuthenticator_ExpiredToken_Fails(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)

	claims := validClaims(provider.Issuer)
	claims["exp"] = time.Now().Add(-time.Hour).Unix()
	claims["iat"] = time.Now().Add(-2 * time.Hour).Unix()
	token := signTestJWT(t, provider.Key, testKID, claims)

	_, err := auth.Authenticate(requestWithBearer(token))
	if err != ErrAuthenticationFailed {
		t.Fatalf("expected ErrAuthenticationFailed for an expired token, got %v", err)
	}
}

func TestOIDCAuthenticator_NotYetValidToken_Fails(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)

	claims := validClaims(provider.Issuer)
	claims["nbf"] = time.Now().Add(time.Hour).Unix() // not valid until an hour from now
	token := signTestJWT(t, provider.Key, testKID, claims)

	_, err := auth.Authenticate(requestWithBearer(token))
	if err != ErrAuthenticationFailed {
		t.Fatalf("expected ErrAuthenticationFailed for a not-yet-valid (nbf in the future) token, got %v", err)
	}
}

func TestOIDCAuthenticator_UnsignedToken_Fails(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)

	header := `{"alg":"none","typ":"JWT"}`
	claims := validClaims(provider.Issuer)
	claimsJSON, err := jsonMarshal(claims)
	if err != nil {
		t.Fatalf("failed to marshal claims: %v", err)
	}
	token := b64url([]byte(header)) + "." + b64url(claimsJSON) + "."

	_, err = auth.Authenticate(requestWithBearer(token))
	if err != ErrAuthenticationFailed {
		t.Fatalf("expected ErrAuthenticationFailed for an unsigned (alg=none) token, got %v", err)
	}
}

func TestOIDCAuthenticator_UnknownKeyID_Fails(t *testing.T) {
	// Signed with a real, correctly-matching private key, but under a
	// kid that isn't published in the provider's JWKS.
	auth, provider := setupOIDCAuthenticator(t)

	claims := validClaims(provider.Issuer)
	token := signTestJWT(t, provider.Key, "a-kid-not-in-the-jwks", claims)

	_, err := auth.Authenticate(requestWithBearer(token))
	if err != ErrAuthenticationFailed {
		t.Fatalf("expected ErrAuthenticationFailed for a token with an unresolvable key ID, got %v", err)
	}
}

func TestOIDCAuthenticator_MissingSubject_Fails(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)

	claims := validClaims(provider.Issuer)
	delete(claims, "sub")
	token := signTestJWT(t, provider.Key, testKID, claims)

	_, err := auth.Authenticate(requestWithBearer(token))
	if err != ErrAuthenticationFailed {
		t.Fatalf("expected ErrAuthenticationFailed for a token with no subject, got %v", err)
	}
}

// ============================================================
// E. Principal population
// ============================================================

func TestOIDCAuthenticator_ValidToken_PopulatesCompletePrincipal(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)

	claims := validClaims(provider.Issuer)
	claims[testRoleKey] = "ml_engineer"
	claims[testScopeKey] = "ingest:write"
	token := signTestJWT(t, provider.Key, testKID, claims)

	principal, err := auth.Authenticate(requestWithBearer(token))
	if err != nil {
		t.Fatalf("expected successful authentication, got: %v", err)
	}

	if principal.TenantID != testTenantID {
		t.Errorf("TenantID: got %q, want %q", principal.TenantID, testTenantID)
	}
	if principal.Subject != testSubject {
		t.Errorf("Subject: got %q, want %q", principal.Subject, testSubject)
	}
	if principal.Role != "ml_engineer" {
		t.Errorf("Role: got %q, want %q", principal.Role, "ml_engineer")
	}
	if principal.AuthMethod != "oidc" {
		t.Errorf("AuthMethod: got %q, want %q", principal.AuthMethod, "oidc")
	}
	if len(principal.Scopes) != 1 || principal.Scopes[0] != "ingest:write" {
		t.Errorf("Scopes: got %v, want [ingest:write]", principal.Scopes)
	}
}

// ============================================================
// F. Tenant security
// ============================================================

func TestOIDCAuthenticator_MissingTenantClaim_Fails(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)

	claims := baseClaims(provider.Issuer)
	claims[testRoleKey] = "viewer" // valid role, but no tenant claim
	token := signTestJWT(t, provider.Key, testKID, claims)

	_, err := auth.Authenticate(requestWithBearer(token))
	if err != ErrAuthenticationFailed {
		t.Fatalf("expected ErrAuthenticationFailed when the configured tenant claim is absent, got %v", err)
	}
}

func TestOIDCAuthenticator_EmptyTenantClaim_Fails(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)

	claims := validClaims(provider.Issuer)
	claims[testTenantKey] = ""
	token := signTestJWT(t, provider.Key, testKID, claims)

	_, err := auth.Authenticate(requestWithBearer(token))
	if err != ErrAuthenticationFailed {
		t.Fatalf("expected ErrAuthenticationFailed when the tenant claim is an empty string, got %v", err)
	}
}

func TestOIDCAuthenticator_ValidTenantMapping_Succeeds(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)
	token := signTestJWT(t, provider.Key, testKID, validClaims(provider.Issuer))

	principal, err := auth.Authenticate(requestWithBearer(token))
	if err != nil {
		t.Fatalf("expected successful authentication, got: %v", err)
	}
	if principal.TenantID != testTenantID {
		t.Errorf("TenantID: got %q, want %q", principal.TenantID, testTenantID)
	}
}

func TestOIDCAuthenticator_TenantSpoofing_QueryParamIgnored(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)
	token := signTestJWT(t, provider.Key, testKID, validClaims(provider.Issuer))

	r := httptest.NewRequest(http.MethodGet, "/v1/models?tenant_id=attacker-controlled-tenant", nil)
	r.Header.Set("Authorization", "Bearer "+token)

	principal, err := auth.Authenticate(r)
	if err != nil {
		t.Fatalf("expected successful authentication, got: %v", err)
	}
	if principal.TenantID != testTenantID {
		t.Fatalf("expected TenantID to come only from the verified claim (%q), got %q — a spoofed query param leaked through",
			testTenantID, principal.TenantID)
	}
}

func TestOIDCAuthenticator_TenantSpoofing_HeaderIgnored(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)
	token := signTestJWT(t, provider.Key, testKID, validClaims(provider.Issuer))

	r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("X-Tenant-Id", "attacker-controlled-tenant")
	r.Header.Set("X-Tenant", "attacker-controlled-tenant")

	principal, err := auth.Authenticate(r)
	if err != nil {
		t.Fatalf("expected successful authentication, got: %v", err)
	}
	if principal.TenantID != testTenantID {
		t.Fatalf("expected TenantID to come only from the verified claim (%q), got %q — a spoofed header leaked through",
			testTenantID, principal.TenantID)
	}
}

func TestOIDCAuthenticator_TenantSpoofing_BodyIgnored(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)
	token := signTestJWT(t, provider.Key, testKID, validClaims(provider.Issuer))

	body := strings.NewReader(`{"tenant_id":"attacker-controlled-tenant"}`)
	r := httptest.NewRequest(http.MethodPost, "/v1/models", body)
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")

	principal, err := auth.Authenticate(r)
	if err != nil {
		t.Fatalf("expected successful authentication, got: %v", err)
	}
	if principal.TenantID != testTenantID {
		t.Fatalf("expected TenantID to come only from the verified claim (%q), got %q — a spoofed body field leaked through",
			testTenantID, principal.TenantID)
	}
}

func TestOIDCAuthenticator_TenantSpoofing_PathIgnored(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)
	token := signTestJWT(t, provider.Key, testKID, validClaims(provider.Issuer))

	r := httptest.NewRequest(http.MethodGet, "/v1/tenants/attacker-controlled-tenant/models", nil)
	r.Header.Set("Authorization", "Bearer "+token)

	principal, err := auth.Authenticate(r)
	if err != nil {
		t.Fatalf("expected successful authentication, got: %v", err)
	}
	if principal.TenantID != testTenantID {
		t.Fatalf("expected TenantID to come only from the verified claim (%q), got %q — a spoofed URL path segment leaked through",
			testTenantID, principal.TenantID)
	}
}

// ============================================================
// G. Role mapping (fail-closed authentication boundary)
// ============================================================

func TestOIDCAuthenticator_AllFiveValidRoles_Succeed(t *testing.T) {
	for _, role := range []string{"owner", "admin", "ml_engineer", "viewer", "billing_admin"} {
		t.Run(role, func(t *testing.T) {
			auth, provider := setupOIDCAuthenticator(t)

			claims := validClaims(provider.Issuer)
			claims[testRoleKey] = role
			token := signTestJWT(t, provider.Key, testKID, claims)

			principal, err := auth.Authenticate(requestWithBearer(token))
			if err != nil {
				t.Fatalf("expected successful authentication for role %q, got: %v", role, err)
			}
			if principal.Role != role {
				t.Errorf("Role: got %q, want %q", principal.Role, role)
			}
		})
	}
}

func TestOIDCAuthenticator_MissingRole_FailsAuthentication(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)

	claims := baseClaims(provider.Issuer)
	claims[testTenantKey] = testTenantID
	// no role claim at all
	token := signTestJWT(t, provider.Key, testKID, claims)

	_, err := auth.Authenticate(requestWithBearer(token))
	if err != ErrAuthenticationFailed {
		t.Fatalf("expected ErrAuthenticationFailed when no role claim is present (fail-closed authentication boundary), got: %v", err)
	}
}

func TestOIDCAuthenticator_UnrecognizedRole_FailsAuthentication(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)

	claims := validClaims(provider.Issuer)
	claims[testRoleKey] = "super_admin_with_root_access" // not one of the 5 EDD roles
	token := signTestJWT(t, provider.Key, testKID, claims)

	_, err := auth.Authenticate(requestWithBearer(token))
	if err != ErrAuthenticationFailed {
		t.Fatalf("expected ErrAuthenticationFailed for an unrecognized role claim (fail-closed authentication boundary), got: %v", err)
	}
}

func TestOIDCAuthenticator_RoleCaseMismatch_FailsAuthentication(t *testing.T) {
	// "Owner" (capitalized) must NOT match "owner" — no case-insensitive
	// or partial matching that could smuggle in an unintended role.
	auth, provider := setupOIDCAuthenticator(t)

	claims := validClaims(provider.Issuer)
	claims[testRoleKey] = "Owner"
	token := signTestJWT(t, provider.Key, testKID, claims)

	_, err := auth.Authenticate(requestWithBearer(token))
	if err != ErrAuthenticationFailed {
		t.Fatalf("expected \"Owner\" (wrong case) to fail authentication, got: %v", err)
	}
}

// ============================================================
// H. Scope extraction
// ============================================================

func TestOIDCAuthenticator_ScopeExtraction_SpaceDelimitedString(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)

	claims := validClaims(provider.Issuer)
	claims[testScopeKey] = "ingest:write ingest:read query:read"
	token := signTestJWT(t, provider.Key, testKID, claims)

	principal, err := auth.Authenticate(requestWithBearer(token))
	if err != nil {
		t.Fatalf("expected successful authentication, got: %v", err)
	}
	want := []string{"ingest:write", "ingest:read", "query:read"}
	if len(principal.Scopes) != len(want) {
		t.Fatalf("Scopes: got %v, want %v", principal.Scopes, want)
	}
	for i := range want {
		if principal.Scopes[i] != want[i] {
			t.Errorf("Scopes[%d]: got %q, want %q", i, principal.Scopes[i], want[i])
		}
	}
}

func TestOIDCAuthenticator_ScopeExtraction_JSONArray(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)

	claims := validClaims(provider.Issuer)
	claims[testScopeKey] = []string{"ingest:write", "ingest:read"}
	token := signTestJWT(t, provider.Key, testKID, claims)

	principal, err := auth.Authenticate(requestWithBearer(token))
	if err != nil {
		t.Fatalf("expected successful authentication, got: %v", err)
	}
	if len(principal.Scopes) != 2 || principal.Scopes[0] != "ingest:write" || principal.Scopes[1] != "ingest:read" {
		t.Fatalf("Scopes: got %v, want [ingest:write ingest:read]", principal.Scopes)
	}
}

func TestOIDCAuthenticator_MissingScope_YieldsNilNotError(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)
	token := signTestJWT(t, provider.Key, testKID, validClaims(provider.Issuer)) // no scope claim

	principal, err := auth.Authenticate(requestWithBearer(token))
	if err != nil {
		t.Fatalf("expected successful authentication with no scope claim, got: %v", err)
	}
	if len(principal.Scopes) != 0 {
		t.Fatalf("expected no scopes, got %v", principal.Scopes)
	}
}

func TestOIDCAuthenticator_ScopesSeparateFromRole(t *testing.T) {
	// Scopes must never influence Role or vice versa.
	auth, provider := setupOIDCAuthenticator(t)

	claims := validClaims(provider.Issuer)
	claims[testRoleKey] = "viewer"
	claims[testScopeKey] = "admin:full-access" // scope NAME looks powerful; must not affect Role
	token := signTestJWT(t, provider.Key, testKID, claims)

	principal, err := auth.Authenticate(requestWithBearer(token))
	if err != nil {
		t.Fatalf("expected successful authentication, got: %v", err)
	}
	if principal.Role != "viewer" {
		t.Fatalf("expected Role to remain %q regardless of scope contents, got %q", "viewer", principal.Role)
	}
	if len(principal.Scopes) != 1 || principal.Scopes[0] != "admin:full-access" {
		t.Fatalf("expected Scopes to still contain the raw scope value, got %v", principal.Scopes)
	}
}

// ============================================================
// Middleware integration (Task 8) + AuthMethod
// ============================================================

func TestOIDCAuthenticator_WorksWithExistingMiddleware(t *testing.T) {
	auth, provider := setupOIDCAuthenticator(t)
	token := signTestJWT(t, provider.Key, testKID, validClaims(provider.Issuer))

	var gotPrincipal *Principal
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPrincipal, _ = FromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})
	handler := Middleware(auth)(next)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, requestWithBearer(token))

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 through the existing Task 8 Middleware with a valid OIDC token, got %d", rec.Code)
	}
	if gotPrincipal == nil {
		t.Fatal("expected the Principal to propagate through the existing Middleware")
	}
	if gotPrincipal.TenantID != testTenantID {
		t.Errorf("TenantID: got %q, want %q", gotPrincipal.TenantID, testTenantID)
	}
	if gotPrincipal.AuthMethod != "oidc" {
		t.Errorf("AuthMethod: got %q, want %q", gotPrincipal.AuthMethod, "oidc")
	}
}

func TestOIDCAuthenticator_WorksWithExistingMiddleware_Returns401OnFailure(t *testing.T) {
	auth, _ := setupOIDCAuthenticator(t)

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := Middleware(auth)(next)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, requestWithBearer("not-a-valid-token"))

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 through the existing Task 8 Middleware with an invalid OIDC token, got %d", rec.Code)
	}
}

// ============================================================
// Role list stays consistent with the database (same
// cross-check pattern apikey_lookup_test.go already established)
// ============================================================

func TestOIDCRoles_CompatibleWithUsersRoleConstraint(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("could not determine test file location via runtime.Caller")
	}
	repoRoot := filepath.Join(filepath.Dir(thisFile), "..", "..")
	migrationPath := filepath.Join(repoRoot, "packages", "db-schema", "migrations", "0003_create_users.sql")

	sqlBytes, err := os.ReadFile(migrationPath)
	if err != nil {
		t.Fatalf("could not read %s to cross-check role values: %v", migrationPath, err)
	}
	sql := string(sqlBytes)

	re := regexp.MustCompile(`role\s+TEXT\s+NOT\s+NULL\s+CHECK\s*\(role\s+IN\s*\(([^)]+)\)\)`)
	match := re.FindStringSubmatch(sql)
	if match == nil {
		t.Fatalf("could not find users.role CHECK constraint in %s", migrationPath)
	}

	var dbRoles []string
	for _, r := range strings.Split(match[1], ",") {
		dbRoles = append(dbRoles, strings.Trim(strings.TrimSpace(r), "'"))
	}
	sort.Strings(dbRoles)

	var oidcRoles []string
	for r := range validOIDCRoles {
		oidcRoles = append(oidcRoles, r)
	}
	sort.Strings(oidcRoles)

	if len(dbRoles) != len(oidcRoles) {
		t.Fatalf("validOIDCRoles has %d entries %v, users.role CHECK constraint has %d values %v", len(oidcRoles), oidcRoles, len(dbRoles), dbRoles)
	}
	for i := range dbRoles {
		if dbRoles[i] != oidcRoles[i] {
			t.Fatalf("validOIDCRoles %v does not match users.role CHECK constraint values %v", oidcRoles, dbRoles)
		}
	}
}

// jsonMarshal is a tiny indirection so the "unsigned token" test above
// reads slightly more clearly; it is exactly encoding/json.Marshal.
func jsonMarshal(v interface{}) ([]byte, error) {
	return json.Marshal(v)
}
