package main

// Gateway end-to-end suite (Task 23, ADR-0013): real Envoy, this auth
// service, the six real services, PostgreSQL and Redis. It runs only when
// the harness has started all of them (GATEWAY_E2E_URL set); otherwise every
// test skips. Environment:
//
//	GATEWAY_E2E_URL           Envoy's public listener, e.g. http://localhost:18000
//	GATEWAY_E2E_SERVICES      name=url,... direct URLs of the six services
//	GATEWAY_E2E_MINT_URL      the harness OIDC issuer's POST /mint
//	GATEWAY_E2E_AUD           audiences every service and the gateway accept
//	GATEWAY_E2E_GATEWAY_AUD   an audience only the gateway (and not the
//	                          query service) accepts
//	TEST_POSTGRES_OWNER_DSN   fixtures (as the table owner)

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

const upstreamHeader = "X-Envoy-Upstream-Service-Time" // set only on responses Envoy proxied from a service

type e2eEnv struct {
	gw       string
	services map[string]string
	mint     string
	aud      []string
	gwAud    string
	tenant   string
	model    string
	version  string
	suspend  string
	keys     map[string]string // name -> raw key
	client   *http.Client
}

var e2e *e2eEnv

func setupE2E(t *testing.T) *e2eEnv {
	t.Helper()
	gw := os.Getenv("GATEWAY_E2E_URL")
	if gw == "" {
		t.Skip("GATEWAY_E2E_URL not set: the gateway end-to-end suite runs in the harness only")
	}
	if e2e != nil {
		return e2e
	}
	env := &e2eEnv{gw: strings.TrimRight(gw, "/"), services: map[string]string{}, mint: os.Getenv("GATEWAY_E2E_MINT_URL"),
		aud: strings.Split(os.Getenv("GATEWAY_E2E_AUD"), ","), gwAud: os.Getenv("GATEWAY_E2E_GATEWAY_AUD"),
		keys: map[string]string{}, client: &http.Client{Timeout: 20 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	for _, kv := range strings.Split(os.Getenv("GATEWAY_E2E_SERVICES"), ",") {
		if name, u, ok := strings.Cut(kv, "="); ok {
			env.services[name] = strings.TrimRight(u, "/")
		}
	}
	for _, op := range builtOperations {
		if env.services[op.Service] == "" {
			t.Fatalf("GATEWAY_E2E_SERVICES has no URL for %s", op.Service)
		}
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, os.Getenv("TEST_POSTGRES_OWNER_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	q := func(sql string, args ...interface{}) string {
		var s string
		if err := pool.QueryRow(ctx, sql, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return s
	}
	env.tenant = q(`INSERT INTO tenants (name, tier, region, status) VALUES ('t23-gw', 'free', 'eu', 'active') RETURNING id::text`)
	env.suspend = q(`INSERT INTO tenants (name, tier, region, status) VALUES ('t23-gw-suspended', 'free', 'eu', 'suspended') RETURNING id::text`)
	env.model = q(`INSERT INTO models (tenant_id, name) VALUES ($1::uuid, 't23') RETURNING id::text`, env.tenant)
	env.version = q(`INSERT INTO model_versions (model_id, tenant_id, version_label, feature_schema, status)
		VALUES ($1::uuid, $2::uuid, 'v1', '{"x":"number"}', 'active') RETURNING id::text`, env.model, env.tenant)
	for name, spec := range map[string]struct {
		tenant, scopes string
		revoked        bool
	}{
		"ingest": {env.tenant, "{ingest}", false}, "query": {env.tenant, "{query:read}", false}, "none": {env.tenant, "{}", false},
		"rl": {env.tenant, "{query:read}", false}, "revoked": {env.tenant, "{ingest,query:read}", true},
		"suspended": {env.suspend, "{ingest,query:read}", false},
	} {
		raw, err := authmiddleware.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		revoked := "NULL"
		if spec.revoked {
			revoked = "now()"
		}
		q(`INSERT INTO api_keys (tenant_id, hashed_key, scopes, revoked_at) VALUES ($1::uuid, $2, $3::text[], `+revoked+`) RETURNING id::text`,
			spec.tenant, authmiddleware.HashKey(raw), spec.scopes)
		env.keys[name] = raw
	}
	e2e = env
	return env
}

func (e *e2eEnv) token(t *testing.T, role string, aud []string) string {
	t.Helper()
	claims, _ := json.Marshal(map[string]interface{}{"sub": "t23-" + role, "tenant_id": e.tenant, "role": role, "scope": "", "aud": aud})
	resp, err := e.client.Post(e.mint, "application/json", bytes.NewReader(claims))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("mint: %d", resp.StatusCode)
	}
	return string(b)
}

type cred map[string]string

func (e *e2eEnv) bearer(t *testing.T, role string) cred {
	return cred{"Authorization": "Bearer " + e.token(t, role, e.aud)}
}
func (e *e2eEnv) apiKey(name string) cred { return cred{"X-Api-Key": e.keys[name]} }

// direct is c for a call straight to a service. Since Task 25 a service's
// login needs a tenant assertion, which only the gateway signs; for the
// comparison the direct call gets one minted here with the harness key
// (TEST_ASSERTION_KEY) for the fixture tenant, so the service decides
// exactly as before. A principal of another tenant (the suspended key) is
// refused by the service either way. Without the key: c unchanged.
func (e *e2eEnv) direct(t *testing.T, service string, c cred) cred {
	t.Helper()
	spec := os.Getenv("TEST_ASSERTION_KEY")
	if spec == "" {
		return c
	}
	s, err := newAssertionSigner(assertionConfig{Keys: spec, TTL: authmiddleware.DefaultAssertionTTL, Logins: defaultAssertionLogins})
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.header(service, &authmiddleware.Principal{TenantID: e.tenant, Subject: "t25-direct"})
	if err != nil {
		t.Fatal(err)
	}
	out := cred{authmiddleware.TenantAssertionHeader: v}
	for k, val := range c {
		out[k] = val
	}
	return out
}

type result struct {
	status   int
	upstream bool
	ctype    string
	retry    string
	body     string
	csp      string // Content-Security-Policy: set only on the dashboard route (Task 24)
}

func (e *e2eEnv) send(t *testing.T, base, method, path string, c cred, body []byte) result {
	t.Helper()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, base+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range c {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s%s: %v", method, base, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	return result{status: resp.StatusCode, upstream: resp.Header.Get(upstreamHeader) != "", ctype: resp.Header.Get("Content-Type"),
		retry: resp.Header.Get("Retry-After"), body: string(b), csp: resp.Header.Get("Content-Security-Policy")}
}

// stage classifies a response: the authentication/authorization stage's
// refusals keep their code, everything else "passed" the checks.
func stage(code int) string {
	if code == 401 || code == 403 {
		return strconv.Itoa(code)
	}
	return "passed"
}

// bodyFor gives mutating operations an empty JSON object: every service
// validates the body after its own checks, so nothing is ever written.
func bodyFor(method string) []byte {
	if method == "POST" || method == "PATCH" {
		return []byte("{}")
	}
	return nil
}

// Path parameters that are not UUIDs: the services refuse them (400) after
// authorization, so no request reaches a repository.
var e2eFill = strings.NewReplacer("{id}", "not-a-uuid", "{version_id}", "not-a-uuid", "{baseline_id}", "not-a-uuid",
	"{rule_id}", "not-a-uuid", "{feature}", "x", "{job_id}", "not-a-uuid")

// T23 (both checks, G3): for every built operation and every kind of
// principal, the gateway's decision at the authentication/authorization
// stage equals the service's own; what the gateway lets through is the
// service's answer, unchanged.
func TestGatewayE2E_DecisionsMatchTheServices(t *testing.T) {
	e := setupE2E(t)
	creds := map[string]cred{
		"none":          {},
		"invalid-token": {"Authorization": "Bearer not.a.jwt"},
		"invalid-key":   {"X-Api-Key": "not-a-key"},
		"revoked-key":   e.apiKey("revoked"),
		"suspended-key": e.apiKey("suspended"),
		"ingest-key":    e.apiKey("ingest"),
		"query-key":     e.apiKey("query"),
		"no-scope-key":  e.apiKey("none"),
	}
	for _, role := range rbacpolicy.MustLoad().Roles() {
		creds["user-"+role] = e.bearer(t, role)
	}
	n := 0
	for _, op := range builtOperations {
		path := e2eFill.Replace(op.Pattern)
		for name, c := range creds {
			g := e.send(t, e.gw, op.Method, path, c, bodyFor(op.Method))
			s := e.send(t, e.services[op.Service], op.Method, path, e.direct(t, op.Service, c), bodyFor(op.Method))
			if stage(g.status) != stage(s.status) {
				t.Errorf("%s %s as %s: gateway %d, service %d", op.Method, op.Pattern, name, g.status, s.status)
				continue
			}
			if stage(g.status) == "passed" && (!g.upstream || g.status != s.status) {
				t.Errorf("%s %s as %s: passed but not the service's answer (gateway %d upstream=%v, service %d)",
					op.Method, op.Pattern, name, g.status, g.upstream, s.status)
			}
			if stage(g.status) != "passed" && g.upstream {
				t.Errorf("%s %s as %s: refusal %d came from the service, not the gateway", op.Method, op.Pattern, name, g.status)
			}
			n++
		}
	}
	t.Logf("T23 decisions compared: %d (%d operations x %d principals)", n, len(builtOperations), len(creds))
}

// T23: every built operation reaches its own service with real data.
func TestGatewayE2E_RoutesEveryBuiltOperation(t *testing.T) {
	e := setupE2E(t)
	owner := e.bearer(t, "owner")
	real := strings.NewReplacer("{id}", e.model, "{version_id}", e.version, "{baseline_id}", "00000000-0000-4000-8000-000000000000",
		"{rule_id}", "00000000-0000-4000-8000-000000000000", "{feature}", "x", "{job_id}", "00000000-0000-4000-8000-000000000000")
	for _, op := range builtOperations {
		c := owner
		switch op.Service {
		case "ingestion-service":
			c = e.apiKey("ingest")
		case "query-service":
			if op.Accept&acceptAPIKey != 0 { // Task 39C: the export operations take people only
				c = e.apiKey("query")
			}
		}
		path := real.Replace(op.Pattern)
		g := e.send(t, e.gw, op.Method, path, c, bodyFor(op.Method))
		if !g.upstream || g.status == 401 || g.status == 403 {
			t.Errorf("%s %s: status %d, upstream %v", op.Method, path, g.status, g.upstream)
		}
	}
	// a real read with a real answer
	if g := e.send(t, e.gw, "GET", "/v1/models/"+e.model, owner, nil); g.status != 200 || !strings.Contains(g.body, e.model) {
		t.Errorf("GET model through the gateway: %d %q", g.status, g.body)
	}
}

// T23 (G4): unknown paths 404, wrong methods 405, contract-only 501 — only
// after authentication — all answered by the gateway itself (the 501 by
// Envoy's direct response, never by a service).
func TestGatewayE2E_UnbuiltAndUnknownPaths(t *testing.T) {
	e := setupE2E(t)
	viewer := e.bearer(t, "viewer")
	for _, c := range []struct {
		method, path string
		cred         cred
		want         int
	}{
		{"GET", "/v1/invoices", cred{}, 401},
		{"GET", "/v1/usage", viewer, 403},                                    // r61: usage is built now (Task 37); not for viewers
		{"GET", "/v1/invoices", e.apiKey("none"), 501},                       // r58: API keys are built now (Task 35)
		{"GET", "/v1/internal/tenants/" + e.tenant + "/health", viewer, 404}, // Task 40: the operator's commands, not on the web
		{"GET", "/v1/invoices", viewer, 501},                                 // r60: the audit log is built now (Task 36)
		{"GET", "/v1/nope", cred{}, 401},
		{"GET", "/v1/nope", viewer, 404},
		{"PUT", "/v1/models", viewer, 405},
	} {
		g := e.send(t, e.gw, c.method, c.path, c.cred, bodyFor(c.method))
		if g.status != c.want || g.upstream {
			t.Errorf("%s %s: %d upstream=%v, want %d from the gateway", c.method, c.path, g.status, g.upstream, c.want)
		}
		if c.want != 401 && (g.ctype != "application/json" || !strings.Contains(g.body, `"error"`)) {
			t.Errorf("%s %s: body %q (%s)", c.method, c.path, g.body, g.ctype)
		}
	}
}

// T23: path tricks never reach a service by another route; reserved
// headers are refused; oversized bodies are refused.
func TestGatewayE2E_PathAndHeaderSafety(t *testing.T) {
	e := setupE2E(t)
	owner := e.bearer(t, "owner")
	// want: the gateway's own answers allowed for this path (0 = routed
	// normally as GET /v1/models). Envoy normalizes first; the auth service
	// refuses whatever normalization leaves unsafe (400), so either layer
	// may answer, but never a service by another route.
	for _, c := range []struct {
		method, path string
		want         []int
	}{
		{"GET", "/v1/models/a%2Fb", []int{400}},                        // escaped slash: rejected by Envoy
		{"GET", "/v1/models/a%5Cb", []int{400}},                        // escaped backslash
		{"POST", "/v1/models/../invoices", []int{405}},                 // normalized to /v1/invoices (GET only; r61)
		{"GET", "/v1/models/../invoices", []int{501}},                  // normalized, contract-only
		{"POST", "/v1/models/%2e%2e/invoices", []int{405, 400}},        // encoded dots: normalized or refused
		{"GET", "/v1/notification-channels/../models", nil},            // normalized to /v1/models (r20: one level up)
		{"GET", "/v1/notification-channels/../../models", []int{-404}}, // normalized to /models: the dashboard's 404 (Task 24)
		{"GET", "//v1//models", nil},                                   // slashes merged: /v1/models
	} {
		g := e.send(t, e.gw, c.method, c.path, owner, bodyFor(c.method))
		if len(c.want) == 1 && c.want[0] < 0 {
			// Outside /v1 every path is the dashboard's static files (Task
			// 24): the static server's own status, never a service.
			if g.status != -c.want[0] || g.csp == "" {
				t.Errorf("%s %s: %d (dashboard route: %v), want %d from the dashboard", c.method, c.path, g.status, g.csp != "", -c.want[0])
			}
			continue
		}
		if c.want == nil {
			if g.status != 200 || !g.upstream {
				t.Errorf("%s %s: %d upstream=%v, want the normal /v1/models answer", c.method, c.path, g.status, g.upstream)
			}
			continue
		}
		ok := false
		for _, w := range c.want {
			ok = ok || g.status == w
		}
		if !ok || g.upstream {
			t.Errorf("%s %s: %d upstream=%v, want one of %v from the gateway", c.method, c.path, g.status, g.upstream, c.want)
		}
	}
	h := cred{"Authorization": owner["Authorization"], "X-Fddp-Tenant-Id": e.tenant}
	if g := e.send(t, e.gw, "GET", "/v1/models", h, nil); g.status != 400 || g.upstream {
		t.Errorf("reserved header: %d upstream=%v, want 400 from the gateway", g.status, g.upstream)
	}
	// Bodies above 1 MiB: 413 from Envoy's buffer filter, which runs before
	// the auth call (r22), so with or without a credential.
	big := bytes.Repeat([]byte("a"), 1536*1024)
	if g := e.send(t, e.gw, "POST", "/v1/predictions", e.apiKey("ingest"), big); g.status != 413 || g.upstream {
		t.Errorf("1.5 MiB body: %d upstream=%v, want 413 from the gateway", g.status, g.upstream)
	}
	if g := e.send(t, e.gw, "POST", "/v1/predictions", cred{}, big); g.status != 413 || g.upstream {
		t.Errorf("1.5 MiB body without a credential: %d upstream=%v, want 413 from the gateway", g.status, g.upstream)
	}
}

// T23 (G3): the service's own check is still active behind the gateway. The
// query service runs with an OIDC client ID the gateway does not use, so a
// token for the gateway's audience only passes the gateway and is refused
// by the service itself.
func TestGatewayE2E_ServiceStillChecks(t *testing.T) {
	e := setupE2E(t)
	if e.gwAud == "" {
		t.Fatal("GATEWAY_E2E_GATEWAY_AUD not set")
	}
	path := "/v1/models/" + e.model + "/versions/" + e.version + "/drift"
	only := cred{"Authorization": "Bearer " + e.token(t, "viewer", []string{e.gwAud})}
	if g := e.send(t, e.gw, "GET", path, only, nil); g.status != 401 || !g.upstream {
		t.Errorf("gateway-only token: %d upstream=%v, want 401 from the query service", g.status, g.upstream)
	}
	if g := e.send(t, e.gw, "GET", path, e.bearer(t, "viewer"), nil); g.status == 401 || g.status == 403 || !g.upstream {
		t.Errorf("token for both: %d upstream=%v", g.status, g.upstream)
	}
}

// T23 (G2-P2): a key's bucket empties, the gateway answers 429 with
// Retry-After, and the key works again after waiting.
func TestGatewayE2E_RateLimit(t *testing.T) {
	e := setupE2E(t)
	path := "/v1/models/" + e.model + "/versions/" + e.version + "/drift"
	c := e.apiKey("rl")
	allowed, limited := 0, result{}
	for i := 0; i < 200 && limited.status == 0; i++ {
		g := e.send(t, e.gw, "GET", path, c, nil)
		switch g.status {
		case 429:
			limited = g
		default:
			allowed++
		}
	}
	if limited.status != 429 || limited.upstream || limited.retry == "" || !strings.Contains(limited.body, `"error"`) {
		t.Fatalf("no 429 from the gateway after %d requests (last %+v)", allowed, limited)
	}
	wait, err := strconv.Atoi(limited.retry)
	if err != nil || wait < 1 {
		t.Fatalf("Retry-After %q", limited.retry)
	}
	t.Logf("T23 rate limit: %d requests allowed, then 429 with Retry-After %s", allowed, limited.retry)
	time.Sleep(time.Duration(wait)*time.Second + 200*time.Millisecond)
	if g := e.send(t, e.gw, "GET", path, c, nil); g.status == 429 {
		t.Fatalf("still limited after Retry-After")
	}
	// another key of the same tenant is not affected by this key's bucket
	if g := e.send(t, e.gw, "GET", path, e.apiKey("query"), nil); g.status == 429 {
		t.Fatal("another key limited")
	}
}
