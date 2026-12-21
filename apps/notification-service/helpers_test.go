package main

// Shared helpers for the notification-service tests.
//
// Integration tests run against a REAL local PostgreSQL 16 in DISPOSABLE
// scratch databases only (created and dropped by the tests; migrations
// 0001–0020 applied directly as the owner). They skip, never fail, when no
// database is reachable. Kafka is kfake (in-process; NOT a real broker),
// webhook receivers are httptest TLS servers and SMTP is the
// in-repository smtptest responder (NOT a real SMTP server): none of this
// is evidence for the real-infrastructure criteria NS-81–NS-85.
//
// The relay role: the package database applies 0020 with
// fddp_notification_relay renamed to a per-run LOGIN role with a random
// password (dropped at the end), so the cluster-wide real role is never
// altered or given a password by the tests. The real migration text is
// applied unchanged by the migration tests.
//
// Environment (local-stack conventions):
//
//	POSTGRES_HOST / POSTGRES_PORT                  (localhost / 5432)
//	POSTGRES_USER / POSTGRES_PASSWORD              runtime role (fddp_app)
//	POSTGRES_ADMIN_USER / POSTGRES_ADMIN_PASSWORD  table owner (fddp_dev)

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/feature-drift-platform/packages/audit"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	delivery "github.com/feature-drift-platform/packages/notification-delivery"
	"github.com/feature-drift-platform/packages/notification-delivery/smtptest"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func testDSN(user, password, db string) string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(user, password),
		Host: env("POSTGRES_HOST", "localhost") + ":" + env("POSTGRES_PORT", "5432"), Path: "/" + db, RawQuery: "sslmode=disable"}
	return u.String()
}

func adminUser() (string, string) {
	return env("POSTGRES_ADMIN_USER", "fddp_dev"), env("POSTGRES_ADMIN_PASSWORD", "fddp_dev_local_only")
}

func appCreds() (string, string) {
	return env("POSTGRES_USER", "fddp_app"), os.Getenv("POSTGRES_PASSWORD")
}

// routerCreds is the router's login (Task 25, migration 0026:
// fddp_notification_router); without NOTIFICATION_ROUTER_POSTGRES_USER the
// router runs as the app login, as before.
func routerCreds() (string, string) {
	if u := os.Getenv("NOTIFICATION_ROUTER_POSTGRES_USER"); u != "" {
		return u, os.Getenv("NOTIFICATION_ROUTER_POSTGRES_PASSWORD")
	}
	return appCreds()
}

// workerCreds is the login the end-to-end test gives the dispatch worker
// (TEST_DISPATCH_POSTGRES_USER, e.g. fddp_dispatch; default the app login).
// Since Task 25 the service's own login needs tenant assertions, which a
// worker never has.
func workerCreds() (string, string) {
	if u := os.Getenv("TEST_DISPATCH_POSTGRES_USER"); u != "" {
		return u, os.Getenv("TEST_DISPATCH_POSTGRES_PASSWORD")
	}
	return appCreds()
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func uuid4() string {
	id, err := newUUIDv4()
	if err != nil {
		panic(err)
	}
	return id
}

func pgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// ---- package database (TestMain) ----

var pkg struct {
	db        string // "" when PostgreSQL is unavailable
	reason    string
	relayUser string
	relayPass string
}

func repoRootDir() string {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		panic(err)
	}
	return root
}

func migrationPaths() ([]string, error) {
	files, err := filepath.Glob(filepath.Join(repoRootDir(), "packages", "db-schema", "migrations", "*.sql"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	if len(files) < 20 {
		return nil, fmt.Errorf("expected at least 20 migrations, found %d", len(files))
	}
	return files, nil
}

func migration0020Text() string {
	b, err := os.ReadFile(filepath.Join(repoRootDir(), "packages", "db-schema", "migrations", "0020_notification_delivery.sql"))
	if err != nil {
		panic(err)
	}
	return string(b)
}

func execAdmin(ctx context.Context, db, sql string) error {
	u, p := adminUser()
	conn, err := pgx.Connect(ctx, testDSN(u, p, db))
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	_, err = conn.Exec(ctx, sql)
	return err
}

// applyMigrationsTo applies 0001–0019 unchanged and 0020 with the relay
// role renamed to relayName (when non-empty).
func applyMigrationsTo(ctx context.Context, db, relayName string) error {
	files, err := migrationPaths()
	if err != nil {
		return err
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		sql := string(b)
		if strings.HasPrefix(filepath.Base(f), "0020") && relayName != "" {
			sql = strings.ReplaceAll(sql, relayRole, relayName)
		}
		if err := execAdmin(ctx, db, sql); err != nil {
			return fmt.Errorf("%s: %s", filepath.Base(f), errorClass(err))
		}
	}
	return nil
}

func TestMain(m *testing.M) {
	// Tests use the egress test override and plaintext SMTP; both are
	// honoured only in the test environment.
	_ = os.Setenv(delivery.EnvironmentVar, "test")
	os.Exit(providerEgressGuard(func() int {
		ctx := context.Background()
		u, p := adminUser()
		admin, err := pgx.Connect(ctx, testDSN(u, p, "postgres"))
		if err != nil {
			pkg.reason = "PostgreSQL unreachable"
			return m.Run()
		}
		defer admin.Close(context.Background())
		pkg.db = "nt_pkg_" + randHex(4)
		pkg.relayUser = "nt_relay_" + randHex(4)
		pkg.relayPass = randHex(16)
		if _, err := admin.Exec(ctx, `CREATE DATABASE `+pkg.db); err != nil {
			pkg.reason, pkg.db = "cannot create scratch database", ""
			return m.Run()
		}
		defer func() {
			_, _ = admin.Exec(context.Background(), `DROP DATABASE IF EXISTS `+pkg.db+` WITH (FORCE)`)
			_, _ = admin.Exec(context.Background(), `DROP ROLE IF EXISTS `+pkg.relayUser)
		}()
		if _, err := admin.Exec(ctx, fmt.Sprintf(`CREATE ROLE %s LOGIN PASSWORD '%s'`, pkg.relayUser, pkg.relayPass)); err != nil {
			pkg.reason, pkg.db = "cannot create relay test role", ""
			return m.Run()
		}
		if err := applyMigrationsTo(ctx, pkg.db, pkg.relayUser); err != nil {
			fmt.Fprintln(os.Stderr, "notification-service tests: migrations failed:", err)
			return 1
		}
		if err := loadTestAssertionKey(ctx, pkg.db); err != nil {
			fmt.Fprintln(os.Stderr, "notification-service tests: loading the assertion key failed:", errorClass(err))
			return 1
		}
		return m.Run()
	}()))
}

func needDB(t *testing.T) string {
	t.Helper()
	if pkg.db == "" {
		t.Skipf("skipping: %s", pkg.reason)
	}
	return pkg.db
}

func connectAs(t *testing.T, user, password, db string) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p, err := pgxpool.New(ctx, testDSN(user, password, db))
	if err == nil {
		err = p.Ping(ctx)
	}
	if err != nil {
		if p != nil {
			p.Close()
		}
		t.Skipf("skipping: cannot connect as %s: %s", user, errorClass(err))
	}
	t.Cleanup(p.Close)
	return p
}

func appPool(t *testing.T) *pgxpool.Pool {
	u, p := appCreds()
	return connectAs(t, u, p, needDB(t))
}

func ownerPool(t *testing.T) *pgxpool.Pool {
	u, p := adminUser()
	return connectAs(t, u, p, needDB(t))
}

func routerPoolT(t *testing.T) *pgxpool.Pool {
	u, p := routerCreds()
	return connectAs(t, u, p, needDB(t))
}

func relayPoolT(t *testing.T) *pgxpool.Pool {
	return connectAs(t, pkg.relayUser, pkg.relayPass, needDB(t))
}

// scratchDB creates an empty disposable database (dropped at cleanup).
func scratchDB(t *testing.T) (string, *pgxpool.Pool) {
	t.Helper()
	u, p := adminUser()
	admin := connectAs(t, u, p, "postgres")
	name := "nt_test_" + randHex(4)
	if _, err := admin.Exec(context.Background(), `CREATE DATABASE `+name); err != nil {
		t.Fatalf("create scratch db: %s", errorClass(err))
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`) })
	return name, admin
}

// ---- tenant fixture (written as the table owner) ----

type fixture struct {
	t      *testing.T
	owner  *pgxpool.Pool
	tenant string
	model  string
	ver    string
	rule   string
}

func newFixture(t *testing.T, owner *pgxpool.Pool) *fixture {
	t.Helper()
	ctx := context.Background()
	f := &fixture{t: t, owner: owner, tenant: uuid4(), model: uuid4(), ver: uuid4(), rule: uuid4()}
	mustExec(t, owner, `INSERT INTO tenants (id, name, tier, region) VALUES ($1::uuid, $2, 'standard', 'us-east-1')`, f.tenant, "nt-"+f.tenant)
	mustExec(t, owner, `INSERT INTO models (id, tenant_id, name) VALUES ($1::uuid, $2::uuid, $3)`, f.model, f.tenant, "m-"+f.model[:8])
	mustExec(t, owner, `INSERT INTO model_versions (id, model_id, tenant_id, version_label, feature_schema, status)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'v1', '{"age":"number"}'::jsonb, 'active')`, f.ver, f.model, f.tenant)
	mustExec(t, owner, `INSERT INTO alert_rules (id, model_version_id, tenant_id, feature_name, metric_type, threshold, comparison, enabled)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'age', 'psi', 0.2, 'gt', true)`, f.rule, f.ver, f.tenant)
	_ = ctx
	return f
}

func mustExec(t *testing.T, p *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := p.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec: %s (%s)", errorClass(err), strings.Fields(sql)[0])
	}
}

// alert inserts an open alert on a new rule (0019 allows one open alert
// per rule).
func (f *fixture) alert() string {
	f.t.Helper()
	id, rule := uuid4(), uuid4()
	mustExec(f.t, f.owner, `INSERT INTO alert_rules (id, model_version_id, tenant_id, feature_name, metric_type, threshold, comparison, enabled)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'age', 'psi', 0.2, 'gt', true)`, rule, f.ver, f.tenant)
	mustExec(f.t, f.owner, `INSERT INTO alerts (id, alert_rule_id, tenant_id, severity, status) VALUES ($1::uuid, $2::uuid, $3::uuid, 'warning', 'new')`,
		id, rule, f.tenant)
	return id
}

// channel inserts a channel directly (as the owner). Webhook channels get
// a sealed secret; the plaintext secret is returned.
func (f *fixture) channel(keys *delivery.Keyring, typ, target string, verified, disabled bool) (id, secret string) {
	f.t.Helper()
	id = uuid4()
	var cfg []byte
	var ct []byte
	var kid *string
	switch typ {
	case typeEmail:
		cfg, _ = json.Marshal(map[string]string{"recipient": target})
	case typeWebhook:
		cfg, _ = json.Marshal(map[string]string{"url": target})
		s, err := delivery.NewSigningSecret()
		if err != nil {
			f.t.Fatal(err)
		}
		secret = s
		var k string
		if ct, k, err = keys.Seal(f.tenant, id, []byte(s)); err != nil {
			f.t.Fatal(err)
		}
		kid = &k
	default:
		cfg = []byte(`{}`)
	}
	var disabledAt *time.Time
	if disabled {
		now := time.Now()
		disabledAt = &now
	}
	mustExec(f.t, f.owner, `INSERT INTO notification_channels (id, tenant_id, type, config, verified, verified_at, disabled_at, secret_ciphertext, secret_key_id)
		VALUES ($1::uuid, $2::uuid, $3, $4::jsonb, $5, CASE WHEN $5 THEN now() END, $6, $7, $8)`, id, f.tenant, typ, cfg, verified, disabledAt, ct, kid)
	return id, secret
}

// ---- keyring ----

func testKeyring(t *testing.T) (*delivery.Keyring, string) {
	t.Helper()
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	spec := "k1:" + base64.StdEncoding.EncodeToString(k)
	kr, err := delivery.ParseKeyring(spec, "k1")
	if err != nil {
		t.Fatal(err)
	}
	return kr, spec
}

// ---- logs ----

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// events returns the "event" field of every JSON log line.
func (l *logBuffer) events() []string {
	var out []string
	for _, line := range strings.Split(l.String(), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil {
			if e, ok := m["event"].(string); ok {
				out = append(out, e)
			}
		}
	}
	return out
}

func (l *logBuffer) has(event string) bool {
	for _, e := range l.events() {
		if e == event {
			return true
		}
	}
	return false
}

// lines returns the decoded log lines with the given event.
func (l *logBuffer) lines(event string) []map[string]any {
	var out []map[string]any
	for _, line := range strings.Split(l.String(), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil && m["event"] == event {
			out = append(out, m)
		}
	}
	return out
}

func newTestLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// assertNoneLogged fails if any planted sensitive value appears in logs.
func assertNoneLogged(t *testing.T, logs string, planted map[string]string) {
	t.Helper()
	for name, v := range planted {
		if v != "" && strings.Contains(logs, v) {
			t.Errorf("forbidden item %q appears in logs", name)
		}
	}
}

// ---- simulated OIDC issuer (construction as in apps/alert-rule-service) ----

const (
	testClientID = "notification-service-test"
	testKID      = "test-key-1"
)

type oidcIssuer struct {
	srv *httptest.Server
	key *rsa.PrivateKey
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

var (
	keyOnce   sync.Once
	sharedKey *rsa.PrivateKey
)

func newOIDCIssuer(t *testing.T) *oidcIssuer {
	t.Helper()
	keyOnce.Do(func() {
		var err error
		if sharedKey, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			panic(err)
		}
	})
	iss := &oidcIssuer{key: sharedKey}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		u := iss.srv.URL
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": u, "authorization_endpoint": u + "/auth", "token_endpoint": u + "/token", "jwks_uri": u + "/jwks",
			"response_types_supported": []string{"id_token"}, "subject_types_supported": []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{
			"kty": "RSA", "kid": testKID, "use": "sig", "alg": "RS256",
			"n": b64(sharedKey.PublicKey.N.Bytes()), "e": b64(big.NewInt(int64(sharedKey.PublicKey.E)).Bytes()),
		}}})
	})
	// Assigned before Start so handlers never race with the assignment.
	iss.srv = httptest.NewUnstartedServer(mux)
	iss.srv.Start()
	t.Cleanup(iss.srv.Close)
	return iss
}

func (i *oidcIssuer) token(t *testing.T, tenant, role string) string {
	t.Helper()
	now := time.Now()
	claims := map[string]any{"iss": i.srv.URL, "sub": "user-" + role, "aud": testClientID,
		"exp": now.Add(time.Hour).Unix(), "iat": now.Unix(), "tenant_id": tenant, "role": role}
	h, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": testKID})
	c, _ := json.Marshal(claims)
	in := b64(h) + "." + b64(c)
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, i.key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return in + "." + b64(sig)
}

func newAuthenticator(t *testing.T, iss *oidcIssuer) authmiddleware.Authenticator {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	auth, err := authmiddleware.NewOIDCAuthenticator(ctx, authmiddleware.OIDCConfig{
		IssuerURL: iss.srv.URL, ClientID: testClientID, TenantClaim: "tenant_id", RoleClaim: "role", ScopeClaim: "scope",
	})
	if err != nil {
		t.Fatal(err)
	}
	return auth
}

// ---- webhook receiver (httptest TLS on 127.0.0.1) ----

type received struct {
	Header http.Header
	Body   []byte
}

type receiver struct {
	srv     *httptest.Server
	mu      sync.Mutex
	reqs    []received
	status  int
	delay   time.Duration
	header  http.Header
	onReq   func()
	pool    *x509.CertPool
	respond []byte
}

func newReceiver(t *testing.T) *receiver {
	t.Helper()
	rc := &receiver{status: http.StatusOK}
	rc.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rc.mu.Lock()
		rc.reqs = append(rc.reqs, received{Header: r.Header.Clone(), Body: body})
		status, delay, hook, extra, resp := rc.status, rc.delay, rc.onReq, rc.header, rc.respond
		rc.mu.Unlock()
		if hook != nil {
			hook()
		}
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		for k, vs := range extra {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		if status >= 300 && status < 400 {
			w.Header().Set("Location", "https://example.com/elsewhere")
		}
		w.WriteHeader(status)
		_, _ = w.Write(resp)
	}))
	rc.srv.StartTLS()
	t.Cleanup(rc.srv.Close)
	rc.pool = x509.NewCertPool()
	rc.pool.AddCert(rc.srv.Certificate())
	return rc
}

func (rc *receiver) url(path string) string { return rc.srv.URL + path }

func (rc *receiver) set(status int, delay time.Duration) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.status, rc.delay = status, delay
}

func (rc *receiver) requests() []received {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return append([]received(nil), rc.reqs...)
}

// testEgress allows loopback and http (FDDP_ENVIRONMENT=test only) and
// trusts the receiver's certificate.
func testEgress(t *testing.T, pool *x509.CertPool) delivery.EgressPolicy {
	t.Helper()
	p, err := delivery.NewEgressPolicy("", true)
	if err != nil {
		t.Fatal(err)
	}
	p.RootCAs = pool
	return p
}

// ---- SMTP responder ----

func newSMTP(t *testing.T) (*smtptest.Server, delivery.SMTPConfig) {
	t.Helper()
	tlsCfg, pool, err := smtptest.SelfSignedTLS()
	if err != nil {
		t.Fatal(err)
	}
	s, err := smtptest.Start(tlsCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	host, port := s.Addr()
	cfg := delivery.SMTPConfig{Host: host, Port: port, From: "alerts@fddp.example", MessageIDDomain: "fddp.example",
		RequireSTARTTLS: true, TLSConfig: &tls.Config{RootCAs: pool, ServerName: host, MinVersion: tls.VersionTLS12}}
	return s, cfg
}

// ---- API harness: real OIDC middleware, real RBAC, real PostgreSQL ----

type apiEnv struct {
	iss   *oidcIssuer
	srv   http.Handler
	h     *handlers
	keys  *delivery.Keyring
	owner *pgxpool.Pool
	app   *pgxpool.Pool
	f     *fixture
	logs  *logBuffer
	rcv   *receiver
	smtp  *smtptest.Server
	audit *switchWriter
}

// switchWriter is the real audit.Recorder, optionally failing (NS-18).
type switchWriter struct {
	mu   sync.Mutex
	real audit.Writer
	fail bool
}

func (s *switchWriter) Record(ctx context.Context, tx pgx.Tx, p audit.Principal, e audit.Event) (string, error) {
	s.mu.Lock()
	fail := s.fail
	s.mu.Unlock()
	if fail {
		return "", fmt.Errorf("%w: simulated audit outage", audit.ErrWrite)
	}
	return s.real.Record(ctx, tx, p, e)
}

func (s *switchWriter) setFail(v bool) { s.mu.Lock(); s.fail = v; s.mu.Unlock() }

func newAPI(t *testing.T) *apiEnv {
	t.Helper()
	e := &apiEnv{owner: ownerPool(t), app: appPool(t), logs: &logBuffer{}, rcv: newReceiver(t)}
	e.f = newFixture(t, e.owner)
	e.keys, _ = testKeyring(t)
	e.iss = newOIDCIssuer(t)
	var smtpCfg delivery.SMTPConfig
	e.smtp, smtpCfg = newSMTP(t)
	e.audit = &switchWriter{real: audit.NewRecorder()}
	eg := testEgress(t, e.rcv.pool)
	policy, err := rbacpolicy.Load()
	if err != nil {
		t.Fatal(err)
	}
	e.h = &handlers{repo: &repository{pool: e.app, audit: e.audit, timeout: 10 * time.Second}, rbac: policy, keys: e.keys,
		egress: eg, webhook: delivery.NewWebhookClient(eg), mail: delivery.NewMailer(smtpCfg), slack: delivery.NewSlackClient(eg),
		log: newTestLogger(e.logs), now: time.Now}
	e.srv = newServer(e.h, newAuthenticator(t, e.iss))
	return e
}

type response struct {
	code   int
	body   string
	header http.Header
}

func (r response) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(r.body), &m); err != nil {
		t.Fatalf("response is not JSON (%d): %v", r.code, err)
	}
	return m
}

func (e *apiEnv) do(t *testing.T, method, path, token string, body any) response {
	t.Helper()
	return doRequest(t, e.srv, method, path, token, body)
}

func doRequest(t *testing.T, srv http.Handler, method, path, token string, body any) response {
	t.Helper()
	var r io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		r = strings.NewReader(b)
	default:
		raw, _ := json.Marshal(b)
		r = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, r)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return response{code: rec.Code, body: rec.Body.String(), header: rec.Header()}
}

func (e *apiEnv) token(t *testing.T, role string) string { return e.iss.token(t, e.f.tenant, role) }

// count returns a count(*) as the owner.
func count(t *testing.T, p *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := p.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("count: %s", errorClass(err))
	}
	return n
}

// openTxCount counts fddp_app backends of db with an open transaction
// (NS-51 instrumentation; queried as the owner from inside a send).
func openTxCount(t *testing.T, owner *pgxpool.Pool, db string) int {
	appUser, _ := appCreds()
	var n int
	_ = owner.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity
		WHERE datname = $1 AND usename = $2 AND xact_start IS NOT NULL`, db, appUser).Scan(&n)
	return n
}

// ---- TCP proxy for database-outage simulation ----

// pgProxy forwards to PostgreSQL; down() closes every connection and
// refuses new ones until up().
type pgProxy struct {
	ln     net.Listener
	target string
	mu     sync.Mutex
	isDown bool
	conns  map[net.Conn]struct{}
}

func newPGProxy(t *testing.T) *pgProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &pgProxy{ln: ln, target: env("POSTGRES_HOST", "localhost") + ":" + env("POSTGRES_PORT", "5432"), conns: map[net.Conn]struct{}{}}
	go p.serve()
	t.Cleanup(func() { _ = ln.Close(); p.down() })
	return p
}

func (p *pgProxy) serve() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		if p.isDown {
			p.mu.Unlock()
			_ = c.Close()
			continue
		}
		up, err := net.Dial("tcp", p.target)
		if err != nil {
			p.mu.Unlock()
			_ = c.Close()
			continue
		}
		p.conns[c], p.conns[up] = struct{}{}, struct{}{}
		p.mu.Unlock()
		go func() { _, _ = io.Copy(up, c); _ = up.Close(); _ = c.Close() }()
		go func() { _, _ = io.Copy(c, up); _ = up.Close(); _ = c.Close() }()
	}
}

func (p *pgProxy) down() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.isDown = true
	for c := range p.conns {
		_ = c.Close()
	}
	p.conns = map[net.Conn]struct{}{}
}

func (p *pgProxy) up() { p.mu.Lock(); p.isDown = false; p.mu.Unlock() }

// pool connects as the router's login (routerCreds; Task 25) to the package
// database through the proxy: only the router tests use it.
func (p *pgProxy) pool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	u, pw := routerCreds()
	_, port, _ := net.SplitHostPort(p.ln.Addr().String())
	dsn := url.URL{Scheme: "postgres", User: url.UserPassword(u, pw), Host: "127.0.0.1:" + port, Path: "/" + needDB(t), RawQuery: "sslmode=disable&connect_timeout=2"}
	cfg, err := pgxpool.ParseConfig(dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
