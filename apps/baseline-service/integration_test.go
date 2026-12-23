package main

// Integration + end-to-end tests against a REAL PostgreSQL (migrations
// 0001–0015 applied, RLS enabled, connecting as fddp_app via the
// POSTGRES_* variables db.go reads). Like
// apps/model-registry-service/integration_test.go, every test SKIPS if
// no database is reachable, so `go test ./...` still passes without the
// local dev stack.
//
// OIDC is SIMULATED: an in-process issuer (discovery document + JWKS,
// RSA-signed JWTs — the same construction as packages/auth-middleware's
// Task 10 test provider) feeding the REAL authmiddleware.OIDCAuthenticator.
// No real identity provider is involved.

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/feature-drift-platform/packages/audit/audittest"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

func requireTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pool, err := newPool(ctx, dbConfigFromEnv())
	if err != nil {
		t.Skipf("skipping: no PostgreSQL reachable via POSTGRES_* env vars: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func newUUID(t *testing.T) string {
	t.Helper()
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// tenantTx runs fn as fddp_app under SET LOCAL — the same RLS path the
// service uses (test-only read-write helper for seeding and probing).
func tenantTx(t *testing.T, pool *pgxpool.Pool, tenant string, fn func(pgx.Tx) error) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL app.tenant_id = '"+tenant+"'"); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

type seeded struct{ tenant, model, version, version2 string }

// seed creates a tenant with one model and two versions, as fddp_app.
func seed(t *testing.T, pool *pgxpool.Pool) seeded {
	t.Helper()
	s := seeded{tenant: newUUID(t)}
	err := tenantTx(t, pool, s.tenant, func(tx pgx.Tx) error {
		ctx := context.Background()
		if _, err := tx.Exec(ctx, `INSERT INTO tenants (id, name, tier, region) VALUES ($1::uuid, $2, 'standard', 'us-east-1')`, s.tenant, "bs-it-"+s.tenant); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO models (tenant_id, name) VALUES ($1::uuid, 'churn') RETURNING id::text`, s.tenant).Scan(&s.model); err != nil {
			return err
		}
		for i, dst := range []*string{&s.version, &s.version2} {
			if err := tx.QueryRow(ctx,
				`INSERT INTO model_versions (model_id, tenant_id, version_label, feature_schema, status)
				 VALUES ($1::uuid, $2::uuid, $3, '{"age":"number"}'::jsonb, 'active') RETURNING id::text`,
				s.model, s.tenant, fmt.Sprintf("v%d", i+1)).Scan(dst); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	return s
}

// ---- simulated OIDC issuer (Task 10 construction) ----

const (
	itClientID = "baseline-service-test"
	itKID      = "it-key-1"
)

type oidcIssuer struct {
	srv *httptest.Server
	key *rsa.PrivateKey
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func newOIDCIssuer(t *testing.T) *oidcIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	iss := &oidcIssuer{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		u := iss.srv.URL
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"issuer": u, "authorization_endpoint": u + "/auth", "token_endpoint": u + "/token", "jwks_uri": u + "/jwks",
			"response_types_supported": []string{"id_token"}, "subject_types_supported": []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"keys": []map[string]interface{}{{
			"kty": "RSA", "kid": itKID, "use": "sig", "alg": "RS256",
			"n": b64(key.PublicKey.N.Bytes()), "e": b64(big.NewInt(int64(key.PublicKey.E)).Bytes()),
		}}})
	})
	iss.srv = httptest.NewServer(mux)
	t.Cleanup(iss.srv.Close)
	return iss
}

func (i *oidcIssuer) token(t *testing.T, key *rsa.PrivateKey, claims map[string]interface{}) string {
	t.Helper()
	h, _ := json.Marshal(map[string]interface{}{"alg": "RS256", "typ": "JWT", "kid": itKID})
	c, _ := json.Marshal(claims)
	in := b64(h) + "." + b64(c)
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return in + "." + b64(sig)
}

func (i *oidcIssuer) claims(tenant, role string) map[string]interface{} {
	now := time.Now()
	c := map[string]interface{}{"iss": i.srv.URL, "sub": "user-" + role, "aud": itClientID, "exp": now.Add(time.Hour).Unix(), "iat": now.Unix(), "tenant_id": tenant}
	if role != "" {
		c["role"] = role
	}
	return c
}

type e2e struct {
	pool *pgxpool.Pool
	iss  *oidcIssuer
	srv  *httptest.Server
}

// newE2E wires the production stack: real OIDCAuthenticator (against the
// simulated issuer), real embedded RBAC policy, real pgx repository.
func newE2E(t *testing.T) *e2e {
	pool := requireTestPool(t)
	iss := newOIDCIssuer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	auth, err := authmiddleware.NewOIDCAuthenticator(ctx, authmiddleware.OIDCConfig{
		IssuerURL: iss.srv.URL, ClientID: itClientID, TenantClaim: "tenant_id", RoleClaim: "role", ScopeClaim: "scope",
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(newServer(newHandlers(newPgxRepository(servicePool(t)), rbacpolicy.MustLoad()), auth))
	t.Cleanup(srv.Close)
	return &e2e{pool: pool, iss: iss, srv: srv}
}

var itClient = &http.Client{Timeout: 15 * time.Second}

func (e *e2e) call(t *testing.T, method, path, token string, body interface{}, hdr ...string) (int, string) {
	t.Helper()
	var r io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		r = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, r)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := itClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestIntegration_EndToEnd_CreateThenGet(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	e := newE2E(t)
	a := seed(t, e.pool)
	tok := e.iss.token(t, e.iss.key, e.iss.claims(a.tenant, "ml_engineer"))
	other := newUUID(t)

	// POST, with spoofing attempts in header and query (ignored).
	code, body := e.call(t, http.MethodPost, createPath(a.model, a.version)+"?tenant_id="+other, tok, staticBody(pointerA), "X-Tenant-Id", other)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	var created map[string]interface{}
	_ = json.Unmarshal([]byte(body), &created)
	id, _ := created["id"].(string)
	if !isValidUUID(id) || created["model_version_id"] != a.version || created["type"] != "static" || created["reference_pointer"] != pointerA {
		t.Fatalf("create body = %s", body)
	}
	if _, ok := created["computed_stats"]; ok {
		t.Fatalf("computed_stats must be omitted: %s", body)
	}

	// GET returns the same contract-shaped record.
	code, body = e.call(t, http.MethodGet, getPath(a.model, a.version, id), tok, nil)
	var got map[string]interface{}
	_ = json.Unmarshal([]byte(body), &got)
	if code != http.StatusOK || got["id"] != id || got["reference_pointer"] != pointerA || got["type"] != "static" {
		t.Fatalf("get: %d %s", code, body)
	}
	if _, ok := got["computed_stats"]; ok {
		t.Fatalf("computed_stats must be omitted on GET: %s", body)
	}

	// Stored row: tenant_id is the Principal's, computed_stats IS NULL.
	var storedTenant string
	var statsNull bool
	if err := tenantTx(t, e.pool, a.tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT tenant_id::text, computed_stats IS NULL FROM baselines WHERE id = $1::uuid`, id).Scan(&storedTenant, &statsNull)
	}); err != nil {
		t.Fatal(err)
	}
	if storedTenant != a.tenant || !statsNull {
		t.Fatalf("stored tenant=%s computed_stats_null=%v", storedTenant, statsNull)
	}

	if strings.Contains(logs.String(), tok) || strings.Contains(logs.String(), "Bearer") {
		t.Fatal("a token was logged")
	}
}

func TestIntegration_TenantIsolationAndHierarchy(t *testing.T) {
	e := newE2E(t)
	a, b := seed(t, e.pool), seed(t, e.pool)
	tokA := e.iss.token(t, e.iss.key, e.iss.claims(a.tenant, "owner"))
	tokB := e.iss.token(t, e.iss.key, e.iss.claims(b.tenant, "owner"))

	code, body := e.call(t, http.MethodPost, createPath(a.model, a.version), tokA, staticBody(pointerA))
	if code != http.StatusCreated {
		t.Fatalf("seed baseline: %d %s", code, body)
	}
	var created map[string]interface{}
	_ = json.Unmarshal([]byte(body), &created)
	idA := created["id"].(string)

	type probe struct {
		name, method, path, tok string
	}
	createProbes := []probe{
		{"cross-tenant POST", http.MethodPost, createPath(a.model, a.version), tokB},
		{"wrong model POST", http.MethodPost, createPath(b.model, a.version), tokA},
		{"nonexistent version POST", http.MethodPost, createPath(a.model, newUUID(t)), tokA},
	}
	getProbes := []probe{
		{"cross-tenant GET", http.MethodGet, getPath(a.model, a.version, idA), tokB},
		{"wrong model GET", http.MethodGet, getPath(newUUID(t), a.version, idA), tokA},
		{"wrong version GET", http.MethodGet, getPath(a.model, a.version2, idA), tokA},
		{"nonexistent baseline GET", http.MethodGet, getPath(a.model, a.version, newUUID(t)), tokA},
	}
	for _, group := range [][]probe{createProbes, getProbes} {
		var first string
		for _, p := range group {
			var body interface{}
			if p.method == http.MethodPost {
				body = staticBody(pointerA)
			}
			code, resp := e.call(t, p.method, p.path, p.tok, body)
			if code != http.StatusNotFound {
				t.Fatalf("%s: %d %s, want 404", p.name, code, resp)
			}
			if first == "" {
				first = resp
			} else if resp != first {
				t.Fatalf("%s: 404 body %q differs from %q (leaks existence)", p.name, resp, first)
			}
		}
	}

	// Body spoof of tenant_id is rejected outright (never trusted).
	if code, _ := e.call(t, http.MethodPost, createPath(b.model, b.version), tokA, map[string]interface{}{"type": "static", "reference_pointer": pointerA, "tenant_id": b.tenant}); code != http.StatusBadRequest {
		t.Fatalf("body tenant spoof: %d", code)
	}

	// Repository-level RLS: tenant B cannot read tenant A's baseline even
	// with the correct hierarchy.
	if _, err := newPgxRepository(servicePool(t)).GetBaseline(context.Background(), b.tenant, a.model, a.version, idA); err != ErrNotFound {
		t.Fatalf("RLS read under tenant B: err = %v, want ErrNotFound", err)
	}
	// Tenant B saw nothing of tenant A's at the SQL level either.
	var n int
	_ = tenantTx(t, e.pool, b.tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT count(*) FROM baselines WHERE id = $1::uuid`, idA).Scan(&n)
	})
	if n != 0 {
		t.Fatal("RLS leaked tenant A's baseline to tenant B")
	}
}

func TestIntegration_DatabaseLayerGuarantees(t *testing.T) {
	pool := requireTestPool(t)
	a, b := seed(t, pool), seed(t, pool)
	ctx := context.Background()
	repo := newPgxRepository(servicePool(t))
	// Mutations record their audit event (ADR-0006) as the authenticated
	// principal that authmiddleware puts in the request context.
	actx := authmiddleware.WithPrincipal(ctx, &authmiddleware.Principal{TenantID: a.tenant, Subject: "user-it", Role: "owner", AuthMethod: "oidc"})
	created, err := repo.CreateStaticBaseline(actx, a.tenant, a.model, a.version, pointerA)
	if err != nil {
		t.Fatal(err)
	}

	// WITH CHECK: under tenant A's context a row claiming tenant B is refused.
	err = tenantTx(t, pool, a.tenant, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO baselines (model_version_id, tenant_id, type, reference_pointer) VALUES ($1::uuid, $2::uuid, 'static', 's3://abc/k')`, a.version, b.tenant)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "row-level security") {
		t.Fatalf("WITH CHECK did not reject a tenant mismatch: %v", err)
	}

	// No tenant context → fddp_app sees zero baseline rows (fail closed).
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM baselines`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("unscoped fddp_app saw %d rows (err=%v), want 0", n, err)
	}

	// SET LOCAL does not outlive its transaction on a pooled connection.
	cfg := pool.Config().Copy()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	if _, err := newPgxRepository(one).GetBaseline(ctx, a.tenant, a.model, a.version, created.ID); err != nil {
		t.Fatal(err)
	}
	var setting *string
	if err := one.QueryRow(ctx, `SELECT NULLIF(current_setting('app.tenant_id', true), '')`).Scan(&setting); err != nil {
		t.Fatal(err)
	}
	if setting != nil {
		t.Fatalf("app.tenant_id leaked past its transaction: %q", *setting)
	}

	// computed_stats stays NULL and is omitted in the API shape.
	got, err := repo.GetBaseline(ctx, a.tenant, a.model, a.version, created.ID)
	if err != nil || got.ComputedStats != nil || got.Type != "static" || *got.ReferencePointer != pointerA {
		t.Fatalf("got = %+v, err = %v", got, err)
	}
}

func TestIntegration_SecurityRejections(t *testing.T) {
	e := newE2E(t)
	a := seed(t, e.pool)
	path := createPath(a.model, a.version)
	wrongKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	expired := e.iss.claims(a.tenant, "owner")
	expired["exp"] = time.Now().Add(-time.Hour).Unix()
	expired["iat"] = time.Now().Add(-2 * time.Hour).Unix()

	cases := []struct {
		name   string
		method string
		path   string
		token  string
		body   interface{}
		hdr    []string
		want   int
	}{
		{"missing JWT", http.MethodPost, path, "", staticBody(pointerA), nil, 401},
		{"garbage JWT", http.MethodPost, path, "not.a.jwt", staticBody(pointerA), nil, 401},
		{"wrong signing key", http.MethodPost, path, e.iss.token(t, wrongKey, e.iss.claims(a.tenant, "owner")), staticBody(pointerA), nil, 401},
		{"expired JWT", http.MethodPost, path, e.iss.token(t, e.iss.key, expired), staticBody(pointerA), nil, 401},
		{"API key instead of JWT", http.MethodPost, path, "", staticBody(pointerA), []string{"X-Api-Key", "fddp_some_api_key"}, 401},
		// Task 10 design: a JWT whose role claim is missing or not one of
		// the 5 EDD §23 roles fails AUTHENTICATION (401), fail-closed. A
		// Principal with an empty Role (the API-key shape) is a 403 at
		// RBAC instead — see TestRBAC_Matrix / TestRBAC_APIKeyPrincipalDenied.
		{"missing role claim", http.MethodPost, path, e.iss.token(t, e.iss.key, e.iss.claims(a.tenant, "")), staticBody(pointerA), nil, 401},
		{"unrecognized role claim", http.MethodPost, path, e.iss.token(t, e.iss.key, e.iss.claims(a.tenant, "superuser")), staticBody(pointerA), nil, 401},
		{"viewer create", http.MethodPost, path, e.iss.token(t, e.iss.key, e.iss.claims(a.tenant, "viewer")), staticBody(pointerA), nil, 403},
		{"billing_admin create", http.MethodPost, path, e.iss.token(t, e.iss.key, e.iss.claims(a.tenant, "billing_admin")), staticBody(pointerA), nil, 403},
		{"billing_admin read", http.MethodGet, getPath(a.model, a.version, newUUID(t)), e.iss.token(t, e.iss.key, e.iss.claims(a.tenant, "billing_admin")), nil, nil, 403},
		{"viewer read (allowed, absent)", http.MethodGet, getPath(a.model, a.version, newUUID(t)), e.iss.token(t, e.iss.key, e.iss.claims(a.tenant, "viewer")), nil, nil, 404},
		{"malformed UUID", http.MethodPost, createPath("1 OR 1=1", a.version), e.iss.token(t, e.iss.key, e.iss.claims(a.tenant, "owner")), staticBody(pointerA), nil, 400},
		{"traversal pointer", http.MethodPost, path, e.iss.token(t, e.iss.key, e.iss.claims(a.tenant, "owner")), staticBody("s3://tenant-a-datasets/../../etc/passwd"), nil, 400},
		{"credentials pointer", http.MethodPost, path, e.iss.token(t, e.iss.key, e.iss.claims(a.tenant, "owner")), staticBody("s3://AKIAEXAMPLE:secret@bucket-x/k"), nil, 400},
		{"malicious pointer", http.MethodPost, path, e.iss.token(t, e.iss.key, e.iss.claims(a.tenant, "owner")), staticBody("s3://bucket-x/k?x-amz-security-token=abc"), nil, 400},
		{"rolling without a window", http.MethodPost, path, e.iss.token(t, e.iss.key, e.iss.claims(a.tenant, "owner")), map[string]interface{}{"type": "rolling"}, nil, 400},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, body := e.call(t, c.method, c.path, c.token, c.body, c.hdr...)
			if code != c.want {
				t.Fatalf("status = %d %s, want %d", code, body, c.want)
			}
		})
	}
	// Nothing was stored by any rejected request.
	var n int
	_ = tenantTx(t, e.pool, a.tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT count(*) FROM baselines`).Scan(&n)
	})
	if n != 0 {
		t.Fatalf("%d baselines stored by rejected requests", n)
	}
}

// ---- Audit (ADR-0006; AUD-25 / AUD-26) ----

// ownerPool connects as the table owner, which (unlike fddp_app) may read
// audit_outbox.
func ownerPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	cfg := dbConfig{
		Host:     getEnvDefault("POSTGRES_HOST", "localhost"),
		Port:     getEnvDefault("POSTGRES_PORT", "5432"),
		User:     getEnvDefault("POSTGRES_ADMIN_USER", "fddp_dev"),
		Password: getEnvDefault("POSTGRES_ADMIN_PASSWORD", "fddp_dev_local_only"),
		DBName:   getEnvDefault("POSTGRES_DB", "fddp"),
	}
	p, err := pgxpool.New(context.Background(), cfg.dsn())
	if err != nil {
		t.Fatalf("connect as owner: %v", err)
	}
	t.Cleanup(p.Close)
	return p
}

func countOutbox(t *testing.T, owner *pgxpool.Pool, tenant string) int {
	t.Helper()
	n, err := audittest.CountOutboxForTenant(context.Background(), owner, tenant)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// Through the production stack (real OIDCAuthenticator against the
// simulated issuer): a successful create writes exactly one
// baseline.created outbox row carrying the response body; every rejected
// request writes none.
func TestIntegration_Audit_BaselineCreated(t *testing.T) {
	e := newE2E(t)
	owner := ownerPool(t)
	a, b := seed(t, e.pool), seed(t, e.pool)
	tok := e.iss.token(t, e.iss.key, e.iss.claims(a.tenant, "ml_engineer"))
	viewer := e.iss.token(t, e.iss.key, e.iss.claims(a.tenant, "viewer"))

	code, body := e.call(t, http.MethodPost, createPath(a.model, a.version), tok, staticBody(pointerA))
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	for _, r := range []struct {
		path, tok string
		body      interface{}
		want      int
	}{
		{createPath(a.model, a.version), "", staticBody(pointerA), http.StatusUnauthorized},
		{createPath(a.model, a.version), viewer, staticBody(pointerA), http.StatusForbidden},
		{createPath(a.model, a.version), tok, map[string]interface{}{"type": "rolling"}, http.StatusBadRequest},
		{createPath(a.model, a.version), tok, "not-an-object", http.StatusBadRequest},
		{createPath(b.model, b.version), tok, staticBody(pointerA), http.StatusNotFound},
	} {
		if c, bd := e.call(t, http.MethodPost, r.path, r.tok, r.body); c != r.want {
			t.Fatalf("POST %s: %d %s, want %d", r.path, c, bd, r.want)
		}
	}
	var created Baseline
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatal(err)
	}
	rows, err := audittest.OutboxForResource(context.Background(), owner, a.tenant, "baseline", created.ID)
	if err != nil || len(rows) != 1 || countOutbox(t, owner, a.tenant) != 1 || countOutbox(t, owner, b.tenant) != 0 {
		t.Fatalf("outbox rows = %d (tenant total %d, other tenant %d), err = %v", len(rows), countOutbox(t, owner, a.tenant), countOutbox(t, owner, b.tenant), err)
	}
	o := rows[0]
	var gotAfter, wantAfter interface{}
	var payload struct {
		After json.RawMessage `json:"after"`
	}
	_ = json.Unmarshal(o.Payload, &payload)
	_ = json.Unmarshal(payload.After, &gotAfter)
	_ = json.Unmarshal([]byte(body), &wantAfter)
	// r8: the statistics lifecycle (stats_status, stats_error, stats_skipped)
	// is in the API response but deliberately not in the audit DTO: it is set
	// later by the stats worker, not by this create (repository_pgx.go).
	if m, ok := wantAfter.(map[string]interface{}); ok {
		if m["stats_status"] != "pending" {
			t.Fatalf("create response stats_status = %v, want pending", m["stats_status"])
		}
		delete(m, "stats_status")
		delete(m, "stats_error")
		delete(m, "stats_skipped")
	}
	gb, _ := json.Marshal(gotAfter)
	wb, _ := json.Marshal(wantAfter)
	if o.Action != "baseline.created" || o.ActorSubject != "user-ml_engineer" || o.ActorType != "oidc" ||
		o.Summary != "Static baseline created" || string(gb) != string(wb) || strings.Contains(string(o.Payload), `"before"`) {
		t.Fatalf("outbox row: %+v payload=%s", o, o.Payload)
	}
}

// A failed audit write fails the create with 500 and rolls it back.
func TestIntegration_Audit_FailureRollsBackCreate(t *testing.T) {
	e := newE2E(t)
	owner := ownerPool(t)
	a := seed(t, e.pool)
	repo := newPgxRepository(servicePool(t))
	repo.audit = &audittest.FakeRecorder{Err: errors.New("simulated audit outage")}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	auth, err := authmiddleware.NewOIDCAuthenticator(ctx, authmiddleware.OIDCConfig{
		IssuerURL: e.iss.srv.URL, ClientID: itClientID, TenantClaim: "tenant_id", RoleClaim: "role", ScopeClaim: "scope",
	})
	if err != nil {
		t.Fatal(err)
	}
	broken := httptest.NewServer(newServer(newHandlers(repo, rbacpolicy.MustLoad()), auth))
	t.Cleanup(broken.Close)
	e.srv = broken

	code, body := e.call(t, http.MethodPost, createPath(a.model, a.version), e.iss.token(t, e.iss.key, e.iss.claims(a.tenant, "owner")), staticBody(pointerA))
	if code != http.StatusInternalServerError || !strings.Contains(body, "internal error") {
		t.Fatalf("create with failing audit: %d %s", code, body)
	}
	var n int
	if err := owner.QueryRow(context.Background(), `SELECT count(*) FROM baselines WHERE tenant_id = $1::uuid`, a.tenant).Scan(&n); err != nil || n != 0 {
		t.Fatalf("baselines after failed audit = %d (%v)", n, err)
	}
	if c := countOutbox(t, owner, a.tenant); c != 0 {
		t.Fatalf("outbox rows = %d", c)
	}
}

// AUD-02: the baseline audit payload is the allowlisted DTO — never
// computed_stats or any field outside packages/audit's baseline allowlist.
func TestIntegration_Audit_BaselinePayloadIsAllowlistedDTO(t *testing.T) {
	e := newE2E(t)
	owner := ownerPool(t)
	a := seed(t, e.pool)
	code, body := e.call(t, http.MethodPost, createPath(a.model, a.version), e.iss.token(t, e.iss.key, e.iss.claims(a.tenant, "owner")), staticBody(pointerA))
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	var created Baseline
	_ = json.Unmarshal([]byte(body), &created)
	rows, err := audittest.OutboxForResource(context.Background(), owner, a.tenant, "baseline", created.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}
	var p struct {
		After map[string]json.RawMessage `json:"after"`
	}
	if err := json.Unmarshal(rows[0].Payload, &p); err != nil {
		t.Fatal(err)
	}
	for k := range p.After {
		switch k {
		case "id", "model_version_id", "type", "reference_pointer":
		default:
			t.Fatalf("payload carries non-allowlisted field %q", k)
		}
	}
	if len(p.After) != 4 {
		t.Fatalf("payload fields = %d, want 4: %s", len(p.After), rows[0].Payload)
	}
}
