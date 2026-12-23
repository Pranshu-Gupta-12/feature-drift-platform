package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// The Task 25 test key (packages/auth-middleware/tenant_assertion_test.go).
const testAssertionKeys = "test-k1:AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="

var testAssertionSecret, _ = base64.StdEncoding.DecodeString("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")

// openAssertion checks the MAC independently of the signer and returns the
// claims.
func openAssertion(t *testing.T, token string) authmiddleware.AssertionClaims {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 4 || parts[0] != "v1" || parts[1] != "test-k1" {
		t.Fatalf("not a v1 assertion with key test-k1: %d parts", len(parts))
	}
	m := hmac.New(sha256.New, testAssertionSecret)
	m.Write([]byte(strings.Join(parts[:3], ".")))
	if base64.RawURLEncoding.EncodeToString(m.Sum(nil)) != parts[3] {
		t.Fatal("MAC does not verify")
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	var c authmiddleware.AssertionClaims
	if err := json.Unmarshal(body, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func testSigner(t *testing.T) *assertionSigner {
	t.Helper()
	s, err := newAssertionSigner(assertionConfig{Keys: testAssertionKeys, TTL: authmiddleware.DefaultAssertionTTL, Logins: defaultAssertionLogins})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAssertionSigner_OnePerLogin(t *testing.T) {
	s := testSigner(t)
	now := time.Unix(1700000000, 0)
	s.now = func() time.Time { return now }
	p := &authmiddleware.Principal{TenantID: testTenant, Subject: "user-1"}
	v, err := s.header("query-service", p)
	if err != nil {
		t.Fatal(err)
	}
	toks := strings.Split(v, ",")
	if len(toks) != 2 {
		t.Fatalf("query-service: want 2 assertions, got %d", len(toks))
	}
	jtis := map[string]bool{}
	for i, aud := range []string{"fddp_query", "fddp_metrics_reader"} {
		c := openAssertion(t, toks[i])
		if c.Audience != aud || c.Tenant != testTenant || c.Subject != "user-1" ||
			c.IssuedAt != now.Unix() || c.Expires != now.Unix()+60 || len(c.ID) != 22 {
			t.Errorf("assertion %d: %+v", i, c)
		}
		jtis[c.ID] = true
	}
	if len(jtis) != 2 {
		t.Error("the two assertions share a jti")
	}
	for svc, logins := range defaultAssertionLogins {
		v, err := s.header(svc, p)
		if err != nil || len(strings.Split(v, ",")) != len(logins) {
			t.Errorf("%s: %d assertions, %v", svc, len(strings.Split(v, ",")), err)
		}
	}
	if v, err := s.header("no-such-service", p); v != "" || err != nil {
		t.Errorf("unknown service: %q %v", v, err)
	}
	if strings.Contains(s.describe(), "AAECAw") {
		t.Error("describe() shows key material")
	}
}

func TestAssertionConfig(t *testing.T) {
	for _, k := range []string{"ASSERTION_KEYS", "ASSERTION_TTL", "ASSERTION_LOGINS"} {
		t.Setenv(k, "")
	}
	a, err := assertionFromEnv()
	if err != nil || a.enabled() {
		t.Fatalf("off without ASSERTION_KEYS: %v %v", a.enabled(), err)
	}
	t.Setenv("ASSERTION_KEYS", testAssertionKeys)
	a, err = assertionFromEnv()
	if err != nil || !a.enabled() || a.TTL != 60*time.Second || len(a.Logins["query-service"]) != 2 {
		t.Fatalf("defaults: %+v %v", a, err)
	}
	for _, bad := range []string{"0s", "-1s", "121s", "x"} {
		t.Setenv("ASSERTION_TTL", bad)
		if _, err := assertionFromEnv(); err == nil {
			t.Errorf("ASSERTION_TTL=%s accepted", bad)
		}
	}
	t.Setenv("ASSERTION_TTL", "30s")
	t.Setenv("ASSERTION_LOGINS", "query-service=fddp_query+fddp_metrics_reader; ingestion-service=fddp_ingestion")
	a, err = assertionFromEnv()
	if err != nil || a.TTL != 30*time.Second || len(a.Logins) != 2 || a.Logins["ingestion-service"][0] != "fddp_ingestion" {
		t.Fatalf("custom: %+v %v", a, err)
	}
	for _, bad := range []string{"nope=fddp_x", "query-service", "query-service=Bad-Name", "query-service=a;query-service=b", ";"} {
		t.Setenv("ASSERTION_LOGINS", bad)
		if _, err := assertionFromEnv(); err == nil {
			t.Errorf("ASSERTION_LOGINS=%q accepted", bad)
		}
	}
	if _, err := newAssertionSigner(assertionConfig{Keys: "k:c2hvcnQ="}); err == nil {
		t.Error("a short key was accepted")
	}
}

// The checker sends assertions only on an allowed /v1 request to a built
// operation, never on a refusal or a contract-only (501) operation.
func TestCheck_SendsAssertions(t *testing.T) {
	c := newTestChecker(nil)
	c.assertions = testSigner(t)
	h := newServer(c)

	rec := do(t, h, "POST", "/check/v1/models", user("ml_engineer"))
	v := rec.Header().Get(authmiddleware.TenantAssertionHeader)
	if rec.Code != 200 || v == "" || strings.Contains(v, ",") || openAssertion(t, v).Audience != "fddp_registry" {
		t.Fatalf("registry: %d %d bytes", rec.Code, len(v))
	}
	rec = do(t, h, "GET", "/check/v1/models/m/versions/v/drift", key("query:read"))
	v = rec.Header().Get(authmiddleware.TenantAssertionHeader)
	if rec.Code != 200 || len(strings.Split(v, ",")) != 2 || openAssertion(t, strings.Split(v, ",")[0]).Subject != "key-id-1" {
		t.Fatalf("query with API key: %d", rec.Code)
	}
	for _, tc := range []struct {
		method, path string
		headers      map[string]string
		code         int
	}{
		{"GET", "/check/v1/models", nil, 401},
		{"POST", "/check/v1/models", user("viewer"), 403},
		{"GET", "/check/v1/nope", user("owner"), 404},
		{"GET", "/check/v1/invoices", user("viewer"), 200}, // contract-only: Envoy answers 501
		{"GET", "/check/index.html", nil, 200},             // dashboard
	} {
		rec := do(t, h, tc.method, tc.path, tc.headers)
		if rec.Code != tc.code || rec.Header().Get(authmiddleware.TenantAssertionHeader) != "" {
			t.Errorf("%s %s: %d, assertion header present: %v", tc.method, tc.path, rec.Code, rec.Header().Get(authmiddleware.TenantAssertionHeader) != "")
		}
	}
	// Rate-limited: no assertion either.
	l := &fakeLimiter{decision: limitDecision{Allowed: false, RetryAfter: time.Second}}
	c2 := newTestChecker(l)
	c2.assertions = testSigner(t)
	rec = do(t, newServer(c2), "POST", "/check/v1/models", user("ml_engineer"))
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get(authmiddleware.TenantAssertionHeader) != "" {
		t.Errorf("rate-limited: %d", rec.Code)
	}
	// Without keys the gateway behaves as before (no header).
	rec = do(t, newServer(newTestChecker(nil)), "POST", "/check/v1/models", user("ml_engineer"))
	if rec.Code != 200 || rec.Header().Get(authmiddleware.TenantAssertionHeader) != "" {
		t.Errorf("no keys: %d", rec.Code)
	}
}
