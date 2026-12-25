package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

const testTenant = "11111111-1111-4111-8111-111111111111"

// fakeKeys authenticates X-Api-Key values "key-<scope>|..." ("key-" alone:
// no scope); anything else fails.
type fakeKeys struct{}

func (fakeKeys) Authenticate(r *http.Request) (*authmiddleware.Principal, error) {
	v := r.Header.Get(headerAPIKey)
	if !strings.HasPrefix(v, "key-") {
		return nil, authmiddleware.ErrAuthenticationFailed
	}
	var scopes []string
	if s := strings.TrimPrefix(v, "key-"); s != "" {
		scopes = strings.Split(s, "|")
	}
	return &authmiddleware.Principal{TenantID: testTenant, Subject: "key-id-1", Scopes: scopes, AuthMethod: authMethodAPIKey}, nil
}

// fakeOIDC authenticates "Bearer role:<role>"; anything else fails.
type fakeOIDC struct{}

func (fakeOIDC) Authenticate(r *http.Request) (*authmiddleware.Principal, error) {
	v := r.Header.Get(headerAuthorization)
	if !strings.HasPrefix(v, "Bearer role:") {
		return nil, authmiddleware.ErrAuthenticationFailed
	}
	return &authmiddleware.Principal{TenantID: testTenant, Subject: "user-1", Role: strings.TrimPrefix(v, "Bearer role:"), AuthMethod: authMethodOIDC}, nil
}

type fakeLimiter struct {
	calls    int
	tenant   string
	key      string
	decision limitDecision
	err      error
}

func (f *fakeLimiter) Allow(_ context.Context, tenantID, apiKeyID string) (limitDecision, error) {
	f.calls++
	f.tenant, f.key = tenantID, apiKeyID
	return f.decision, f.err
}

func newTestChecker(l *fakeLimiter) *checker {
	if l == nil {
		l = &fakeLimiter{decision: limitDecision{Allowed: true}}
	}
	return &checker{apiKey: fakeKeys{}, oidc: fakeOIDC{}, rbac: rbacpolicy.MustLoad(), limiter: l}
}

func do(t *testing.T, h http.Handler, method, target string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func key(s string) map[string]string { return map[string]string{headerAPIKey: "key-" + s} }
func user(r string) map[string]string {
	return map[string]string{headerAuthorization: "Bearer role:" + r}
}

// The order of checks and every outcome of ADR-0013.
func TestCheck_Outcomes(t *testing.T) {
	h := newServer(newTestChecker(nil))
	cases := []struct {
		name, method, path string
		headers            map[string]string
		want               int
	}{
		{"no credential", "GET", "/check/v1/models", nil, 401},
		{"bad api key", "GET", "/check/v1/models", map[string]string{headerAPIKey: "nope"}, 401},
		{"bad token", "GET", "/check/v1/models", map[string]string{headerAuthorization: "Bearer nope"}, 401},
		{"both credentials", "GET", "/check/v1/models", map[string]string{headerAPIKey: "key-ingest", headerAuthorization: "Bearer role:owner"}, 401},
		{"unauthenticated unknown path", "GET", "/check/v1/nope", nil, 401},
		{"unauthenticated contract-only", "GET", "/check/v1/invoices", nil, 401},
		{"unknown path", "GET", "/check/v1/nope", user("owner"), 404},
		{"wrong method", "PUT", "/check/v1/models", user("owner"), 405},
		// contract-only: allowed here, answered 501 by Envoy's direct response
		{"contract-only (user) to Envoy's 501", "GET", "/check/v1/invoices", user("viewer"), 200},
		{"contract-only (key) to Envoy's 501", "GET", "/check/v1/invoices", key(""), 200},
		// Task 35: keys are managed with human credentials only
		{"API key create with a key", "POST", "/check/v1/api-keys", key("ingest"), 401},
		{"API key create, ml_engineer", "POST", "/check/v1/api-keys", user("ml_engineer"), 403},
		{"API key create, admin", "POST", "/check/v1/api-keys", user("admin"), 200},
		// Task 45: the lists of the Settings page
		{"API key list, ml_engineer", "GET", "/check/v1/api-keys", user("ml_engineer"), 200},
		{"API key list, viewer", "GET", "/check/v1/api-keys", user("viewer"), 403},
		{"API key list with a key", "GET", "/check/v1/api-keys", key("query:read"), 401},
		{"user list, owner", "GET", "/check/v1/users", user("owner"), 200},
		{"user list, admin", "GET", "/check/v1/users", user("admin"), 403},
		{"user list with a key", "GET", "/check/v1/users", key("query:read"), 401},
		{"tenant settings, admin", "GET", "/check/v1/tenant", user("admin"), 403},
		{"tenant settings, owner", "PATCH", "/check/v1/tenant", user("owner"), 200},
		{"contract-only, to Envoy's 501", "GET", "/check/v1/invoices", user("owner"), 200},
		{"suspend a workspace, not on the web (Task 40)", "POST", "/check/v1/internal/tenants/x/suspend", user("owner"), 404},
		{"contract-only, wrong method", "POST", "/check/v1/invoices", user("owner"), 405},
		// Task 37: usage follows billing/invoice read; a key never reads it
		{"usage, billing admin", "GET", "/check/v1/usage", user("billing_admin"), 200},
		{"usage, ML engineer", "GET", "/check/v1/usage", user("ml_engineer"), 403},
		{"usage, viewer", "GET", "/check/v1/usage", user("viewer"), 403},
		{"registry create, ml_engineer", "POST", "/check/v1/models", user("ml_engineer"), 200},
		{"registry create, viewer", "POST", "/check/v1/models", user("viewer"), 403},
		{"registry read, billing_admin", "GET", "/check/v1/models/m1", user("billing_admin"), 403},
		{"registry with api key", "GET", "/check/v1/models", key("query:read"), 401},
		{"baseline read, viewer", "GET", "/check/v1/models/m/versions/v/baselines/b", user("viewer"), 200},
		{"alert rule delete, viewer", "DELETE", "/check/v1/models/m/versions/v/alert-rules/r", user("viewer"), 403},
		{"alert rule delete, admin", "DELETE", "/check/v1/models/m/versions/v/alert-rules/r", user("admin"), 200},
		{"ingest with ingest key", "POST", "/check/v1/predictions", key("ingest"), 200},
		{"ingest with query key", "POST", "/check/v1/predictions", key("query:read"), 403},
		{"ingest with user", "POST", "/check/v1/predictions", user("owner"), 401},
		{"drift with query key", "GET", "/check/v1/models/m/versions/v/drift?window=1d", key("query:read"), 200},
		{"drift with ingest key", "GET", "/check/v1/models/m/versions/v/drift", key("ingest"), 403},
		{"drift with viewer", "GET", "/check/v1/models/m/versions/v/drift", user("viewer"), 200},
		{"drift with billing_admin", "GET", "/check/v1/models/m/versions/v/drift", user("billing_admin"), 403},
		{"channel create with key", "POST", "/check/v1/notification-channels", key("ingest|query:read"), 401},
		{"channel list, admin", "GET", "/check/v1/notification-channels", user("admin"), 200}, // Task 44
		{"channel list, ml_engineer", "GET", "/check/v1/notification-channels", user("ml_engineer"), 403},
		{"channel list with key", "GET", "/check/v1/notification-channels", key("query:read"), 401},
		{"channel verify, ml_engineer", "POST", "/check/v1/notification-channels/c/verify", user("ml_engineer"), 0},
		{"reserved header", "GET", "/check/v1/models", map[string]string{headerAuthorization: "Bearer role:owner", "X-Fddp-Tenant-Id": testTenant}, 400},
		{"reserved header, lower case", "GET", "/check/v1/models", map[string]string{headerAuthorization: "Bearer role:owner", "x-fddp-anything": "1"}, 400},
		{"encoded slash", "GET", "/check/v1/models/a%2Fb", user("owner"), 400},
		{"encoded dot", "GET", "/check/v1/models/%2e%2e/x", user("owner"), 400},
		{"dot-dot", "GET", "/check/v1/models/../api-keys", user("owner"), 400},
		{"double slash", "GET", "/check/v1//models", user("owner"), 400},
		{"no check prefix", "GET", "/v1/models", user("owner"), 404},
		{"check prefix only", "GET", "/checkv1/models", user("owner"), 404},
	}
	policy := rbacpolicy.MustLoad()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			want := c.want
			if want == 0 { // follow the policy file for this one
				want = 403
				if policy.Authorize("ml_engineer", resChannel, "update") {
					want = 200
				}
			}
			rec := do(t, h, c.method, c.path, c.headers)
			if rec.Code != want {
				t.Fatalf("status %d, want %d (body %q)", rec.Code, want, rec.Body.String())
			}
			switch {
			case want == 200:
				if rec.Body.Len() != 0 {
					t.Fatalf("allow has a body: %q", rec.Body.String())
				}
			case want == 401:
				if rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" || strings.TrimSpace(rec.Body.String()) != "unauthorized" {
					t.Fatalf("401 body %q (%s)", rec.Body.String(), rec.Header().Get("Content-Type"))
				}
			default:
				var b errorBody
				if rec.Header().Get("Content-Type") != "application/json" || json.Unmarshal(rec.Body.Bytes(), &b) != nil || b.Error == "" {
					t.Fatalf("error body %q (%s)", rec.Body.String(), rec.Header().Get("Content-Type"))
				}
			}
		})
	}
}

// Every built operation accepts exactly the credential kinds of its service,
// and an OIDC decision is exactly the policy's for every role.
func TestCheck_EveryBuiltOperationFollowsTheServiceRule(t *testing.T) {
	h := newServer(newTestChecker(nil))
	policy := rbacpolicy.MustLoad()
	for _, op := range builtOperations {
		path := "/check" + strings.NewReplacer("{id}", "a", "{version_id}", "b", "{baseline_id}", "c", "{rule_id}", "d", "{feature}", "e", "{job_id}", "f").Replace(op.Pattern)
		for _, role := range policy.Roles() {
			want := 401
			if op.Accept&acceptOIDC != 0 {
				want = 403
				if policy.Authorize(role, op.Resource, op.Action) {
					want = 200
				}
			}
			if got := do(t, h, op.Method, path, user(role)).Code; got != want {
				t.Errorf("%s %s as %s: %d, want %d", op.Method, op.Pattern, role, got, want)
			}
		}
		for _, scope := range []string{"", scopeIngest, scopeQueryRead} {
			want := 401
			if op.Accept&acceptAPIKey != 0 {
				want = 403
				if scope != "" && scope == op.Scope {
					want = 200
				}
			}
			if got := do(t, h, op.Method, path, key(scope)).Code; got != want {
				t.Errorf("%s %s with key scope %q: %d, want %d", op.Method, op.Pattern, scope, got, want)
			}
		}
	}
}

func TestCheck_RateLimit(t *testing.T) {
	l := &fakeLimiter{decision: limitDecision{RetryAfter: 1500 * time.Millisecond}}
	h := newServer(newTestChecker(l))
	rec := do(t, h, "POST", "/check/v1/predictions", key("ingest"))
	if rec.Code != 429 || rec.Header().Get("Retry-After") != "2" {
		t.Fatalf("status %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	if l.tenant != testTenant || l.key != "key-id-1" {
		t.Fatalf("limiter got tenant %q key %q", l.tenant, l.key)
	}
	// users have only the tenant bucket
	l.decision = limitDecision{Allowed: true}
	if rec := do(t, h, "GET", "/check/v1/models", user("viewer")); rec.Code != 200 || l.key != "" {
		t.Fatalf("user: status %d, key bucket %q", rec.Code, l.key)
	}
	// requests not forwarded to a service (refused, or contract-only and
	// answered 501 by Envoy) never reach the limiter
	before := l.calls
	for _, c := range []struct{ m, p string }{{"GET", "/check/v1/invoices"}, {"GET", "/check/v1/nope"}, {"POST", "/check/v1/models"}} {
		do(t, h, c.m, c.p, user("viewer"))
	}
	do(t, h, "GET", "/check/v1/models", nil)
	if l.calls != before {
		t.Fatalf("limiter called for refused requests")
	}
}

// Redis down: the request is still authenticated and authorized, then
// allowed (fail open), and the failure is counted.
func TestCheck_RateLimitFailsOpen(t *testing.T) {
	l := &fakeLimiter{err: errors.New("redis down")}
	c := newTestChecker(l)
	h := newServer(c)
	if rec := do(t, h, "POST", "/check/v1/predictions", key("ingest")); rec.Code != 200 {
		t.Fatalf("status %d, want 200", rec.Code)
	}
	if rec := do(t, h, "POST", "/check/v1/predictions", key("query:read")); rec.Code != 403 {
		t.Fatalf("authorization skipped when Redis is down: %d", rec.Code)
	}
	if c.limiterErrors.Load() != 1 {
		t.Fatalf("fail-open count %d", c.limiterErrors.Load())
	}
	rec := do(t, h, "GET", "/healthz", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"rate_limit_fail_open":1`) {
		t.Fatalf("healthz %d %q", rec.Code, rec.Body.String())
	}
}

// A principal without a tenant is never allowed.
func TestCheck_PrincipalWithoutTenant(t *testing.T) {
	c := newTestChecker(nil)
	c.oidc = authFunc(func(*http.Request) (*authmiddleware.Principal, error) {
		return &authmiddleware.Principal{Role: "owner", AuthMethod: authMethodOIDC}, nil
	})
	if rec := do(t, newServer(c), "GET", "/check/v1/models", user("owner")); rec.Code != 401 {
		t.Fatalf("status %d", rec.Code)
	}
}

// An unknown authentication method fails closed.
func TestCheck_UnknownAuthMethod(t *testing.T) {
	c := newTestChecker(nil)
	c.oidc = authFunc(func(*http.Request) (*authmiddleware.Principal, error) {
		return &authmiddleware.Principal{TenantID: testTenant, Role: "owner", AuthMethod: "mtls"}, nil
	})
	if rec := do(t, newServer(c), "GET", "/check/v1/models", user("owner")); rec.Code != 401 {
		t.Fatalf("status %d", rec.Code)
	}
}

type authFunc func(*http.Request) (*authmiddleware.Principal, error)

func (f authFunc) Authenticate(r *http.Request) (*authmiddleware.Principal, error) { return f(r) }
