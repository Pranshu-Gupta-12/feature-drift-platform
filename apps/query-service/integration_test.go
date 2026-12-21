package main

// Integration and end-to-end tests against REAL PostgreSQL (and real
// TimescaleDB when TIMESCALE_* points at a database with the extension and
// migrations 0001–0003), real Redis for the API-key cache, the REAL frozen
// authenticators (APIKeyAuthenticator and OIDCAuthenticator, the latter
// against an in-process simulated OIDC issuer — no real IdP), the real
// RBAC policy and the real pgx repositories. Every test SKIPS with a
// reason when its dependency is not reachable.
//
// Environment:
//
//	POSTGRES_*                         OLTP database as fddp_app (migrations 0001–0015)
//	TIMESCALE_*                        metrics database as fddp_metrics_reader (0001 + 0003)
//	QUERY_TEST_METRICS_WRITER_USER/_PASSWORD  seeding role (default fddp_metrics_app)
//	TEST_REDIS_ADDR, REDIS_PASSWORD    Redis for the API-key cache
//	QUERY_TEST_TSDB_OWNER_USER/_PASSWORD      owner role for the migration tests

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

// ---------- connections ----------

func connect(t *testing.T, c dbConfig, probe string) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool, err := newPool(ctx, c)
	if err != nil {
		t.Skipf("skipping: database not reachable (%s): %v", c.describe(), err)
	}
	if probe != "" {
		if _, err := pool.Exec(ctx, probe); err != nil {
			pool.Close()
			t.Skipf("skipping: %s not migrated for this test: %v", c.describe(), err)
		}
	}
	t.Cleanup(pool.Close)
	return pool
}

func oltpPool(t *testing.T) *pgxpool.Pool {
	return connect(t, oltpConfigFromEnv(), "SELECT 1 FROM model_versions LIMIT 0")
}

func readerPool(t *testing.T) *pgxpool.Pool {
	c := tsdbConfigFromEnv()
	if c.User != "fddp_metrics_reader" {
		t.Skipf("skipping: TIMESCALE_USER must be fddp_metrics_reader (got %s)", c.User)
	}
	// Task 25 (timeseries/0005): the reader reads only through the view.
	return connect(t, c, "SELECT 1 FROM drift_metrics_reader_v LIMIT 0")
}

// writerPool seeds drift_metrics fixtures. Since Task 22 (timeseries 0004)
// fddp_metrics_app has no table privilege (it writes only through the
// stream functions), so fixtures are written as the TSDB owner.
func writerPool(t *testing.T) *pgxpool.Pool {
	return connect(t, ownerConfig(t, tsdbConfigFromEnv().DBName), "SELECT 1 FROM drift_metrics LIMIT 0")
}

func ownerConfig(t *testing.T, db string) dbConfig {
	t.Helper()
	u := os.Getenv("QUERY_TEST_TSDB_OWNER_USER")
	if u == "" {
		t.Skip("skipping: QUERY_TEST_TSDB_OWNER_USER not set (migration tests need the TSDB owner role)")
	}
	c := tsdbConfigFromEnv()
	c.User, c.Password, c.DBName = u, os.Getenv("QUERY_TEST_TSDB_OWNER_PASSWORD"), db
	return c
}

func redisClient(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("skipping: TEST_REDIS_ADDR not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("REDIS_PASSWORD")})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Skipf("skipping: Redis not reachable at %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

func newUUID(t testing.TB) string {
	t.Helper()
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func tenantExec(t *testing.T, pool *pgxpool.Pool, tenant string, fn func(context.Context, pgx.Tx) error) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL app.tenant_id = '"+tenant+"'"); err != nil {
		return err
	}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---------- fixtures ----------

type tenantFixture struct {
	tenant, model, model2, v1, v2, v3 string
}

// seedTenant creates a tenant with M1 {V1, V2 (deprecated)} and M2 {V3}.
func seedTenant(t *testing.T, oltp *pgxpool.Pool) tenantFixture {
	t.Helper()
	f := tenantFixture{tenant: newUUID(t)}
	err := tenantExec(t, oltp, f.tenant, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO tenants (id, name, tier, region) VALUES ($1::uuid, $2, 'standard', 'us-east-1')`, f.tenant, "qs-it-"+f.tenant); err != nil {
			return err
		}
		for _, dst := range []*string{&f.model, &f.model2} {
			if err := tx.QueryRow(ctx, `INSERT INTO models (tenant_id, name) VALUES ($1::uuid, $2) RETURNING id::text`, f.tenant, "m-"+newUUID(t)).Scan(dst); err != nil {
				return err
			}
		}
		for _, v := range []struct {
			dst          *string
			model, label string
			status       string
		}{{&f.v1, f.model, "v1", "active"}, {&f.v2, f.model, "v2", "deprecated"}, {&f.v3, f.model2, "v1", "active"}} {
			if err := tx.QueryRow(ctx, `INSERT INTO model_versions (model_id, tenant_id, version_label, feature_schema, status)
				VALUES ($1::uuid, $2::uuid, $3, '{"age":"number"}'::jsonb, $4) RETURNING id::text`, v.model, f.tenant, v.label, v.status).Scan(v.dst); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	return f
}

type mrow struct {
	tenant, version, feature, metric, by string
	start                                time.Time
	value                                float64
	n                                    int64
}

func insertMetrics(t *testing.T, w *pgxpool.Pool, rows ...mrow) {
	t.Helper()
	byTenant := map[string][]mrow{}
	for _, r := range rows {
		byTenant[r.tenant] = append(byTenant[r.tenant], r)
	}
	for tenant, rs := range byTenant {
		err := tenantExec(t, w, tenant, func(ctx context.Context, tx pgx.Tx) error {
			b := &pgx.Batch{}
			for _, r := range rs {
				b.Queue(`INSERT INTO drift_metrics VALUES ($1::uuid,$2::uuid,$3,$4,$5,$6,$7,$8,$9)`,
					r.tenant, r.version, r.feature, r.metric, r.start, r.start.Add(5*time.Minute), r.value, r.n, r.by)
			}
			return tx.SendBatch(ctx, b).Close()
		})
		if err != nil {
			t.Fatalf("insert metrics: %v", err)
		}
	}
}

// insertSeries inserts n consecutive 5-minute stream rows server-side.
func insertSeries(t *testing.T, w *pgxpool.Pool, tenant, version, feature string, start time.Time, n int) {
	t.Helper()
	err := tenantExec(t, w, tenant, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO drift_metrics
			SELECT $1::uuid, $2::uuid, $3, 'psi', $4::timestamptz + g * interval '5 minutes',
			       $4::timestamptz + (g + 1) * interval '5 minutes', 0.25, 10, 'stream'
			  FROM generate_series(0, $5 - 1) AS g`, tenant, version, feature, start, n)
		return err
	})
	if err != nil {
		t.Fatalf("insert series: %v", err)
	}
}

// insertBulk inserts n stream psi rows over features prefix_0, prefix_1, …
// (2,016 consecutive 5-minute windows each, starting at start).
func insertBulk(t *testing.T, w *pgxpool.Pool, tenant, version, prefix string, start time.Time, n int) {
	t.Helper()
	err := tenantExec(t, w, tenant, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO drift_metrics
			SELECT $1::uuid, $2::uuid, $3 || '_' || (g / 2016), 'psi',
			       $4::timestamptz + (g % 2016) * interval '5 minutes',
			       $4::timestamptz + (g % 2016 + 1) * interval '5 minutes', 0.25, 10, 'stream'
			  FROM generate_series(0, $5 - 1) AS g`, tenant, version, prefix, start, n)
		return err
	})
	if err != nil {
		t.Fatalf("insert bulk: %v", err)
	}
}

// ---------- simulated OIDC issuer (baseline-service test construction) ----------

const (
	itClientID = "query-service-test"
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
	c := map[string]interface{}{"iss": i.srv.URL, "sub": "user-" + role, "aud": itClientID,
		"exp": now.Add(time.Hour).Unix(), "iat": now.Unix(), "tenant_id": tenant}
	if role != "" {
		c["role"] = role
	}
	return c
}

// ---------- full stack ----------

type stack struct {
	oltp, reader, writer *pgxpool.Pool
	rdb                  *redis.Client
	iss                  *oidcIssuer
	h                    *handlers
	srv                  *httptest.Server
}

// newStack wires the production components; the clock is injectable.
func newStack(t *testing.T, needRedis bool) *stack {
	t.Helper()
	s := &stack{oltp: oltpPool(t), reader: readerPool(t), writer: writerPool(t)}
	var rdb *redis.Client
	if needRedis {
		rdb = redisClient(t)
	} else {
		// The frozen API-key authenticator dereferences its Redis client;
		// an unreachable address makes it fall back to PostgreSQL.
		rdb = redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 50 * time.Millisecond})
		t.Cleanup(func() { _ = rdb.Close() })
	}
	s.rdb = rdb
	s.iss = newOIDCIssuer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	oidc, err := authmiddleware.NewOIDCAuthenticator(ctx, authmiddleware.OIDCConfig{
		IssuerURL: s.iss.srv.URL, ClientID: itClientID, TenantClaim: "tenant_id", RoleClaim: "role", ScopeClaim: "scope",
	})
	if err != nil {
		t.Fatal(err)
	}
	auth := &compositeAuthenticator{apiKey: authmiddleware.NewAPIKeyAuthenticator(servicePool(t), rdb, time.Minute), oidc: oidc}
	s.h = newHandlers(&pgxVersionRepository{pool: servicePool(t)}, &pgxMetricsRepository{pool: s.reader}, rbacpolicy.MustLoad())
	s.srv = httptest.NewServer(newServer(s.h, auth))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *stack) bearer(t *testing.T, tenant, role string) http.Header {
	return http.Header{"Authorization": {"Bearer " + s.iss.token(t, s.iss.key, s.iss.claims(tenant, role))}}
}

// apiKey inserts an api_keys row and returns the raw key.
func (s *stack) apiKey(t *testing.T, tenant string, revoked bool, scopes ...string) string {
	t.Helper()
	raw, err := authmiddleware.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	if scopes == nil {
		scopes = []string{}
	}
	err = tenantExec(t, s.oltp, tenant, func(ctx context.Context, tx pgx.Tx) error {
		var rev *time.Time
		if revoked {
			now := time.Now()
			rev = &now
		}
		_, err := tx.Exec(ctx, `INSERT INTO api_keys (tenant_id, hashed_key, scopes, revoked_at) VALUES ($1::uuid, $2, $3, $4)`,
			tenant, authmiddleware.HashKey(raw), scopes, rev)
		return err
	})
	if err != nil {
		t.Fatalf("insert api key: %v", err)
	}
	return raw
}

func keyHeader(k string) http.Header { return http.Header{"X-Api-Key": {k}} }

func (s *stack) get(t *testing.T, path string, hdr http.Header) (int, string) {
	t.Helper()
	code, _, body := do(t, s.srv.URL, http.MethodGet, path, hdr)
	return code, body
}

// ---------- authentication, authorization (A-*, R-*, H-1) ----------

func TestIntegration_OIDCAuthentication(t *testing.T) {
	s := newStack(t, false)
	a := seedTenant(t, s.oltp)
	path := driftPath(a.model, a.v1)
	for _, role := range []string{"owner", "admin", "ml_engineer", "viewer"} {
		if code, body := s.get(t, path, s.bearer(t, a.tenant, role)); code != 200 || body != "[]\n" {
			t.Fatalf("A-1 %s: %d %s", role, code, body)
		}
	}
	if code, _ := s.get(t, path, s.bearer(t, a.tenant, "billing_admin")); code != 403 {
		t.Fatalf("billing_admin: %d", code)
	}
	expired := s.iss.claims(a.tenant, "viewer")
	expired["exp"] = time.Now().Add(-time.Hour).Unix()
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	wrongAud := s.iss.claims(a.tenant, "viewer")
	wrongAud["aud"] = "someone-else"
	noTenant := s.iss.claims(a.tenant, "viewer")
	delete(noTenant, "tenant_id")
	for name, tok := range map[string]string{
		"A-2 expired":        s.iss.token(t, s.iss.key, expired),
		"A-3 bad signature":  s.iss.token(t, other, s.iss.claims(a.tenant, "viewer")),
		"A-4 wrong audience": s.iss.token(t, s.iss.key, wrongAud),
		"A-5 unknown role":   s.iss.token(t, s.iss.key, s.iss.claims(a.tenant, "superuser")),
		"A-5 empty role":     s.iss.token(t, s.iss.key, s.iss.claims(a.tenant, "")),
		"missing tenant":     s.iss.token(t, s.iss.key, noTenant),
	} {
		code, body := s.get(t, path, http.Header{"Authorization": {"Bearer " + tok}})
		if code != 401 || body != "unauthorized\n" {
			t.Fatalf("%s: %d %q (inherited Task 10 behavior is 401)", name, code, body)
		}
	}
	if code, _ := s.get(t, path, nil); code != 401 {
		t.Fatalf("no credentials: %d", code)
	}
	// A-12 through the real OIDC authenticator: a non-UUID tenant claim
	// authenticates (Task 10 checks only non-empty) and is a 500 here.
	if code, body := s.get(t, path, s.bearer(t, "not-a-uuid", "viewer")); code != 500 || body != `{"error":"internal error"}`+"\n" {
		t.Fatalf("malformed tenant claim: %d %q", code, body)
	}
}

func TestIntegration_APIKeyScopes(t *testing.T) {
	s := newStack(t, true)
	a, b := seedTenant(t, s.oltp), seedTenant(t, s.oltp)
	path := driftPath(a.model, a.v1)
	cases := []struct {
		name   string
		key    string
		status int
	}{
		{"A-6 query:read", s.apiKey(t, a.tenant, false, queryReadScope), 200},
		{"A-7 empty scopes", s.apiKey(t, a.tenant, false), 403},
		{"A-8 ingest-only", s.apiKey(t, a.tenant, false, "ingest:write"), 403},
		{"A-9 ingest + query:read", s.apiKey(t, a.tenant, false, "ingest:write", queryReadScope), 200},
		{"A-10 revoked (never cached)", s.apiKey(t, a.tenant, true, queryReadScope), 401},
		{"A-10 unknown", "definitely-not-a-key", 401},
	}
	for _, tc := range cases {
		if code, body := s.get(t, path, keyHeader(tc.key)); code != tc.status {
			t.Fatalf("%s: %d %s, want %d", tc.name, code, body, tc.status)
		}
	}
	// T-8: a tenant-B key reading tenant A's version → identical 404.
	keyB := s.apiKey(t, b.tenant, false, queryReadScope)
	code, body := s.get(t, path, keyHeader(keyB))
	if code != 404 || body != `{"error":"model version not found"}`+"\n" {
		t.Fatalf("T-8: %d %q", code, body)
	}
	// H-1 with real credentials: both headers → 401.
	hdr := keyHeader(cases[0].key)
	hdr["Authorization"] = s.bearer(t, a.tenant, "viewer")["Authorization"]
	if code, _ := s.get(t, path, hdr); code != 401 {
		t.Fatalf("H-1: %d", code)
	}
	// Distribution through the real stack.
	if code, _ := s.get(t, distPath(a.model, a.v1, "age"), keyHeader(cases[0].key)); code != 501 {
		t.Fatalf("distribution with query:read: %d", code)
	}
	if code, _ := s.get(t, distPath(a.model, a.v1, "age"), keyHeader(cases[1].key)); code != 403 {
		t.Fatalf("distribution without query:read: %d", code)
	}
}

// A-14 / A-15 (X10): the frozen authenticator caches results for its TTL,
// so revocation or scope removal takes effect when the cache entry
// expires (inherited Task 9 behavior, documented).
func TestIntegration_APIKeyCacheStaleness(t *testing.T) {
	s := newStack(t, true)
	a := seedTenant(t, s.oltp)
	path := driftPath(a.model, a.v1)
	key := s.apiKey(t, a.tenant, false, queryReadScope)
	if code, _ := s.get(t, path, keyHeader(key)); code != 200 {
		t.Fatalf("first use: %d", code)
	}
	if err := tenantExec(t, s.oltp, a.tenant, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE api_keys SET revoked_at = now() WHERE hashed_key = $1`, authmiddleware.HashKey(key))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if code, _ := s.get(t, path, keyHeader(key)); code != 200 {
		t.Fatalf("A-14 within cache TTL: %d (inherited staleness expected)", code)
	}
	if err := s.rdb.Del(context.Background(), "apikey:"+authmiddleware.HashKey(key)).Err(); err != nil {
		t.Fatal(err)
	}
	if code, _ := s.get(t, path, keyHeader(key)); code != 401 {
		t.Fatalf("A-14 after cache expiry: %d", code)
	}

	key2 := s.apiKey(t, a.tenant, false, queryReadScope, "ingest:write")
	if code, _ := s.get(t, path, keyHeader(key2)); code != 200 {
		t.Fatal("first use")
	}
	_ = tenantExec(t, s.oltp, a.tenant, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE api_keys SET scopes = '{ingest:write}' WHERE hashed_key = $1`, authmiddleware.HashKey(key2))
		return err
	})
	if code, _ := s.get(t, path, keyHeader(key2)); code != 200 {
		t.Fatalf("A-15 within cache TTL: %d", code)
	}
	_ = s.rdb.Del(context.Background(), "apikey:"+authmiddleware.HashKey(key2)).Err()
	if code, _ := s.get(t, path, keyHeader(key2)); code != 403 {
		t.Fatalf("A-15 after cache expiry: %d", code)
	}
}

// ---------- tenant isolation (T-*) ----------

func TestIntegration_TenantIsolation(t *testing.T) {
	s := newStack(t, false)
	a, b := seedTenant(t, s.oltp), seedTenant(t, s.oltp)
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	s.h.now = func() time.Time { return now }
	w := now.Add(-time.Hour)
	insertMetrics(t, s.writer,
		mrow{a.tenant, a.v1, "age", "psi", "stream", w, 0.11, 5},
		mrow{a.tenant, a.v2, "age", "psi", "stream", w, 0.99, 5},
		mrow{b.tenant, b.v1, "age", "psi", "stream", w, 0.55, 5},
		// Forged rows: tenant B under tenant A's version UUID (TSDB has no FK).
		mrow{b.tenant, a.v1, "age", "psi", "stream", w, 0.77, 5},
		mrow{b.tenant, a.v1, "secret_b", "psi", "stream", w, 0.88, 5},
	)
	hA := s.bearer(t, a.tenant, "viewer")
	code, body := s.get(t, driftPath(a.model, a.v1), hA)
	if code != 200 || strings.Contains(body, "0.77") || strings.Contains(body, "secret_b") || strings.Contains(body, "0.99") || !strings.Contains(body, "0.11") {
		t.Fatalf("T-1/T-5/T-7: %d %s", code, body)
	}
	notFound := `{"error":"model version not found"}` + "\n"
	probes := map[string]struct {
		path string
		hdr  http.Header
	}{
		"T-2 A → B model + B version":     {driftPath(b.model, b.v1), hA},
		"T-3 A model + B version":         {driftPath(a.model, b.v1), hA},
		"T-3 B model + A version":         {driftPath(b.model, a.v1), hA},
		"T-4 M1 + V3 (belongs to M2)":     {driftPath(a.model, a.v3), hA},
		"T-6 B reads A's (reused) V1":     {driftPath(a.model, a.v1), s.bearer(t, b.tenant, "owner")},
		"T-11 nil UUID":                   {driftPath("00000000-0000-0000-0000-000000000000", "00000000-0000-0000-0000-000000000000"), hA},
		"nonexistent version":             {driftPath(a.model, newUUID(t)), hA},
		"cross-tenant, malicious filters": {driftPath(b.model, b.v1) + "?feature_name=age&window=7d", hA},
	}
	for name, p := range probes {
		if code, body := s.get(t, p.path, p.hdr); code != 404 || body != notFound {
			t.Fatalf("%s: %d %q (must be byte-identical 404)", name, code, body)
		}
	}
	// B sees only its own rows under its own version.
	code, body = s.get(t, driftPath(b.model, b.v1), s.bearer(t, b.tenant, "viewer"))
	if code != 200 || !strings.Contains(body, "0.55") || strings.Contains(body, "0.11") {
		t.Fatalf("B own data: %d %s", code, body)
	}
}

// ---------- query correctness (Q-*) ----------

func TestIntegration_QueryCorrectness(t *testing.T) {
	s := newStack(t, false)
	a := seedTenant(t, s.oltp)
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	s.h.now = func() time.Time { return now }
	hA := s.bearer(t, a.tenant, "viewer")
	from := now.Add(-24 * time.Hour)

	// Q-1 boundaries: [from, to).
	insertMetrics(t, s.writer,
		mrow{a.tenant, a.v1, "b", "psi", "stream", from.Add(-5 * time.Minute), 1, 1},
		mrow{a.tenant, a.v1, "b", "psi", "stream", from, 2, 1},
		mrow{a.tenant, a.v1, "b", "psi", "stream", from.Add(5 * time.Minute), 3, 1},
		mrow{a.tenant, a.v1, "b", "psi", "stream", now.Add(-5 * time.Minute), 4, 1},
		mrow{a.tenant, a.v1, "b", "psi", "stream", now, 5, 1},
	)
	code, body := s.get(t, driftPath(a.model, a.v1), hA)
	series := decodeSeries(t, body)
	var vals []float64
	for _, p := range series[0]["points"].([]any) {
		vals = append(vals, p.(map[string]any)["value"].(float64))
	}
	if code != 200 || fmt.Sprint(vals) != "[2 3 4]" {
		t.Fatalf("Q-1: %d values=%v", code, vals)
	}

	// Q-2: rows written with a +05:30 offset come back in UTC "Z".
	ist := time.FixedZone("IST", 5*3600+1800)
	insertMetrics(t, s.writer, mrow{a.tenant, a.v1, "tz", "ks", "stream", now.Add(-time.Hour).In(ist), 0.5, 1})
	_, body = s.get(t, driftPath(a.model, a.v1)+"?feature_name=tz", hA)
	if !strings.Contains(body, `"window_start":"2026-10-07T11:00:00Z","window_end":"2026-10-07T11:05:00Z"`) {
		t.Fatalf("Q-2: %s", body)
	}

	// Q-3/Q-4: overlapping stream + batch → two series; stream-only and
	// batch-only → one series each.
	w := now.Add(-2 * time.Hour)
	insertMetrics(t, s.writer,
		mrow{a.tenant, a.v1, "ov", "psi", "stream", w, 0.21, 10},
		mrow{a.tenant, a.v1, "ov", "psi", "batch", w, 0.17, 10},
		mrow{a.tenant, a.v1, "bo", "psi", "batch", w, 0.3, 10},
	)
	_, body = s.get(t, driftPath(a.model, a.v1)+"?feature_name=ov&feature_name=bo", hA)
	ser := decodeSeries(t, body)
	got := []string{}
	for _, x := range ser {
		got = append(got, fmt.Sprintf("%s/%s/%d", x["feature_name"], x["computed_by"], len(x["points"].([]any))))
	}
	if fmt.Sprint(got) != "[bo/batch/1 ov/batch/1 ov/stream/1]" {
		t.Fatalf("Q-3/Q-4: %v", got)
	}
	if strings.Contains(body, `"points":[{"window_start":"2026-10-07T10:00:00Z","window_end":"2026-10-07T10:05:00Z","value":0.17,"sample_count":10,"computed_by"`) {
		t.Fatal("point-level computed_by")
	}

	// Q-10 filters (and Q-16 upper-case path UUIDs → lower-case ids).
	code, body = s.get(t, driftPath(strings.ToUpper(a.model), strings.ToUpper(a.v1))+"?feature_name=b&metric_type=psi&metric_type=ks", hA)
	ser = decodeSeries(t, body)
	if code != 200 || len(ser) != 1 || ser[0]["feature_name"] != "b" || ser[0]["model_version_id"] != a.v1 {
		t.Fatalf("Q-10/Q-16: %d %s", code, body)
	}
	if code, body := s.get(t, driftPath(a.model, a.v1)+"?metric_type=chi_squared", hA); code != 200 || body != "[]\n" {
		t.Fatalf("Q-12 no match: %d %s", code, body)
	}
	if code, body := s.get(t, driftPath(a.model, a.v1)+"?feature_name=unknown_feature", hA); code != 200 || body != "[]\n" {
		t.Fatalf("Q-12 unknown feature: %d %s", code, body)
	}
	// Q-11 deprecated version stays readable; M1/V2 has no rows → [].
	if code, body := s.get(t, driftPath(a.model, a.v2), hA); code != 200 || body != "[]\n" {
		t.Fatalf("Q-11: %d %s", code, body)
	}

	// Q-7 determinism against the real database.
	_, first := s.get(t, driftPath(a.model, a.v1), hA)
	for i := 0; i < 20; i++ {
		if _, again := s.get(t, driftPath(a.model, a.v1), hA); again != first {
			t.Fatal("Q-7: bodies differ")
		}
	}
}

// Q-5 (D12): bytewise COLLATE "C" ordering of series.
func TestIntegration_Ordering(t *testing.T) {
	s := newStack(t, false)
	a := seedTenant(t, s.oltp)
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	s.h.now = func() time.Time { return now }
	names := []string{"😀feature", "émile", "f", "age", "Émile", "_x", "b", "Age", "é", "Z", "a", "B"}
	var rows []mrow
	for _, n := range names {
		rows = append(rows, mrow{a.tenant, a.v1, n, "psi", "stream", now.Add(-time.Hour), 0.1, 1})
	}
	// metric and computed_by ordering inside one feature.
	rows = append(rows,
		mrow{a.tenant, a.v1, "a", "ks", "stream", now.Add(-time.Hour), 0.1, 1},
		mrow{a.tenant, a.v1, "a", "psi", "batch", now.Add(-time.Hour), 0.1, 1},
		mrow{a.tenant, a.v1, "a", "chi_squared", "stream", now.Add(-time.Hour), 0.1, 1},
	)
	insertMetrics(t, s.writer, rows...)
	_, body := s.get(t, driftPath(a.model, a.v1), s.bearer(t, a.tenant, "viewer"))
	var got []string
	for _, x := range decodeSeries(t, body) {
		got = append(got, fmt.Sprintf("%s|%s|%s", x["feature_name"], x["metric_type"], x["computed_by"]))
	}
	want := []string{"Age|psi|stream", "B|psi|stream", "Z|psi|stream", "_x|psi|stream",
		"a|chi_squared|stream", "a|ks|stream", "a|psi|batch", "a|psi|stream",
		"age|psi|stream", "b|psi|stream", "f|psi|stream", "Émile|psi|stream", "é|psi|stream", "émile|psi|stream", "😀feature|psi|stream"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("Q-5 order:\n got %v\nwant %v", got, want)
	}
}

// Q-8, Q-9a…c (R6): result cap against the real database.
func TestIntegration_ResultCap(t *testing.T) {
	s := newStack(t, false)
	a := seedTenant(t, s.oltp)
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	s.h.now = func() time.Time { return now }
	hA := s.bearer(t, a.tenant, "viewer")
	start := now.Add(-7 * 24 * time.Hour)

	// Q-8: a full 7-day series (2,016 points).
	insertSeries(t, s.writer, a.tenant, a.v2, "full", start, 2016)
	code, body := s.get(t, driftPath(a.model, a.v2)+"?window=7d", hA)
	if ser := decodeSeries(t, body); code != 200 || len(ser) != 1 || len(ser[0]["points"].([]any)) != 2016 {
		t.Fatalf("Q-8: %d", code)
	}

	// Q-9a: S1 (9,995 rows, spread over features s1_0…s1_4, each at most
	// 2,016 five-minute windows of the 7-day range) + S2 (5 rows) = 10,000
	// → 200 with every series complete.
	insertBulk(t, s.writer, a.tenant, a.v1, "s1", start, 9995)
	insertSeries(t, s.writer, a.tenant, a.v1, "s2", now.Add(-time.Hour), 5)
	code, body = s.get(t, driftPath(a.model, a.v1)+"?window=7d", hA)
	total := 0
	var s2 int
	for _, x := range decodeSeries(t, body) {
		total += len(x["points"].([]any))
		if x["feature_name"] == "s2" {
			s2 = len(x["points"].([]any))
		}
	}
	if code != 200 || total != 10_000 || s2 != 5 {
		t.Fatalf("Q-9a: %d total=%d s2=%d", code, total, s2)
	}

	// Q-9b: 5 more S2 rows → 10,005 total; row 10,001 is the 6th point of
	// S2, in the middle of that series → 400 with no data.
	insertSeries(t, s.writer, a.tenant, a.v1, "s2", now.Add(-time.Hour).Add(25*time.Minute), 5)
	code, body = s.get(t, driftPath(a.model, a.v1)+"?window=7d", hA)
	if code != 400 || strings.Contains(body, `"points"`) || strings.Contains(body, `"s2"`) || strings.Contains(body, a.v1) {
		t.Fatalf("Q-9b: %d %.200s", code, body)
	}
	// Q-9c: filtered to S2 → 200 with all 10 points.
	code, body = s.get(t, driftPath(a.model, a.v1)+"?window=7d&feature_name=s2", hA)
	if ser := decodeSeries(t, body); code != 200 || len(ser) != 1 || len(ser[0]["points"].([]any)) != 10 {
		t.Fatalf("Q-9c: %d", code)
	}
}

// P-5 (R5): SQL metacharacters in filters are inert exact matches.
func TestIntegration_InjectionPayloads(t *testing.T) {
	s := newStack(t, false)
	a := seedTenant(t, s.oltp)
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	s.h.now = func() time.Time { return now }
	payloads := []string{"'; DROP TABLE drift_metrics;--", "a' OR '1'='1", `"`, "%", "_", `\`, "😀‮", "é", "<script>alert(1)</script>"}
	var rows []mrow
	for _, p := range payloads {
		rows = append(rows, mrow{a.tenant, a.v1, p, "psi", "stream", now.Add(-time.Hour), 0.1, 1})
	}
	rows = append(rows, mrow{a.tenant, a.v1, "abc", "psi", "stream", now.Add(-time.Hour), 0.1, 1})
	insertMetrics(t, s.writer, rows...)
	countRows := func() int {
		var n int
		_ = tenantExec(t, s.writer, a.tenant, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM drift_metrics WHERE model_version_id = $1::uuid`, a.v1).Scan(&n)
		})
		return n
	}
	before := countRows()
	for _, p := range payloads {
		code, body := s.get(t, driftPath(a.model, a.v1)+"?feature_name="+url.QueryEscape(p), s.bearer(t, a.tenant, "viewer"))
		ser := decodeSeries(t, body)
		if code != 200 || len(ser) != 1 || ser[0]["feature_name"] != p {
			t.Fatalf("payload %q: %d %s", p, code, body)
		}
	}
	if countRows() != before {
		t.Fatal("row count changed")
	}
}

// ---------- database permissions (D-*, T-9, T-10) ----------

func pgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

func TestIntegration_ReaderRolePrivileges(t *testing.T) {
	reader := readerPool(t)
	ctx := context.Background()
	tenant := newUUID(t)

	var super, bypass, canLogin, createRole, createDB, replication bool
	var members int
	if err := reader.QueryRow(ctx, `SELECT rolsuper, rolbypassrls, rolcanlogin, rolcreaterole, rolcreatedb, rolreplication,
		(SELECT count(*) FROM pg_auth_members m WHERE m.member = r.oid) FROM pg_roles r WHERE rolname = current_user`).
		Scan(&super, &bypass, &canLogin, &createRole, &createDB, &replication, &members); err != nil {
		t.Fatal(err)
	}
	if super || bypass || !canLogin || createRole || createDB || replication || members != 0 {
		t.Fatalf("D-9 attributes: super=%v bypass=%v login=%v createrole=%v createdb=%v replication=%v members=%d",
			super, bypass, canLogin, createRole, createDB, replication, members)
	}
	// Task 25 (timeseries/0005, ADR-0015): no privilege on drift_metrics or
	// any chunk; SELECT on drift_metrics_reader_v only.
	grants := func(table string) string {
		rows, _ := reader.Query(ctx, `SELECT privilege_type FROM information_schema.role_table_grants
			WHERE table_name = $1 AND grantee = current_user ORDER BY 1`, table)
		privs, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(privs)
	}
	if got := grants("drift_metrics"); got != "[]" {
		t.Fatalf("D-9 privileges on drift_metrics = %v, want none (Task 25)", got)
	}
	if got := grants("drift_metrics_reader_v"); got != "[SELECT]" {
		t.Fatalf("D-9 privileges on drift_metrics_reader_v = %v, want [SELECT]", got)
	}
	var chunkGrants int
	if err := reader.QueryRow(ctx, `SELECT count(*) FROM show_chunks('drift_metrics') c
		WHERE has_table_privilege(current_user, c, 'SELECT')`).Scan(&chunkGrants); err != nil || chunkGrants != 0 {
		t.Fatalf("Task 25: %d chunks readable by the reader (%v)", chunkGrants, err)
	}
	var rls, owns bool
	if err := reader.QueryRow(ctx, `SELECT relrowsecurity, relowner = (SELECT oid FROM pg_roles WHERE rolname = current_user)
		FROM pg_class WHERE oid = 'drift_metrics'::regclass`).Scan(&rls, &owns); err != nil || !rls || owns {
		t.Fatalf("D-5 RLS enabled = %v, reader owns drift_metrics = %v (%v)", rls, owns, err)
	}

	// D-2: no write of any kind, even with tenant context.
	for name, stmt := range map[string]string{
		"INSERT":   `INSERT INTO drift_metrics VALUES ('` + tenant + `', '` + tenant + `', 'f', 'psi', now(), now() + interval '5 minutes', 1, 1, 'stream')`,
		"UPDATE":   `UPDATE drift_metrics SET value = 0`,
		"DELETE":   `DELETE FROM drift_metrics`,
		"TRUNCATE": `TRUNCATE drift_metrics`,
		"SELECT":   `SELECT 1 FROM drift_metrics LIMIT 1`, // Task 25: the table itself is closed
	} {
		err := tenantExec(t, reader, tenant, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, stmt)
			return err
		})
		if pgCode(err) != "42501" {
			t.Fatalf("D-2 %s: err = %v, want 42501", name, err)
		}
	}

	// Task 25: no write through the view either. It is refused; on
	// TimescaleDB the refusal may come from the planner rather than as
	// 42501 (run #26), so any error counts and no row may change.
	if err := tenantExec(t, reader, tenant, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE drift_metrics_reader_v SET value = 0`)
		return err
	}); err == nil {
		t.Fatal("D-2 UPDATE through drift_metrics_reader_v was accepted")
	}

	// T-9: no tenant context → no rows, even where rows exist.
	w := writerPool(t)
	insertMetrics(t, w, mrow{tenant, tenant, "f", "psi", "stream", time.Now().Add(-time.Hour).Truncate(5 * time.Minute), 1, 1})
	var n int
	if err := reader.QueryRow(ctx, `SELECT count(*) FROM drift_metrics_reader_v WHERE tenant_id = $1::uuid`, tenant).Scan(&n); err != nil || n != 0 {
		t.Fatalf("T-9: %d rows without tenant context (%v)", n, err)
	}
	// Task 25 (T2): a tenant the caller sets itself (SET LOCAL
	// app.tenant_id) no longer opens anything.
	n = -1
	_ = tenantExec(t, reader, tenant, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM drift_metrics_reader_v`).Scan(&n)
	})
	if n != 0 {
		t.Fatalf("T2: %d rows with a self-set app.tenant_id", n)
	}
	// D-3: with a verified tenant (an assertion, minted here with the
	// harness's TEST_ASSERTION_KEY as the gateway would sign it) the
	// tenant's rows are visible.
	if os.Getenv("TEST_ASSERTION_KEY") == "" {
		t.Fatal("D-3 needs TEST_ASSERTION_KEY (the acceptance harness sets it)")
	}
	n = -1
	if err := withReadOnlyTenantTx(ctx, reader, tenant, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM drift_metrics_reader_v`).Scan(&n)
	}); err != nil || n != 1 {
		t.Fatalf("D-3: %d rows with a verified tenant (%v)", n, err)
	}

	// T-10: after a repository call, SET LOCAL does not leak onto the
	// pooled connection.
	pc, err := pgxpool.ParseConfig(tsdbConfigFromEnv().dsn())
	if err != nil {
		t.Fatal(err)
	}
	pc.MaxConns = 1
	one, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	repo := &pgxMetricsRepository{pool: one}
	if _, err := repo.QueryMetrics(ctx, tenant, tenant, time.Now().Add(-24*time.Hour), time.Now(), nil, nil, 10); err != nil {
		t.Fatal(err)
	}
	var setting *string
	if err := one.QueryRow(ctx, `SELECT NULLIF(current_setting('app.tenant_id', true), '')`).Scan(&setting); err != nil || setting != nil {
		t.Fatalf("T-10: app.tenant_id leaked: %v (%v)", setting, err)
	}
}

func TestIntegration_OLTPReadOnlyTransaction(t *testing.T) {
	oltp := oltpPool(t)
	a := seedTenant(t, oltp)
	err := withReadOnlyTenantTx(context.Background(), oltp, a.tenant, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE models SET description = 'x' WHERE id = $1::uuid`, a.model)
		return err
	})
	if pgCode(err) != "25006" {
		t.Fatalf("D-6: err = %v, want 25006 (read-only transaction)", err)
	}
}

// Q-13 / Q-14: database timeout and TSDB failure → generic 500, no data.
func TestIntegration_TimeoutAndTSDBFailure(t *testing.T) {
	s := newStack(t, false)
	a := seedTenant(t, s.oltp)
	hA := s.bearer(t, a.tenant, "viewer")
	old := dbOperationTimeout
	dbOperationTimeout = time.Nanosecond
	code, body := s.get(t, driftPath(a.model, a.v1), hA)
	dbOperationTimeout = old
	if code != 500 || body != `{"error":"internal error"}`+"\n" {
		t.Fatalf("Q-13: %d %q", code, body)
	}
	dead := tsdbConfigFromEnv()
	dead.Port = "1"
	deadPool, err := pgxpool.New(context.Background(), dead.dsn())
	if err != nil {
		t.Fatal(err)
	}
	defer deadPool.Close()
	s.h.metrics = &pgxMetricsRepository{pool: deadPool}
	code, body = s.get(t, driftPath(a.model, a.v1), hA)
	if code != 500 || body != `{"error":"internal error"}`+"\n" {
		t.Fatalf("Q-14: %d %q", code, body)
	}
}

// D-7: a wrong reader password fails startup without exposing secrets.
func TestIntegration_WrongPasswordErrorHasNoSecret(t *testing.T) {
	readerPool(t) // skip unless the reader setup exists
	c := tsdbConfigFromEnv()
	c.Password = "WRONG-pw-SECRET-123"
	_, err := newPool(context.Background(), c)
	if err == nil {
		t.Fatal("expected failure")
	}
	if strings.Contains(err.Error(), "SECRET-123") || strings.Contains(err.Error(), "postgres://") {
		t.Fatalf("error leaks credentials: %v", err)
	}
}

// ---------- migration 0003 (D-4a, D-4b, D-8, D-10, D-11, Q-6) ----------

func migrationSQL(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "packages", "db-schema", "timeseries", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// scratchDB creates a fresh database as the owner and drops it afterwards.
func scratchDB(t *testing.T, opts string) (string, dbConfig) {
	t.Helper()
	admin := connect(t, ownerConfig(t, "postgres"), "")
	name := "qs_test_" + strings.ReplaceAll(newUUID(t)[:8], "-", "")
	if _, err := admin.Exec(context.Background(), `CREATE DATABASE `+name+` `+opts); err != nil {
		t.Fatalf("create scratch database: %v", err)
	}
	t.Cleanup(func() {
		admin.Exec(context.Background(), `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`)
	})
	return name, ownerConfig(t, name)
}

func execSQL(t *testing.T, c dbConfig, sql string) error {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), c.dsn())
	if err != nil {
		t.Fatalf("connect %s: %v", c.describe(), err)
	}
	defer conn.Close(context.Background())
	_, err = conn.Exec(context.Background(), sql)
	return err
}

// roleSnapshot captures everything migration 0003 could change about a
// role: attributes as super/bypassrls/canlogin/createrole/createdb/
// replication, its privileges on drift_metrics, its memberships, and the
// current owner of drift_metrics.
type roleSnapshot struct{ attrs, grants, members, owner string }

// safeSnapshot is the expected end state of a reader role after 0003:
// safe attributes, SELECT only, no memberships, table owned by owner.
func safeSnapshot(owner string) roleSnapshot {
	return roleSnapshot{attrs: safeReaderAttrs, grants: "SELECT", owner: owner}
}

// safeReaderAttrs is the only acceptable attribute set for the reader role.
const safeReaderAttrs = "false/false/true/false/false/false"

func snapshotRole(t *testing.T, c dbConfig, role string) roleSnapshot {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), c.dsn())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	var s roleSnapshot
	_ = conn.QueryRow(context.Background(), `SELECT coalesce(string_agg(format('%s/%s/%s/%s/%s/%s', rolsuper::text, rolbypassrls::text, rolcanlogin::text, rolcreaterole::text, rolcreatedb::text, rolreplication::text), ','), '')
		FROM pg_roles WHERE rolname = $1`, role).Scan(&s.attrs)
	_ = conn.QueryRow(context.Background(), `SELECT coalesce(string_agg(privilege_type, ',' ORDER BY privilege_type), '')
		FROM information_schema.role_table_grants WHERE table_name = 'drift_metrics' AND grantee = $1`, role).Scan(&s.grants)
	_ = conn.QueryRow(context.Background(), `SELECT coalesce(string_agg(g.rolname, ',' ORDER BY g.rolname), '')
		FROM pg_auth_members m JOIN pg_roles r ON r.oid = m.member JOIN pg_roles g ON g.oid = m.roleid WHERE r.rolname = $1`, role).Scan(&s.members)
	_ = conn.QueryRow(context.Background(), `SELECT coalesce(pg_get_userbyid(relowner)::text, '')
		FROM pg_class WHERE oid = to_regclass('drift_metrics')`).Scan(&s.owner)
	return s
}

func TestIntegration_Migration0003Direct(t *testing.T) {
	_, c := scratchDB(t, "")
	if err := execSQL(t, c, migrationSQL(t, "0001_create_drift_metrics.sql")); err != nil {
		t.Fatal(err)
	}
	sql0003 := migrationSQL(t, "0003_create_query_reader_role.sql")

	// D-4a: direct execution twice — no error, one role, identical
	// attributes and grants, nothing recorded in schema_migrations.
	if err := execSQL(t, c, sql0003); err != nil {
		t.Fatalf("first run: %v", err)
	}
	first := snapshotRole(t, c, "fddp_metrics_reader")
	if err := execSQL(t, c, sql0003); err != nil {
		t.Fatalf("second run: %v", err)
	}
	second := snapshotRole(t, c, "fddp_metrics_reader")
	if first != second || first.grants != "SELECT" || first != safeSnapshot(c.User) {
		t.Fatalf("D-4a: %+v vs %+v", first, second)
	}
	conn, _ := pgx.Connect(context.Background(), c.dsn())
	var nRoles int
	var smExists bool
	_ = conn.QueryRow(context.Background(), `SELECT count(*) FROM pg_roles WHERE rolname = 'fddp_metrics_reader'`).Scan(&nRoles)
	_ = conn.QueryRow(context.Background(), `SELECT to_regclass('schema_migrations') IS NOT NULL`).Scan(&smExists)
	conn.Close(context.Background())
	if nRoles != 1 || smExists {
		t.Fatalf("D-4a: roles=%d schema_migrations exists=%v (direct execution must not record anything)", nRoles, smExists)
	}

	// D-10/D-11/D-8 run the same SQL against renamed test roles so the
	// shared fddp_metrics_reader role is never put into a bad state.
	testRole := func(t *testing.T) (string, string) {
		t.Helper()
		role := "qs_test_reader_" + strings.ReplaceAll(newUUID(t)[:8], "-", "")
		t.Cleanup(func() {
			_ = execSQL(t, c, `REVOKE ALL ON drift_metrics FROM `+role+`; DROP ROLE IF EXISTS `+role)
		})
		return role, strings.ReplaceAll(sql0003, "fddp_metrics_reader", role)
	}

	// D-10: safe pre-existing roles with extra table grants end with
	// SELECT only (a NOLOGIN role gains LOGIN); re-running is idempotent.
	for name, setup := range map[string]string{
		"nologin-extra-grants": `CREATE ROLE %[1]s NOLOGIN; GRANT INSERT, UPDATE, DELETE, TRUNCATE ON drift_metrics TO %[1]s`,
		"login-all-grants":     `CREATE ROLE %[1]s LOGIN; GRANT ALL ON drift_metrics TO %[1]s`,
		"login-no-grants":      `CREATE ROLE %[1]s LOGIN`,
	} {
		t.Run("D-10/"+name, func(t *testing.T) {
			role, renamed := testRole(t)
			if err := execSQL(t, c, fmt.Sprintf(setup, role)); err != nil {
				t.Fatal(err)
			}
			if err := execSQL(t, c, renamed); err != nil {
				t.Fatalf("first run: %v", err)
			}
			first := snapshotRole(t, c, role)
			if first != safeSnapshot(c.User) {
				t.Fatalf("after first run: %+v", first)
			}
			if err := execSQL(t, c, renamed); err != nil {
				t.Fatalf("re-run: %v", err)
			}
			if again := snapshotRole(t, c, role); again != first {
				t.Fatalf("re-run changed the role: %+v -> %+v", first, again)
			}
		})
	}

	// D-11: every unsafe pre-existing configuration fails closed and the
	// failed run changes nothing (attributes, LOGIN, grants, memberships).
	// Each role starts NOLOGIN with extra grants, so a run that got past
	// the check would visibly add LOGIN and revoke INSERT/UPDATE.
	parent := "qs_test_parent_" + strings.ReplaceAll(newUUID(t)[:8], "-", "")
	if err := execSQL(t, c, `CREATE ROLE `+parent+` NOLOGIN`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = execSQL(t, c, `DROP ROLE IF EXISTS `+parent) })
	const attrMsg = "unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION)"
	const memberMsg = "member of another role"
	unsafe := []struct{ name, setup, want string }{
		{"rolsuper", `ALTER ROLE %s SUPERUSER`, attrMsg},
		{"rolbypassrls", `ALTER ROLE %s BYPASSRLS`, attrMsg},
		{"rolcreaterole", `ALTER ROLE %s CREATEROLE`, attrMsg},
		{"rolcreatedb", `ALTER ROLE %s CREATEDB`, attrMsg},
		{"rolreplication", `ALTER ROLE %s REPLICATION`, attrMsg},
		{"member-of-writer", `GRANT fddp_metrics_app TO %s`, memberMsg},
		{"member-of-empty-role", `GRANT ` + parent + ` TO %s`, memberMsg},
		{"createdb-and-member", `ALTER ROLE %[1]s CREATEDB; GRANT ` + parent + ` TO %[1]s`, attrMsg},
	}
	for _, tc := range unsafe {
		t.Run("D-11/"+tc.name, func(t *testing.T) {
			role, renamed := testRole(t)
			if err := execSQL(t, c, `CREATE ROLE `+role+` NOLOGIN; GRANT SELECT, INSERT, UPDATE ON drift_metrics TO `+role); err != nil {
				t.Fatal(err)
			}
			if err := execSQL(t, c, fmt.Sprintf(tc.setup, role)); err != nil {
				t.Fatalf("setup (owner must be able to set %s): %v", tc.name, err)
			}
			before := snapshotRole(t, c, role)
			if before.grants != "INSERT,SELECT,UPDATE" || strings.Split(before.attrs, "/")[2] != "false" {
				t.Fatalf("unexpected setup state: %+v", before)
			}
			for run := 1; run <= 2; run++ {
				err := execSQL(t, c, renamed)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("run %d: err = %v, want failure containing %q", run, err, tc.want)
				}
				if after := snapshotRole(t, c, role); after != before {
					t.Fatalf("run %d: failed migration changed the role: %+v -> %+v", run, before, after)
				}
			}
		})
	}

	// D-11 (runner semantics): the same failure through psql
	// --single-transaction with ON_ERROR_STOP, as migrate.sh runs it,
	// also leaves the role untouched.
	t.Run("D-11/psql-single-transaction", func(t *testing.T) {
		if _, err := exec.LookPath("psql"); err != nil {
			t.Skip("skipping: psql not available")
		}
		role, renamed := testRole(t)
		if err := execSQL(t, c, `CREATE ROLE `+role+` NOLOGIN REPLICATION; GRANT INSERT ON drift_metrics TO `+role); err != nil {
			t.Fatal(err)
		}
		before := snapshotRole(t, c, role)
		cmd := exec.Command("psql", "-v", "ON_ERROR_STOP=1", "-q", "--single-transaction",
			"-h", c.Host, "-p", c.Port, "-U", c.User, "-d", c.DBName, "-f", "-")
		cmd.Env = append(os.Environ(), "PGPASSWORD="+c.Password)
		cmd.Stdin = strings.NewReader(renamed)
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), attrMsg) {
			t.Fatalf("psql: err = %v\n%s", err, out)
		}
		if after := snapshotRole(t, c, role); after != before {
			t.Fatalf("failed run changed the role: %+v -> %+v", before, after)
		}
	})

	// After an operator fixes an unsafe role, the migration succeeds and
	// leaves exactly the safe state (fail closed is not a dead end).
	t.Run("D-11/operator-remediation", func(t *testing.T) {
		role, renamed := testRole(t)
		if err := execSQL(t, c, `CREATE ROLE `+role+` LOGIN CREATEROLE REPLICATION; GRANT `+parent+` TO `+role+`; GRANT DELETE ON drift_metrics TO `+role); err != nil {
			t.Fatal(err)
		}
		if err := execSQL(t, c, renamed); err == nil {
			t.Fatal("unsafe role accepted")
		}
		if err := execSQL(t, c, `ALTER ROLE `+role+` NOCREATEROLE NOREPLICATION; REVOKE `+parent+` FROM `+role); err != nil {
			t.Fatal(err)
		}
		if err := execSQL(t, c, renamed); err != nil {
			t.Fatalf("after remediation: %v", err)
		}
		if s := snapshotRole(t, c, role); s != safeSnapshot(c.User) {
			t.Fatalf("after remediation: %+v", s)
		}
	})

	// The real reader role in this database is still in the safe state.
	if s := snapshotRole(t, c, "fddp_metrics_reader"); s != safeSnapshot(c.User) {
		t.Fatalf("fddp_metrics_reader changed: %+v", s)
	}

	// D-8: a runner without CREATEROLE cannot apply it.
	weak := "qs_test_weak_" + strings.ReplaceAll(newUUID(t)[:8], "-", "")
	weakRole := strings.ReplaceAll(sql0003, "fddp_metrics_reader", weak+"_r")
	if err := execSQL(t, c, `CREATE ROLE `+weak+` LOGIN PASSWORD 'weak-test-only'`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = execSQL(t, c, `DROP ROLE IF EXISTS `+weak+`_r; DROP ROLE IF EXISTS `+weak) })
	wc := c
	wc.User, wc.Password = weak, "weak-test-only"
	if err := execSQL(t, wc, weakRole); err == nil {
		t.Fatal("D-8: migration succeeded without CREATEROLE")
	}
}

// D-12: a pre-existing reader role that OWNS drift_metrics is rejected.
// The table owner is exempt from the (non-FORCE) tenant_isolation policy and
// holds every privilege regardless of grants, so 0003 must fail before
// changing anything and must never transfer ownership. The setup uses the
// privileged owner connection (ALTER TABLE ... OWNER TO).
func TestIntegration_Migration0003RejectsTableOwner(t *testing.T) {
	_, c := scratchDB(t, "")
	if err := execSQL(t, c, migrationSQL(t, "0001_create_drift_metrics.sql")); err != nil {
		t.Fatal(err)
	}
	sql0003 := migrationSQL(t, "0003_create_query_reader_role.sql")
	const ownerMsg = "owns drift_metrics"

	for _, login := range []string{"NOLOGIN", "LOGIN"} {
		t.Run("D-12/"+strings.ToLower(login), func(t *testing.T) {
			role := "qs_test_owner_" + strings.ReplaceAll(newUUID(t)[:8], "-", "")
			renamed := strings.ReplaceAll(sql0003, "fddp_metrics_reader", role)
			// Cleanups run last-in first-out: ownership is restored before
			// the role is dropped (a role that owns a table cannot be).
			t.Cleanup(func() {
				_ = execSQL(t, c, `REVOKE ALL ON drift_metrics FROM `+role+`; DROP ROLE IF EXISTS `+role)
			})
			if err := execSQL(t, c, `CREATE ROLE `+role+` `+login); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = execSQL(t, c, `ALTER TABLE drift_metrics OWNER TO `+c.User) })
			if err := execSQL(t, c, `ALTER TABLE drift_metrics OWNER TO `+role); err != nil {
				t.Fatalf("setup: make %s the table owner: %v", login, err)
			}

			before := snapshotRole(t, c, role)
			wantAttrs := "false/false/false/false/false/false"
			if login == "LOGIN" {
				wantAttrs = safeReaderAttrs
			}
			if before.owner != role || before.attrs != wantAttrs || before.members != "" || before.grants == "" {
				t.Fatalf("unexpected setup state: %+v", before)
			}

			// Both direct runs fail on the ownership check and change
			// nothing: no LOGIN added, no REVOKE of the owner's privileges,
			// no ownership change.
			for run := 1; run <= 2; run++ {
				err := execSQL(t, c, renamed)
				if err == nil || !strings.Contains(err.Error(), ownerMsg) {
					t.Fatalf("run %d: err = %v, want failure containing %q", run, err, ownerMsg)
				}
				if after := snapshotRole(t, c, role); after != before {
					t.Fatalf("run %d: failed migration changed state: %+v -> %+v", run, before, after)
				}
			}

			// The same through psql --single-transaction, as migrate.sh runs it.
			if _, err := exec.LookPath("psql"); err != nil {
				t.Fatal("psql is required for the runner-semantics check")
			}
			cmd := exec.Command("psql", "-v", "ON_ERROR_STOP=1", "-q", "--single-transaction",
				"-h", c.Host, "-p", c.Port, "-U", c.User, "-d", c.DBName, "-f", "-")
			cmd.Env = append(os.Environ(), "PGPASSWORD="+c.Password)
			cmd.Stdin = strings.NewReader(renamed)
			if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), ownerMsg) {
				t.Fatalf("psql: err = %v\n%s", err, out)
			}
			if after := snapshotRole(t, c, role); after != before || after.owner != role {
				t.Fatalf("psql run changed state: %+v -> %+v", before, after)
			}

			// Restore the original owner: the same role is then a normal
			// safe reader, 0003 succeeds and stays idempotent.
			if err := execSQL(t, c, `ALTER TABLE drift_metrics OWNER TO `+c.User); err != nil {
				t.Fatal(err)
			}
			for run := 1; run <= 2; run++ {
				if err := execSQL(t, c, renamed); err != nil {
					t.Fatalf("after ownership restored, run %d: %v", run, err)
				}
				if s := snapshotRole(t, c, role); s != safeSnapshot(c.User) {
					t.Fatalf("after ownership restored, run %d: %+v", run, s)
				}
			}
		})
	}
}

// D-4b: the runner applies 0001–0003 and records 0003 exactly once;
// requires the TimescaleDB extension (0002).
func TestIntegration_Migration0003Runner(t *testing.T) {
	name, c := scratchDB(t, "")
	var available bool
	conn, _ := pgx.Connect(context.Background(), c.dsn())
	_ = conn.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM pg_available_extensions WHERE name = 'timescaledb')`).Scan(&available)
	conn.Close(context.Background())
	if !available {
		t.Skip("skipping D-4b: TimescaleDB extension not available (0002 cannot run)")
	}
	run := func() string {
		cmd := exec.Command("bash", filepath.Join("..", "..", "packages", "db-schema", "timeseries", "migrate.sh"))
		cmd.Env = append(os.Environ(), "TIMESCALE_HOST="+c.Host, "TIMESCALE_PORT="+c.Port, "TIMESCALE_USER="+c.User,
			"TIMESCALE_PASSWORD="+c.Password, "TIMESCALE_DB="+name)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("migrate.sh: %v\n%s", err, out)
		}
		return string(out)
	}
	out1 := run()
	before := snapshotRole(t, c, "fddp_metrics_reader")
	out2 := run()
	after := snapshotRole(t, c, "fddp_metrics_reader")
	if !strings.Contains(out1, "[APPLY] 0003_create_query_reader_role.sql") || !strings.Contains(out2, "[SKIP]  0003_create_query_reader_role.sql") {
		t.Fatalf("D-4b output:\n%s\n%s", out1, out2)
	}
	conn, _ = pgx.Connect(context.Background(), c.dsn())
	defer conn.Close(context.Background())
	var n int
	var hyper bool
	_ = conn.QueryRow(context.Background(), `SELECT count(*) FROM schema_migrations WHERE version = '0003_create_query_reader_role.sql'`).Scan(&n)
	_ = conn.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM timescaledb_information.hypertables WHERE hypertable_name = 'drift_metrics')`).Scan(&hyper)
	// Task 25: the runner now also applies timeseries/0005, after which the
	// reader has no grant on drift_metrics (it reads drift_metrics_reader_v).
	want := safeSnapshot(c.User)
	want.grants = ""
	if n != 1 || before != after || before != want || !hyper {
		t.Fatalf("D-4b: recorded=%d hypertable=%v before=%+v after=%+v", n, hyper, before, after)
	}
}

// Q-6: ordering is bytewise even when the database's default collation
// is not C (ICU en-US sorts case- and accent-insensitively first).
func TestIntegration_OrderingUnderNonCCollation(t *testing.T) {
	name, c := scratchDB(t, "TEMPLATE template0 LOCALE_PROVIDER icu ICU_LOCALE 'en-US' LOCALE 'C.UTF-8'")
	if err := execSQL(t, c, migrationSQL(t, "0001_create_drift_metrics.sql")); err != nil {
		t.Fatal(err)
	}
	if err := execSQL(t, c, migrationSQL(t, "0003_create_query_reader_role.sql")); err != nil {
		t.Fatal(err)
	}
	tenant, version := newUUID(t), newUUID(t)
	names := []string{"b", "B", "a", "Émile", "é", "_x", "Z", "😀"}
	var values []string
	for _, n := range names {
		values = append(values, fmt.Sprintf(`('%s','%s',%s,'psi',now() - interval '1 hour', now() - interval '55 minutes', 0.1, 1, 'stream')`,
			tenant, version, "'"+strings.ReplaceAll(n, "'", "''")+"'"))
	}
	if err := execSQL(t, c, `INSERT INTO drift_metrics VALUES `+strings.Join(values, ",")); err != nil {
		t.Fatal(err)
	}
	// The default collation really differs from C here.
	conn, _ := pgx.Connect(context.Background(), c.dsn())
	rows, _ := conn.Query(context.Background(), `SELECT feature_name FROM drift_metrics ORDER BY feature_name`)
	def, _ := pgx.CollectRows(rows, pgx.RowTo[string])
	conn.Close(context.Background())

	rc := tsdbConfigFromEnv()
	rc.DBName = name
	reader := connect(t, rc, "")
	repo := &pgxMetricsRepository{pool: reader}
	got, err := repo.QueryMetrics(context.Background(), tenant, version, time.Now().Add(-24*time.Hour), time.Now(), nil, nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, r := range got {
		order = append(order, r.FeatureName)
	}
	want := "[B Z _x a b Émile é 😀]"
	if fmt.Sprint(order) != want {
		t.Fatalf("Q-6: %v, want %s", order, want)
	}
	if fmt.Sprint(def) == want {
		t.Fatalf("Q-6 is not meaningful: default collation already orders bytewise (%v)", def)
	}
}
