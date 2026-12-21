package main

// Integration tests against a REAL PostgreSQL (OLTP migrations 0001–0017
// applied, RLS enabled), connecting as fddp_app through the POSTGRES_*
// variables db.go reads, with the REAL audit capability (packages/audit
// writing audit_outbox in the same transaction). Audit rows are read back
// as the table owner (POSTGRES_ADMIN_USER / POSTGRES_ADMIN_PASSWORD),
// because fddp_app has INSERT only on audit_outbox. Every test SKIPS when
// no database is reachable, so `go test ./...` passes without the local
// stack.
//
// Tenant isolation exercised here is APPLICATION-LEVEL: the service
// proves each rule's parent chain (model version → model) under the
// caller's tenant in its own transaction. RLS (migration 0013) filters
// rows by the caller-settable app.tenant_id and fails closed when it is
// unset; the shared fddp_app credential is not protected against misuse.
// Since r7 (migration 0021) the database also enforces tenant-consistent
// foreign keys from alert_rules to model_versions; these tests exercise
// the application-level checks, which run first, not those keys.

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/feature-drift-platform/packages/audit"
	"github.com/feature-drift-platform/packages/audit/audittest"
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

func requireOwnerPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	cfg := dbConfig{
		Host: getEnvDefault("POSTGRES_HOST", "localhost"), Port: getEnvDefault("POSTGRES_PORT", "5432"),
		User: getEnvDefault("POSTGRES_ADMIN_USER", "fddp_dev"), Password: getEnvDefault("POSTGRES_ADMIN_PASSWORD", "fddp_dev_local_only"),
		DBName: getEnvDefault("POSTGRES_DB", "fddp"),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pool, err := newPool(ctx, cfg)
	if err != nil {
		t.Skipf("skipping: table-owner connection (needed to read audit_outbox) unavailable: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// tenantTx runs fn as fddp_app under SET LOCAL (seeding and probing).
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

type seeded struct {
	tenant, model, model2, version, deprecated, other string
}

const integrationSchema = `{"age":"number","country":"string","is_member":"boolean","embedding":"number-array","'; DROP TABLE alert_rules;--":"number"}`

// seed creates, as fddp_app, a tenant with two models: model has an active
// version and a deprecated one; model2 has one version (other).
func seed(t *testing.T, pool *pgxpool.Pool) seeded {
	t.Helper()
	s := seeded{tenant: newUUID(t)}
	err := tenantTx(t, pool, s.tenant, func(tx pgx.Tx) error {
		ctx := context.Background()
		if _, err := tx.Exec(ctx, `INSERT INTO tenants (id, name, tier, region) VALUES ($1::uuid, $2, 'standard', 'us-east-1')`, s.tenant, "ar-it-"+s.tenant); err != nil {
			return err
		}
		for _, dst := range []*string{&s.model, &s.model2} {
			if err := tx.QueryRow(ctx, `INSERT INTO models (tenant_id, name) VALUES ($1::uuid, $2) RETURNING id::text`, s.tenant, "m-"+newUUID(t)).Scan(dst); err != nil {
				return err
			}
		}
		for _, v := range []struct {
			dst          *string
			model, label string
			status       string
		}{{&s.version, s.model, "v1", "active"}, {&s.deprecated, s.model, "v0", "deprecated"}, {&s.other, s.model2, "v1", "active"}} {
			if err := tx.QueryRow(ctx,
				`INSERT INTO model_versions (model_id, tenant_id, version_label, feature_schema, status)
				 VALUES ($1::uuid, $2::uuid, $3, $4::jsonb, $5) RETURNING id::text`,
				v.model, s.tenant, v.label, integrationSchema, v.status).Scan(v.dst); err != nil {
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

type itEnv struct {
	pool, owner *pgxpool.Pool
	iss         *oidcIssuer
	repo        *pgxRepository
	srv         http.Handler
	logs        *logBuf
}

// newIT wires the production stack: real OIDCAuthenticator (simulated
// issuer), real RBAC policy, real pgx repository, real audit Recorder.
func newIT(t *testing.T) *itEnv {
	t.Helper()
	pool := requireTestPool(t)
	owner := requireOwnerPool(t)
	iss := newOIDCIssuer(t)
	repo := newPgxRepository(servicePool(t), audit.NewRecorder())
	h := newHandlers(repo, rbacpolicy.MustLoad())
	logs := &logBuf{}
	h.logf = logs.logf
	return &itEnv{pool: pool, owner: owner, iss: iss, repo: repo, srv: newServer(h, newAuthenticator(t, iss)), logs: logs}
}

func (e *itEnv) do(t *testing.T, method, path, tok string, body interface{}) response {
	t.Helper()
	return doRequest(t, e.srv, method, path, tok, body)
}

func (e *itEnv) create(t *testing.T, s seeded, tok string, body interface{}) AlertRule {
	t.Helper()
	r := e.do(t, http.MethodPost, rulesPath(s.model, s.version), tok, body)
	if r.code != http.StatusCreated {
		t.Fatalf("create: %d %s", r.code, r.body)
	}
	assertAlertRuleShape(t, json.RawMessage(r.body))
	var a AlertRule
	_ = json.Unmarshal([]byte(r.body), &a)
	return a
}

func (e *itEnv) auditRows(t *testing.T, tenant, ruleID string) []audittest.OutboxRow {
	t.Helper()
	rows, err := audittest.OutboxForResource(context.Background(), e.owner, tenant, "alert_rule", ruleID)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func (e *itEnv) auditCount(t *testing.T, tenant string) int {
	t.Helper()
	n, err := audittest.CountOutboxForTenant(context.Background(), e.owner, tenant)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

type storedRule struct {
	tenant, version, feature, metric, comparison string
	threshold                                    float64
	suppression                                  *string
	enabled                                      bool
}

func (e *itEnv) readRule(t *testing.T, tenant, id string) (storedRule, bool) {
	t.Helper()
	var s storedRule
	found := false
	_ = tenantTx(t, e.pool, tenant, func(tx pgx.Tx) error {
		err := tx.QueryRow(context.Background(), `SELECT tenant_id::text, model_version_id::text, feature_name, metric_type, comparison, threshold, suppression_window, enabled
			FROM alert_rules WHERE id = $1::uuid`, id).Scan(&s.tenant, &s.version, &s.feature, &s.metric, &s.comparison, &s.threshold, &s.suppression, &s.enabled)
		found = err == nil
		return nil
	})
	return s, found
}

func payloadPart(t *testing.T, payload []byte, part string) map[string]interface{} {
	t.Helper()
	var p map[string]map[string]interface{}
	if err := json.Unmarshal(payload, &p); err != nil {
		t.Fatalf("payload: %v", err)
	}
	return p[part]
}

func asMap(t *testing.T, body string) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func sameJSON(a, b interface{}) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// AC-01, AC-02, AC-30, AC-33, AC-35, AC-36, AC-37, AC-38: the full CRUD
// lifecycle against PostgreSQL, with exactly one audit record per
// successful mutation, carrying tenant, actor, rule id and payload.
func TestIntegration_CRUDAndAudit(t *testing.T) {
	e := newIT(t)
	s := seed(t, e.pool)
	tok := e.iss.token(t, s.tenant, "ml_engineer")

	// Create (AC-01, AC-30, AC-36).
	resp := e.do(t, http.MethodPost, rulesPath(s.model, s.version), tok, map[string]interface{}{
		"feature_name": "age", "metric_type": "psi", "threshold": 0.25, "comparison": "gte"})
	if resp.code != 201 {
		t.Fatalf("create: %d %s", resp.code, resp.body)
	}
	assertAlertRuleShape(t, json.RawMessage(resp.body))
	var a AlertRule
	_ = json.Unmarshal([]byte(resp.body), &a)
	row, ok := e.readRule(t, s.tenant, a.ID)
	if !ok || row.tenant != s.tenant || row.version != s.version || row.feature != "age" || row.metric != "psi" ||
		row.threshold != 0.25 || row.comparison != "gte" || row.suppression != nil || !row.enabled {
		t.Fatalf("stored row: %+v (found=%v)", row, ok)
	}
	created := e.auditRows(t, s.tenant, a.ID)
	if len(created) != 1 || created[0].Action != "alert_rule.created" || created[0].TenantID != s.tenant ||
		created[0].ActorSubject != "user-ml_engineer" || created[0].ActorType != "oidc" || created[0].ResourceID != a.ID ||
		!sameJSON(payloadPart(t, created[0].Payload, "after"), asMap(t, resp.body)) || strings.Contains(string(created[0].Payload), `"before"`) {
		t.Fatalf("created audit: %+v payload=%s", created, created[0].Payload)
	}

	// Duplicates allowed, deprecated versions accepted (AC-33, AC-35).
	dup := e.create(t, s, tok, map[string]interface{}{"feature_name": "age", "metric_type": "psi", "threshold": 0.25, "comparison": "gte"})
	if dup.ID == a.ID {
		t.Fatal("duplicate create returned the same id")
	}
	if r := e.do(t, http.MethodPost, rulesPath(s.model, s.deprecated), tok, validCreate()); r.code != 201 {
		t.Fatalf("deprecated version: %d %s", r.code, r.body)
	}
	e.create(t, s, tok, map[string]interface{}{"feature_name": "country", "metric_type": "js_divergence", "threshold": 0.3, "comparison": "gt", "suppression_window": "2h"})

	// List (AC-02): bytewise order, stable bodies.
	l1 := e.do(t, http.MethodGet, rulesPath(s.model, s.version), tok, nil)
	l2 := e.do(t, http.MethodGet, rulesPath(s.model, s.version), tok, nil)
	var rules []AlertRule
	_ = json.Unmarshal([]byte(l1.body), &rules)
	if l1.code != 200 || l1.body != l2.body || len(rules) != 3 || rules[0].FeatureName != "age" || rules[2].FeatureName != "country" ||
		strings.Compare(rules[0].ID, rules[1].ID) > 0 {
		t.Fatalf("list: %d %s", l1.code, l1.body)
	}

	// Update (AC-37): before/after of exactly the supplied fields.
	u := e.do(t, http.MethodPatch, rulePath(s.model, s.version, a.ID), tok, `{"threshold":0.4,"enabled":false}`)
	if u.code != 200 {
		t.Fatalf("update: %d %s", u.code, u.body)
	}
	assertAlertRuleShape(t, json.RawMessage(u.body))
	updated := e.auditRows(t, s.tenant, a.ID)
	if len(updated) != 2 || updated[1].Action != "alert_rule.updated" ||
		!sameJSON(payloadPart(t, updated[1].Payload, "before"), map[string]interface{}{"enabled": true, "threshold": 0.25}) ||
		!sameJSON(payloadPart(t, updated[1].Payload, "after"), map[string]interface{}{"enabled": false, "threshold": 0.4}) {
		t.Fatalf("updated audit: %s", updated[len(updated)-1].Payload)
	}
	if row, _ := e.readRule(t, s.tenant, a.ID); row.threshold != 0.4 || row.enabled || row.comparison != "gte" {
		t.Fatalf("after update: %+v", row)
	}

	// Delete (AC-38): before = the rule as it was.
	if r := e.do(t, http.MethodDelete, rulePath(s.model, s.version, a.ID), tok, nil); r.code != 204 || r.body != "" {
		t.Fatalf("delete: %d %q", r.code, r.body)
	}
	deleted := e.auditRows(t, s.tenant, a.ID)
	wantBefore := asMap(t, u.body)
	if len(deleted) != 3 || deleted[2].Action != "alert_rule.deleted" || !sameJSON(payloadPart(t, deleted[2].Payload, "before"), wantBefore) ||
		strings.Contains(string(deleted[2].Payload), `"after"`) {
		t.Fatalf("deleted audit: %s", deleted[len(deleted)-1].Payload)
	}
	if _, ok := e.readRule(t, s.tenant, a.ID); ok {
		t.Fatal("rule still present after delete")
	}
	if r := e.do(t, http.MethodDelete, rulePath(s.model, s.version, a.ID), tok, nil); r.code != 404 {
		t.Fatalf("second delete: %d", r.code)
	}
	// 4 creates + 1 update + 1 delete = 6 records for this tenant.
	if n := e.auditCount(t, s.tenant); n != 6 {
		t.Fatalf("tenant audit records = %d, want 6", n)
	}
}

// AC-20, AC-21, AC-22, AC-23 (application-level ownership): tenant B
// cannot see or change A's rules, cross-tenant or cross-model parents are
// refused, 404 bodies are uniform, and no audit record is written.
func TestIntegration_CrossTenantIsolation(t *testing.T) {
	e := newIT(t)
	a, b := seed(t, e.pool), seed(t, e.pool)
	tokA, tokB := e.iss.token(t, a.tenant, "owner"), e.iss.token(t, b.tenant, "owner")
	rule := e.create(t, a, tokA, validCreate())
	before, _ := e.readRule(t, a.tenant, rule.ID)
	auditA, auditB := e.auditCount(t, a.tenant), e.auditCount(t, b.tenant)

	versionNF := `{"error":"model version not found"}` + "\n"
	ruleNF := `{"error":"alert rule not found"}` + "\n"
	cases := []struct {
		name, method, path, tok string
		body                    interface{}
		want                    string
	}{
		// AC-20: B on A's rules.
		{"B lists A", http.MethodGet, rulesPath(a.model, a.version), tokB, nil, versionNF},
		{"B patches A", http.MethodPatch, rulePath(a.model, a.version, rule.ID), tokB, `{"enabled":false}`, ruleNF},
		{"B deletes A", http.MethodDelete, rulePath(a.model, a.version, rule.ID), tokB, nil, ruleNF},
		// AC-21: A creates under B's model+version.
		{"A creates under B", http.MethodPost, rulesPath(b.model, b.version), tokA, validCreate(), versionNF},
		// AC-22: mixed parents.
		{"A model + B version", http.MethodPost, rulesPath(a.model, b.version), tokA, validCreate(), versionNF},
		{"A version under other A model", http.MethodPost, rulesPath(a.model2, a.version), tokA, validCreate(), versionNF},
		{"A lists version under other model", http.MethodGet, rulesPath(a.model2, a.version), tokA, nil, versionNF},
		// AC-23: every not-found variant has the same body per family.
		{"nonexistent version", http.MethodPost, rulesPath(a.model, newUUID(t)), tokA, validCreate(), versionNF},
		{"nonexistent rule", http.MethodPatch, rulePath(a.model, a.version, newUUID(t)), tokA, `{"enabled":true}`, ruleNF},
		{"rule under wrong version", http.MethodPatch, rulePath(a.model, a.deprecated, rule.ID), tokA, `{"enabled":true}`, ruleNF},
		{"rule under wrong model", http.MethodDelete, rulePath(a.model2, a.version, rule.ID), tokA, nil, ruleNF},
	}
	for _, c := range cases {
		if r := e.do(t, c.method, c.path, c.tok, c.body); r.code != 404 || r.body != c.want {
			t.Fatalf("%s: %d %s", c.name, r.code, r.body)
		}
	}
	if after, ok := e.readRule(t, a.tenant, rule.ID); !ok || after != before {
		t.Fatalf("A's rule changed: %+v", after)
	}
	if e.auditCount(t, a.tenant) != auditA || e.auditCount(t, b.tenant) != auditB {
		t.Fatal("a refused cross-tenant request produced an audit record")
	}
	// No rule in either tenant references a version invisible to it.
	for _, tn := range []string{a.tenant, b.tenant} {
		var orphans, rulesInB int
		_ = tenantTx(t, e.pool, tn, func(tx pgx.Tx) error {
			ctx := context.Background()
			_ = tx.QueryRow(ctx, `SELECT count(*) FROM alert_rules r WHERE NOT EXISTS (SELECT 1 FROM model_versions mv WHERE mv.id = r.model_version_id)`).Scan(&orphans)
			return tx.QueryRow(ctx, `SELECT count(*) FROM alert_rules WHERE model_version_id = $1::uuid`, b.version).Scan(&rulesInB)
		})
		if orphans != 0 || rulesInB != 0 {
			t.Fatalf("tenant %s: %d rules with an invisible version, %d rules on B's version", tn, orphans, rulesInB)
		}
	}
}

// AC-25: RLS fails closed without a tenant context, and app.tenant_id is
// transaction-local on a reused pooled connection.
func TestIntegration_RLSFailClosedAndTxLocal(t *testing.T) {
	e := newIT(t)
	s := seed(t, e.pool)
	e.create(t, s, e.iss.token(t, s.tenant, "owner"), validCreate())
	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM alert_rules`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("no tenant context saw %d rows (%v)", n, err)
	}
	cfg := e.pool.Config().Copy()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	if _, err := newPgxRepository(one, audit.NewRecorder()).ListRules(context.Background(), s.tenant, s.model, s.version, 50, 0); err != nil {
		t.Fatal(err)
	}
	var setting *string
	if err := one.QueryRow(context.Background(), `SELECT NULLIF(current_setting('app.tenant_id', true), '')`).Scan(&setting); err != nil || setting != nil {
		t.Fatalf("app.tenant_id leaked past its transaction: %v %v", setting, err)
	}
}

// AC-26: values are bind parameters; a hostile feature name is stored
// literally.
func TestIntegration_Injection(t *testing.T) {
	e := newIT(t)
	s := seed(t, e.pool)
	name := "'; DROP TABLE alert_rules;--"
	a := e.create(t, s, e.iss.token(t, s.tenant, "owner"), map[string]interface{}{"feature_name": name, "metric_type": "ks", "threshold": 0.5, "comparison": "lt"})
	if row, ok := e.readRule(t, s.tenant, a.ID); !ok || row.feature != name {
		t.Fatalf("stored feature = %q", row.feature)
	}
	var exists bool
	_ = e.pool.QueryRow(context.Background(), `SELECT to_regclass('alert_rules') IS NOT NULL`).Scan(&exists)
	if !exists {
		t.Fatal("alert_rules is gone")
	}
}

// AC-12 against PostgreSQL: the largest offsets reach the database as
// valid bigints and return []; too-large pages never reach it.
func TestIntegration_PaginationExtremes(t *testing.T) {
	e := newIT(t)
	s := seed(t, e.pool)
	tok := e.iss.token(t, s.tenant, "viewer")
	for _, q := range []string{"?page_size=1&page=" + strconv.FormatInt(math.MaxInt64, 10), "?page_size=200&page=" + strconv.FormatInt(math.MaxInt64/200, 10)} {
		if r := e.do(t, http.MethodGet, rulesPath(s.model, s.version)+q, tok, nil); r.code != 200 || r.body != "[]\n" {
			t.Fatalf("%s: %d %s", q, r.code, r.body)
		}
	}
	for _, q := range []string{"?page_size=200&page=" + strconv.FormatInt(math.MaxInt64, 10), "?page=99999999999999999999"} {
		if r := e.do(t, http.MethodGet, rulesPath(s.model, s.version)+q, tok, nil); r.code != 400 {
			t.Fatalf("%s: %d %s", q, r.code, r.body)
		}
	}
	if strings.Contains(e.logs.String(), "failed") {
		t.Fatalf("a pagination request reached an error path:\n%s", e.logs.String())
	}
}

// AC-31: a rule referenced by alerts is never deleted (409), and the
// refused delete is not audited.
func TestIntegration_ReferencedDelete(t *testing.T) {
	e := newIT(t)
	s := seed(t, e.pool)
	tok := e.iss.token(t, s.tenant, "owner")
	a := e.create(t, s, tok, validCreate())
	var alertID string
	if err := tenantTx(t, e.pool, s.tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `INSERT INTO alerts (alert_rule_id, tenant_id, severity, status) VALUES ($1::uuid, $2::uuid, 'warning', 'new') RETURNING id::text`, a.ID, s.tenant).Scan(&alertID)
	}); err != nil {
		t.Fatal(err)
	}
	n := e.auditCount(t, s.tenant)
	r := e.do(t, http.MethodDelete, rulePath(s.model, s.version, a.ID), tok, nil)
	if r.code != 409 || r.body != `{"error":"alert rule is referenced by alerts; disable it instead"}`+"\n" {
		t.Fatalf("delete referenced: %d %s", r.code, r.body)
	}
	var alerts int
	_ = tenantTx(t, e.pool, s.tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT count(*) FROM alerts WHERE id = $1::uuid`, alertID).Scan(&alerts)
	})
	if _, ok := e.readRule(t, s.tenant, a.ID); !ok || alerts != 1 || e.auditCount(t, s.tenant) != n {
		t.Fatalf("rule present=%v alerts=%d audit %d→%d", ok, alerts, n, e.auditCount(t, s.tenant))
	}
	// Disabling it instead works.
	if r := e.do(t, http.MethodPatch, rulePath(s.model, s.version, a.ID), tok, `{"enabled":false}`); r.code != 200 {
		t.Fatalf("disable: %d", r.code)
	}
}

// holdLock locks rows in a separate transaction until release is called.
func holdLock(t *testing.T, pool *pgxpool.Pool, tenant, sql, id string) (release func()) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "SET LOCAL app.tenant_id = '"+tenant+"'"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, sql, id); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	release = func() { once.Do(func() { _ = tx.Rollback(ctx) }) }
	t.Cleanup(release)
	return release
}

// AC-32: a transaction that times out (lock contention, 300 ms budget)
// fails with 500, changes nothing and writes no audit record.
func TestIntegration_AtomicTimeout(t *testing.T) {
	e := newIT(t)
	s := seed(t, e.pool)
	tok := e.iss.token(t, s.tenant, "owner")
	a := e.create(t, s, tok, validCreate())
	e.repo.txTimeout = 300 * time.Millisecond
	n := e.auditCount(t, s.tenant)

	release := holdLock(t, e.pool, s.tenant, `SELECT 1 FROM model_versions WHERE id = $1::uuid FOR UPDATE`, s.version)
	r := e.do(t, http.MethodPost, rulesPath(s.model, s.version), tok, with(validCreate(), "feature_name", "is_member", "metric_type", "chi_squared"))
	release()
	if r.code != 500 || r.body != `{"error":"internal error"}`+"\n" {
		t.Fatalf("create under lock: %d %s", r.code, r.body)
	}
	release = holdLock(t, e.pool, s.tenant, `SELECT 1 FROM alert_rules WHERE id = $1::uuid FOR UPDATE`, a.ID)
	r = e.do(t, http.MethodPatch, rulePath(s.model, s.version, a.ID), tok, `{"threshold":0.9}`)
	release()
	if r.code != 500 {
		t.Fatalf("update under lock: %d %s", r.code, r.body)
	}
	var count int
	_ = tenantTx(t, e.pool, s.tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT count(*) FROM alert_rules WHERE model_version_id = $1::uuid`, s.version).Scan(&count)
	})
	if row, _ := e.readRule(t, s.tenant, a.ID); row.threshold != 0.2 || count != 1 || e.auditCount(t, s.tenant) != n {
		t.Fatalf("partial change: threshold=%v rules=%d audit %d→%d", row.threshold, count, n, e.auditCount(t, s.tenant))
	}
	if !strings.Contains(e.logs.String(), "failed: timeout") {
		t.Fatalf("logs: %s", e.logs.String())
	}
}

// AC-34: concurrent PATCHes are both applied (row lock serializes them,
// last write wins per field); a PATCH that loses a race with DELETE gets
// 404, never 500.
func TestIntegration_Concurrency(t *testing.T) {
	e := newIT(t)
	s := seed(t, e.pool)
	tok := e.iss.token(t, s.tenant, "owner")
	a := e.create(t, s, tok, validCreate())

	release := holdLock(t, e.pool, s.tenant, `SELECT 1 FROM alert_rules WHERE id = $1::uuid FOR UPDATE`, a.ID)
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i, body := range []string{`{"threshold":0.7}`, `{"enabled":false}`} {
		wg.Add(1)
		go func(i int, body string) {
			defer wg.Done()
			codes[i] = e.do(t, http.MethodPatch, rulePath(s.model, s.version, a.ID), tok, body).code
		}(i, body)
	}
	time.Sleep(200 * time.Millisecond)
	release()
	wg.Wait()
	if row, _ := e.readRule(t, s.tenant, a.ID); codes[0] != 200 || codes[1] != 200 || row.threshold != 0.7 || row.enabled {
		t.Fatalf("concurrent patches: %v %+v", codes, row)
	}

	// PATCH racing DELETE: DELETE queues first on the lock, PATCH second.
	release = holdLock(t, e.pool, s.tenant, `SELECT 1 FROM alert_rules WHERE id = $1::uuid FOR UPDATE`, a.ID)
	var del, patch int
	wg.Add(2)
	go func() {
		defer wg.Done()
		del = e.do(t, http.MethodDelete, rulePath(s.model, s.version, a.ID), tok, nil).code
	}()
	time.Sleep(150 * time.Millisecond)
	go func() {
		defer wg.Done()
		patch = e.do(t, http.MethodPatch, rulePath(s.model, s.version, a.ID), tok, `{"threshold":0.1}`).code
	}()
	time.Sleep(150 * time.Millisecond)
	release()
	wg.Wait()
	if del != 204 || patch != 404 {
		t.Fatalf("delete=%d patch=%d, want 204/404", del, patch)
	}
}

// AC-39: failures and lists write no audit record; a forced audit-write
// failure is a 500 and rolls the mutation back.
func TestIntegration_AuditAtomicity(t *testing.T) {
	e := newIT(t)
	s := seed(t, e.pool)
	tok := e.iss.token(t, s.tenant, "owner")
	a := e.create(t, s, tok, validCreate())
	n := e.auditCount(t, s.tenant)
	for _, r := range []struct {
		method, path, tok string
		body              interface{}
	}{
		{http.MethodPost, rulesPath(s.model, s.version), tok, with(validCreate(), "threshold", -1)},
		{http.MethodPost, rulesPath(s.model, s.version), tok, with(validCreate(), "feature_name", "absent")},
		{http.MethodPost, rulesPath(s.model, newUUID(t)), tok, validCreate()},
		{http.MethodPost, rulesPath(s.model, s.version), e.iss.token(t, s.tenant, "viewer"), validCreate()},
		{http.MethodPost, rulesPath(s.model, s.version), "", validCreate()},
		{http.MethodPatch, rulePath(s.model, s.version, a.ID), tok, `{}`},
		{http.MethodPatch, rulePath(s.model, s.version, a.ID), tok, `{"threshold":-5}`},
		{http.MethodPatch, rulePath(s.model, s.version, newUUID(t)), tok, `{"enabled":false}`},
		{http.MethodDelete, rulePath(s.model, s.version, newUUID(t)), tok, nil},
		{http.MethodGet, rulesPath(s.model, s.version), tok, nil},
		{http.MethodGet, rulesPath(s.model, s.version) + "?page=0", tok, nil},
	} {
		if resp := e.do(t, r.method, r.path, r.tok, r.body); resp.code < 200 || (resp.code < 400 && r.method != http.MethodGet) {
			t.Fatalf("%s %s unexpectedly succeeded: %d", r.method, r.path, resp.code)
		}
	}
	if got := e.auditCount(t, s.tenant); got != n {
		t.Fatalf("audit records %d→%d for failures/lists", n, got)
	}

	e.repo.audit = &audittest.FakeRecorder{Err: errors.New("simulated audit outage")}
	for _, r := range []response{
		e.do(t, http.MethodPost, rulesPath(s.model, s.version), tok, with(validCreate(), "metric_type", "ks", "threshold", 0.33)),
		e.do(t, http.MethodPatch, rulePath(s.model, s.version, a.ID), tok, `{"threshold":0.9}`),
		e.do(t, http.MethodDelete, rulePath(s.model, s.version, a.ID), tok, nil),
	} {
		if r.code != 500 || r.body != `{"error":"internal error"}`+"\n" {
			t.Fatalf("with failing audit: %d %s", r.code, r.body)
		}
	}
	var ks int
	_ = tenantTx(t, e.pool, s.tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT count(*) FROM alert_rules WHERE metric_type = 'ks' AND model_version_id = $1::uuid`, s.version).Scan(&ks)
	})
	if row, ok := e.readRule(t, s.tenant, a.ID); !ok || row.threshold != 0.2 || ks != 0 {
		t.Fatalf("mutations survived a failed audit write: present=%v threshold=%v ks=%d", ok, row.threshold, ks)
	}
	if !strings.Contains(e.logs.String(), "create failed: unexpected error") {
		t.Fatalf("logs: %s", e.logs.String())
	}
}

// AC-44: no credential in startup errors; audit payloads hold rule
// configuration only, never tokens, headers or secrets.
func TestIntegration_SecretsNotLeaked(t *testing.T) {
	e := newIT(t)
	s := seed(t, e.pool)
	tok := e.iss.token(t, s.tenant, "owner")
	a := e.create(t, s, tok, validCreate())
	e.do(t, http.MethodPatch, rulePath(s.model, s.version, a.ID), tok, `{"comparison":"lt"}`)
	for _, row := range e.auditRows(t, s.tenant, a.ID) {
		for _, bad := range []string{tok, "Bearer", "Authorization", "password", "tenant_id"} {
			if strings.Contains(string(row.Payload), bad) || strings.Contains(row.Summary, bad) {
				t.Fatalf("audit record contains %q: %s", bad, row.Payload)
			}
		}
	}
	cfg := dbConfigFromEnv()
	cfg.Password = "zq-wrong-password-test-only"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := newPool(ctx, cfg)
	if err == nil {
		t.Fatal("connected with a wrong password")
	}
	if strings.Contains(err.Error(), cfg.Password) || strings.Contains(err.Error(), "postgres://") {
		t.Fatalf("error leaks the DSN or password: %v", err)
	}
	for _, s := range []string{tok, "Bearer", "0.2", "age"} {
		if strings.Contains(e.logs.String(), s) {
			t.Fatalf("logs contain %q", s)
		}
	}
}

// AUD-02 through the service: a feature name that is credential-like
// content (possible in a version created before the audit allowlist
// existed) makes the audit write fail, so the rule is not created and no
// audit row exists; a feature literally named "token" is fine. r7: the
// refusal is a 400 naming the problem (the request is at fault), no
// longer a 500, and the secret is never echoed or logged.
func TestIntegration_AuditUnsafeFeatureNameRollsBack(t *testing.T) {
	e := newIT(t)
	s := seed(t, e.pool)
	bad := "password=hunter2"
	var v string
	if err := tenantTx(t, e.pool, s.tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `INSERT INTO model_versions (model_id, tenant_id, version_label, feature_schema, status)
			VALUES ($1::uuid, $2::uuid, 'legacy', $3::jsonb, 'active') RETURNING id::text`,
			s.model, s.tenant, `{"password=hunter2":"number","token":"string"}`).Scan(&v)
	}); err != nil {
		t.Fatal(err)
	}
	tok := e.iss.token(t, s.tenant, "owner")
	n := e.auditCount(t, s.tenant)
	r := e.do(t, http.MethodPost, rulesPath(s.model, v), tok, map[string]interface{}{"feature_name": bad, "metric_type": "psi", "threshold": 0.1, "comparison": "gt"})
	if r.code != 400 || !strings.Contains(r.body, "credential-like text") || strings.Contains(r.body, "hunter2") {
		t.Fatalf("unsafe feature name: %d %s", r.code, r.body)
	}
	var rules int
	_ = tenantTx(t, e.pool, s.tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT count(*) FROM alert_rules WHERE model_version_id = $1::uuid`, v).Scan(&rules)
	})
	if rules != 0 || e.auditCount(t, s.tenant) != n {
		t.Fatalf("rule or audit row persisted: rules=%d audit %d→%d", rules, n, e.auditCount(t, s.tenant))
	}
	if strings.Contains(e.logs.String(), "hunter2") {
		t.Fatalf("logs: %s", e.logs.String())
	}
	if r := e.do(t, http.MethodPost, rulesPath(s.model, v), tok, map[string]interface{}{"feature_name": "token", "metric_type": "js_divergence", "threshold": 0.1, "comparison": "gt"}); r.code != 201 {
		t.Fatalf("feature named token: %d %s", r.code, r.body)
	}
}
