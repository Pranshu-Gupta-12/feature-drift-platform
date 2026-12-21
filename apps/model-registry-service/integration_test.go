package main

// Integration tests in this file exercise apps/model-registry-service
// against a REAL PostgreSQL instance with
// packages/db-schema/migrations applied through 0015 and RLS enabled
// (0013_enable_rls.sql) — connecting as the restricted fddp_app
// runtime role the migration creates specifically for this purpose,
// never as the migration-owning/superuser role (which is exempt from
// RLS; see 0013's assumption #3). This is deliberate: cross-tenant
// isolation, tenant-spoofing resistance, and transaction-local session
// scoping are database-enforced properties. A fake repository
// (repository_fake_test.go, used by handlers_test.go) cannot exercise
// any of them meaningfully — only a real Postgres connection can prove
// RLS actually filters rows the way 0013's policies claim.
//
// Connection settings come from the same POSTGRES_* environment
// variables db.go's dbConfigFromEnv already reads (POSTGRES_HOST,
// POSTGRES_PORT, POSTGRES_USER — defaulting to fddp_app,
// POSTGRES_PASSWORD, POSTGRES_DB). If no such database is reachable,
// every test in this file calls t.Skip rather than failing outright,
// so `go test ./...` still succeeds in an environment with no
// PostgreSQL available (e.g. a laptop with no local dev stack
// running) — see requireTestPool.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/feature-drift-platform/packages/audit/audittest"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

// requireTestPool connects to the database dbConfigFromEnv() describes
// and returns a ready pool, or calls t.Skip if no database is
// reachable within a short timeout.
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

// mustUnmarshal decodes JSON into v or fails the test — a small local
// helper so integration tests can assert on decoded response bodies
// the same way handlers_test.go's inline json.Unmarshal calls do.
func mustUnmarshal(t *testing.T, data []byte, v interface{}) {
	t.Helper()
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("decode JSON response: %v", err)
	}
}

// uniqueName returns a collision-free name for test rows, so
// concurrent/repeated test runs against a shared database never
// collide on models(tenant_id, name)'s unique constraint — tests in
// this file intentionally do not truncate tables between runs (doing
// so would need a superuser connection, defeating the point of
// testing exclusively through the RLS-scoped fddp_app role).
func uniqueName(prefix string) string {
	return prefix + "-" + uuid.NewString()
}

// seedTenant inserts a row into tenants(id) so a freshly-generated
// test tenant id satisfies models.tenant_id's foreign key
// (packages/db-schema/migrations/0004_create_models.sql references
// tenants(id) — a model can never legitimately exist for a tenant
// that doesn't exist). tenants itself carries no tenant_id column and
// is not one of the RLS-scoped tables in
// packages/db-schema/migrations/0013_enable_rls.sql, but fddp_app is
// only granted the CRUD it needs on tenant-scoped resource tables
// (see 0013's GRANT statements) — not INSERT on tenants — so seeding
// uses a separate connection authenticated as the migration-owning
// role instead, exactly the way an out-of-band tenant-provisioning
// process would populate this table for a real signup. This is
// test-setup plumbing only; it is not part of
// apps/model-registry-service's own request-handling path (that path
// never creates tenants).
func seedTenant(t *testing.T, ctx context.Context, id string) {
	t.Helper()
	adminCfg := dbConfig{
		Host:     getEnvDefault("POSTGRES_HOST", "localhost"),
		Port:     getEnvDefault("POSTGRES_PORT", "5432"),
		User:     getEnvDefault("POSTGRES_ADMIN_USER", "fddp_dev"),
		Password: getEnvDefault("POSTGRES_ADMIN_PASSWORD", "fddp_dev_local_only"),
		DBName:   getEnvDefault("POSTGRES_DB", "fddp"),
	}
	adminPool, err := pgxpool.New(ctx, adminCfg.dsn())
	if err != nil {
		t.Fatalf("seedTenant: connect as admin role: %v", err)
	}
	defer adminPool.Close()

	_, err = adminPool.Exec(ctx,
		`INSERT INTO tenants (id, name, tier, region) VALUES ($1::uuid, $2, 'standard', 'us-east-1')`,
		id, "test-tenant-"+id,
	)
	if err != nil {
		t.Fatalf("seedTenant: insert tenants row: %v", err)
	}
}

// asTenant returns a context carrying an authenticated OIDC principal for
// tenantID, as authmiddleware.Middleware would. Repository mutations
// record their audit event (ADR-0006) as that principal.
func asTenant(tenantID string) context.Context {
	return authmiddleware.WithPrincipal(context.Background(),
		&authmiddleware.Principal{TenantID: tenantID, Subject: "user-" + tenantID[:8], Role: "owner", AuthMethod: "oidc"})
}

// ---- Cross-tenant isolation (repository level) ----

func TestIntegration_CrossTenantIsolation_GetModel(t *testing.T) {
	requireTestPool(t) // skips without PostgreSQL; the repository uses the service login
	repo := newPgxRepository(servicePool(t))
	ctx := context.Background()

	tenantA := uuid.NewString()
	tenantB := uuid.NewString()
	seedTenant(t, ctx, tenantA)
	seedTenant(t, ctx, tenantB)

	created, err := repo.CreateModel(asTenant(tenantA), tenantA, uniqueName("model"), "", "")
	if err != nil {
		t.Fatalf("CreateModel under tenant A: %v", err)
	}

	// Tenant A can read its own model.
	if _, err := repo.GetModel(ctx, tenantA, created.ID); err != nil {
		t.Fatalf("GetModel under tenant A (owner): %v", err)
	}

	// Tenant B, a DIFFERENT tenant, must NOT be able to read it — RLS
	// (packages/db-schema/migrations/0013_enable_rls.sql) must filter
	// the row out entirely, which this repository surfaces as
	// ErrNotFound (the same error an actually-nonexistent id would
	// produce — see repository.go's ErrNotFound doc comment on why
	// that's deliberate).
	if _, err := repo.GetModel(ctx, tenantB, created.ID); err == nil {
		t.Fatal("GetModel under tenant B unexpectedly succeeded — cross-tenant row leaked")
	} else if err.Error() != ErrNotFound.Error() {
		t.Fatalf("GetModel under tenant B: got error %v, want ErrNotFound", err)
	}
}

func TestIntegration_CrossTenantIsolation_ListModels(t *testing.T) {
	requireTestPool(t) // skips without PostgreSQL; the repository uses the service login
	repo := newPgxRepository(servicePool(t))
	ctx := context.Background()

	tenantA := uuid.NewString()
	tenantB := uuid.NewString()
	seedTenant(t, ctx, tenantA)
	seedTenant(t, ctx, tenantB)
	nameA := uniqueName("model-a")

	if _, err := repo.CreateModel(asTenant(tenantA), tenantA, nameA, "", ""); err != nil {
		t.Fatalf("CreateModel under tenant A: %v", err)
	}
	if _, err := repo.CreateModel(asTenant(tenantB), tenantB, uniqueName("model-b"), "", ""); err != nil {
		t.Fatalf("CreateModel under tenant B: %v", err)
	}

	listA, err := repo.ListModels(ctx, tenantA)
	if err != nil {
		t.Fatalf("ListModels under tenant A: %v", err)
	}
	for _, m := range listA {
		if m.TenantID != tenantA {
			t.Fatalf("ListModels under tenant A returned a row from tenant %q — RLS did not filter it out", m.TenantID)
		}
	}
	found := false
	for _, m := range listA {
		if m.Name == nameA {
			found = true
		}
	}
	if !found {
		t.Fatal("ListModels under tenant A did not return tenant A's own model")
	}
}

func TestIntegration_CrossTenantIsolation_CreateModelVersionUnderForeignModel(t *testing.T) {
	requireTestPool(t) // skips without PostgreSQL; the repository uses the service login
	repo := newPgxRepository(servicePool(t))
	ctx := context.Background()

	tenantA := uuid.NewString()
	tenantB := uuid.NewString()
	seedTenant(t, ctx, tenantA)
	seedTenant(t, ctx, tenantB)

	modelA, err := repo.CreateModel(asTenant(tenantA), tenantA, uniqueName("model"), "", "")
	if err != nil {
		t.Fatalf("CreateModel under tenant A: %v", err)
	}

	// Tenant B attempts to create a version under tenant A's model —
	// this must be refused as "parent model not found," not silently
	// succeed against a foreign tenant's row.
	_, err = repo.CreateModelVersion(asTenant(tenantB), tenantB, modelA.ID, "v1", []byte(`{"x":"number"}`), nil, nil)
	if err == nil {
		t.Fatal("CreateModelVersion across tenants unexpectedly succeeded")
	}
	if err.Error() != ErrParentNotFound.Error() {
		t.Fatalf("got error %v, want ErrParentNotFound", err)
	}
}

// ---- Tenant spoofing (full HTTP stack) ----

// TestIntegration_TenantSpoofing_RequestBodyTenantIDIsIgnored proves
// the end-to-end path: even though modelCreateRequest has no
// tenant_id field to spoof in the first place (validation.go), this
// test drives the real HTTP handler stack (real RBAC + real
// pgxRepository) with two different Principals to confirm a model
// created under tenant A's authenticated identity is genuinely
// invisible to tenant B's, with no route by which tenant B could name
// its way into tenant A's data.
func TestIntegration_TenantSpoofing_CrossTenantReadViaHTTP(t *testing.T) {
	requireTestPool(t) // skips without PostgreSQL; the repository uses the service login
	repo := newPgxRepository(servicePool(t))
	policy := rbacpolicy.MustLoad()
	h := newHandlers(repo, policy)

	tenantA := uuid.NewString()
	tenantB := uuid.NewString()
	seedTenant(t, context.Background(), tenantA)
	seedTenant(t, context.Background(), tenantB)
	principalA := &authmiddleware.Principal{TenantID: tenantA, Subject: "user-a", Role: "owner", AuthMethod: "oidc"}
	principalB := &authmiddleware.Principal{TenantID: tenantB, Subject: "user-b", Role: "owner", AuthMethod: "oidc"}

	srvA := newServer(h, &stubAuthenticator{principal: principalA})
	srvB := newServer(h, &stubAuthenticator{principal: principalB})

	createRec := doJSON(t, srvA, "POST", "/v1/models", map[string]string{"name": uniqueName("spoof-target")})
	if createRec.Code != 201 {
		t.Fatalf("create under tenant A: got %d, body=%s", createRec.Code, createRec.Body.String())
	}
	var created Model
	mustUnmarshal(t, createRec.Body.Bytes(), &created)

	// Tenant B's authenticated Principal — NOT anything in a request
	// body or query string — is the only thing that determines tenant
	// scope. Even knowing tenant A's model id, tenant B gets 404, not
	// tenant A's data and not a 403 that would confirm the id exists.
	getRec := doJSON(t, srvB, "GET", "/v1/models/"+created.ID, nil)
	if getRec.Code != 404 {
		t.Fatalf("GET tenant A's model as tenant B: got %d, want 404 (body=%s)", getRec.Code, getRec.Body.String())
	}

	// And tenant A can still read its own model, proving the 404
	// above is tenant isolation, not a broken GetModel.
	getOwnRec := doJSON(t, srvA, "GET", "/v1/models/"+created.ID, nil)
	if getOwnRec.Code != 200 {
		t.Fatalf("GET own model as tenant A: got %d, want 200 (body=%s)", getOwnRec.Code, getOwnRec.Body.String())
	}
}

// ---- Transaction-local RLS ----

// TestIntegration_TransactionLocalRLS_SettingDoesNotLeakAcrossTransactions
// proves app.tenant_id is set via SET LOCAL (transaction-scoped), not
// SET or SET SESSION — the literal Task 11 requirement. If
// withTenantTx used a session-scoped SET instead, this test would
// observe the previous transaction's tenant_id value still active on
// a pooled connection in a later, unrelated transaction.
func TestIntegration_TransactionLocalRLS_SettingDoesNotLeakAcrossTransactions(t *testing.T) {
	// requireTestPool does the fast reachability check and skip; its
	// pool is intentionally not reused below because this test needs
	// a guaranteed single physical connection (see MaxConns=1 below),
	// which a shared pool cannot promise.
	_ = requireTestPool(t)
	ctx := context.Background()

	// pgxpool may hand out a DIFFERENT underlying connection for each
	// Acquire, which would make this test pass trivially without
	// proving anything about SET LOCAL's scoping. Force MaxConns to 1
	// via a dedicated single-connection pool so every transaction
	// below is guaranteed to reuse the exact same physical connection.
	cfg, err := pgxpool.ParseConfig(dbConfigFromEnv().dsn())
	if err != nil {
		t.Fatalf("parse pool config: %v", err)
	}
	cfg.MaxConns = 1
	singleConnPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Skipf("skipping: could not open single-connection pool: %v", err)
	}
	defer singleConnPool.Close()

	tenantA := uuid.NewString()

	// Transaction 1: SET LOCAL app.tenant_id = tenantA (via
	// withTenantTx, the exact helper repository_pgx.go uses for every
	// real request), then commit.
	err = withTenantTx(ctx, singleConnPool, tenantA, func(ctx context.Context, tx pgx.Tx) error {
		return nil
	})
	if err != nil {
		t.Fatalf("transaction 1 (SET LOCAL tenantA, commit): %v", err)
	}

	// Transaction 2, on the SAME physical connection (MaxConns=1),
	// deliberately does NOT set app.tenant_id at all. Per
	// 0013_enable_rls.sql's fail-closed design (current_setting with
	// missing_ok=true -> NULL -> no row ever matches tenant_id = NULL),
	// this must see current_setting('app.tenant_id', true) as EMPTY —
	// not tenantA — proving transaction 1's SET LOCAL did not survive
	// past its own COMMIT.
	tx2, err := singleConnPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin transaction 2: %v", err)
	}
	defer func() { _ = tx2.Rollback(ctx) }()

	var leaked string
	if err := tx2.QueryRow(ctx, `SELECT COALESCE(current_setting('app.tenant_id', true), '')`).Scan(&leaked); err != nil {
		t.Fatalf("query current_setting in transaction 2: %v", err)
	}
	if leaked == tenantA {
		t.Fatal("app.tenant_id from transaction 1 leaked into transaction 2 on the same connection — SET LOCAL is not being used correctly")
	}
	if leaked != "" {
		t.Fatalf("expected empty app.tenant_id in a fresh transaction with no SET LOCAL, got %q", leaked)
	}
}

// TestIntegration_FailClosed_NoTenantContextSeesZeroRows proves
// 0013_enable_rls.sql's documented fail-closed behavior directly: a
// query issued with no app.tenant_id set at all returns zero rows
// from a tenant-scoped table, not every row.
func TestIntegration_FailClosed_NoTenantContextSeesZeroRows(t *testing.T) {
	pool := requireTestPool(t)
	ctx := context.Background()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin transaction: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var count int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM models`).Scan(&count); err != nil {
		t.Fatalf("query models with no tenant context: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected 0 rows visible with no app.tenant_id set, got %d", count)
	}
}

// ---- Audit (ADR-0006; AUD-26) ----

// adminPool connects as the table owner, which (unlike fddp_app) may read
// audit_outbox.
func adminPool(t *testing.T) *pgxpool.Pool {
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

func outboxRows(t *testing.T, owner *pgxpool.Pool, tenant string) []audittest.OutboxRow {
	t.Helper()
	rows, err := owner.Query(context.Background(), `SELECT event_id::text FROM audit_outbox WHERE tenant_id = $1::uuid ORDER BY seq`, tenant)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	out := make([]audittest.OutboxRow, 0, len(ids))
	for _, id := range ids {
		o, err := audittest.ReadOutbox(context.Background(), owner, id)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, o)
	}
	return out
}

// sameJSON compares two JSON documents structurally.
func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y interface{}
	mustUnmarshal(t, a, &x)
	mustUnmarshal(t, b, &y)
	xb, _ := json.Marshal(x)
	yb, _ := json.Marshal(y)
	return string(xb) == string(yb)
}

// Every successful mutation writes exactly one outbox row with the
// resource as returned to the client; rejected requests write none.
func TestIntegration_Audit_MutationsRecordedOnSuccessOnly(t *testing.T) {
	requireTestPool(t) // skips without PostgreSQL; the repository uses the service login
	owner := adminPool(t)
	h := newHandlers(newPgxRepository(servicePool(t)), rbacpolicy.MustLoad())
	tenant := uuid.NewString()
	seedTenant(t, context.Background(), tenant)
	srv := newServer(h, &stubAuthenticator{principal: &authmiddleware.Principal{TenantID: tenant, Subject: "auditor-sub", Role: "owner", AuthMethod: "oidc"}})

	name := uniqueName("audited")
	rec := doJSON(t, srv, "POST", "/v1/models", map[string]string{"name": name, "description": "d"})
	if rec.Code != 201 {
		t.Fatalf("create model: %d %s", rec.Code, rec.Body.String())
	}
	var m Model
	mustUnmarshal(t, rec.Body.Bytes(), &m)

	vrec := doJSON(t, srv, "POST", "/v1/models/"+m.ID+"/versions", map[string]interface{}{"version_label": "v1", "feature_schema": map[string]string{"age": "number"}})
	if vrec.Code != 201 {
		t.Fatalf("create version: %d %s", vrec.Code, vrec.Body.String())
	}
	var v ModelVersion
	mustUnmarshal(t, vrec.Body.Bytes(), &v)

	prec := doJSON(t, srv, "PATCH", "/v1/models/"+m.ID+"/versions/"+v.ID, map[string]string{"status": "deprecated"})
	if prec.Code != 200 {
		t.Fatalf("update status: %d %s", prec.Code, prec.Body.String())
	}

	// Rejected requests: 409 duplicate name, 400 invalid body, 404 parent,
	// 404 version, 400 invalid status. None may write an audit row.
	for _, bad := range []struct {
		method, path string
		body         interface{}
		want         int
	}{
		{"POST", "/v1/models", map[string]string{"name": name}, 409},
		{"POST", "/v1/models", map[string]string{"name": ""}, 400},
		{"POST", "/v1/models/" + uuid.NewString() + "/versions", map[string]interface{}{"version_label": "v1", "feature_schema": map[string]string{}}, 404},
		{"PATCH", "/v1/models/" + m.ID + "/versions/" + uuid.NewString(), map[string]string{"status": "active"}, 404},
		{"PATCH", "/v1/models/" + m.ID + "/versions/" + v.ID, map[string]string{"status": "retired"}, 400},
	} {
		if r := doJSON(t, srv, bad.method, bad.path, bad.body); r.Code != bad.want {
			t.Fatalf("%s %s: got %d want %d (%s)", bad.method, bad.path, r.Code, bad.want, r.Body.String())
		}
	}
	// Reads are not recorded either.
	doJSON(t, srv, "GET", "/v1/models", nil)
	doJSON(t, srv, "GET", "/v1/models/"+m.ID, nil)

	rows := outboxRows(t, owner, tenant)
	if len(rows) != 3 {
		t.Fatalf("outbox rows = %d, want 3", len(rows))
	}
	want := []struct {
		action, rtype, rid, summary string
		payload                     string
	}{
		{"model.created", "model", m.ID, "Model created", `{"after":` + rec.Body.String() + `}`},
		{"model_version.created", "model_version", v.ID, "Model version created", `{"after":` + vrec.Body.String() + `}`},
		{"model_version.status_updated", "model_version", v.ID, "Model version status updated", `{"after":{"status":"deprecated"},"before":{"status":"active"}}`},
	}
	for i, w := range want {
		o := rows[i]
		if o.Action != w.action || o.ResourceType != w.rtype || o.ResourceID != w.rid || o.Summary != w.summary ||
			o.ActorSubject != "auditor-sub" || o.ActorType != "oidc" || o.TenantID != tenant {
			t.Fatalf("row %d: %+v", i, o)
		}
		if !sameJSON(t, o.Payload, []byte(w.payload)) {
			t.Fatalf("row %d payload = %s, want %s", i, o.Payload, w.payload)
		}
	}
}

// A failed audit write fails the request with 500 and rolls back the
// mutation, for each of the three mutations.
func TestIntegration_Audit_FailureRollsBackMutation(t *testing.T) {
	requireTestPool(t) // skips without PostgreSQL; the repository uses the service login
	owner := adminPool(t)
	tenant := uuid.NewString()
	seedTenant(t, context.Background(), tenant)
	principal := &authmiddleware.Principal{TenantID: tenant, Subject: "auditor-sub", Role: "owner", AuthMethod: "oidc"}

	// Set up a model and a version with a working recorder.
	good := newPgxRepository(servicePool(t))
	srv := newServer(newHandlers(good, rbacpolicy.MustLoad()), &stubAuthenticator{principal: principal})
	var m Model
	mustUnmarshal(t, doJSON(t, srv, "POST", "/v1/models", map[string]string{"name": uniqueName("m")}).Body.Bytes(), &m)
	var v ModelVersion
	mustUnmarshal(t, doJSON(t, srv, "POST", "/v1/models/"+m.ID+"/versions", map[string]interface{}{"version_label": "v1", "feature_schema": map[string]string{}}).Body.Bytes(), &v)
	before := len(outboxRows(t, owner, tenant))

	broken := newPgxRepository(servicePool(t))
	broken.audit = &audittest.FakeRecorder{Err: errors.New("simulated audit outage")}
	bsrv := newServer(newHandlers(broken, rbacpolicy.MustLoad()), &stubAuthenticator{principal: principal})

	failedName := uniqueName("must-not-exist")
	for _, req := range []struct {
		method, path string
		body         interface{}
	}{
		{"POST", "/v1/models", map[string]string{"name": failedName}},
		{"POST", "/v1/models/" + m.ID + "/versions", map[string]interface{}{"version_label": "v2", "feature_schema": map[string]string{}}},
		{"PATCH", "/v1/models/" + m.ID + "/versions/" + v.ID, map[string]string{"status": "deprecated"}},
	} {
		r := doJSON(t, bsrv, req.method, req.path, req.body)
		if r.Code != 500 || strings.TrimSpace(r.Body.String()) != `{"error":"internal error"}` {
			t.Fatalf("%s %s: got %d %s, want 500 internal error", req.method, req.path, r.Code, r.Body.String())
		}
	}
	var models, versions int
	var status string
	_ = owner.QueryRow(context.Background(), `SELECT count(*) FROM models WHERE tenant_id = $1::uuid AND name = $2`, tenant, failedName).Scan(&models)
	_ = owner.QueryRow(context.Background(), `SELECT count(*) FROM model_versions WHERE model_id = $1::uuid AND version_label = 'v2'`, m.ID).Scan(&versions)
	_ = owner.QueryRow(context.Background(), `SELECT status FROM model_versions WHERE id = $1::uuid`, v.ID).Scan(&status)
	if models != 0 || versions != 0 || status != "active" {
		t.Fatalf("mutations committed despite audit failure: models=%d versions=%d status=%s", models, versions, status)
	}
	if after := len(outboxRows(t, owner, tenant)); after != before {
		t.Fatalf("outbox rows changed %d -> %d", before, after)
	}
}

// AUD-02 through the service: a mutation whose audit payload would carry
// credential-like content is rejected before commit (400 since r7 — it
// was a 500 — nothing stored, no audit row); legitimate tenant names such
// as a feature called "token" are accepted. A nested schema definition is
// now refused by schema validation (400) before the audit check runs.
func TestIntegration_Audit_UnsafePayloadRollsBack(t *testing.T) {
	requireTestPool(t) // skips without PostgreSQL; the repository uses the service login
	owner := adminPool(t)
	h := newHandlers(newPgxRepository(servicePool(t)), rbacpolicy.MustLoad())
	tenant := uuid.NewString()
	seedTenant(t, context.Background(), tenant)
	srv := newServer(h, &stubAuthenticator{principal: &authmiddleware.Principal{TenantID: tenant, Subject: "auditor-sub", Role: "owner", AuthMethod: "oidc"}})

	unsafeName := uniqueName("unsafe")
	if r := doJSON(t, srv, "POST", "/v1/models", map[string]string{"name": unsafeName, "description": "db password=hunter2"}); r.Code != 400 || strings.Contains(r.Body.String(), "hunter2") {
		t.Fatalf("model with credential in description: %d %s", r.Code, r.Body.String())
	}
	var m Model
	r := doJSON(t, srv, "POST", "/v1/models", map[string]string{"name": uniqueName("safe")})
	mustUnmarshal(t, r.Body.Bytes(), &m)
	for _, schema := range []map[string]interface{}{
		{"age": map[string]interface{}{"type": "number", "api_key": "k-123"}},
		{"Bearer abcdefghijklmnopqrstuvwxyz": "string"},
	} {
		if r := doJSON(t, srv, "POST", "/v1/models/"+m.ID+"/versions", map[string]interface{}{"version_label": "bad", "feature_schema": schema}); r.Code != 400 || strings.Contains(r.Body.String(), "k-123") {
			t.Fatalf("version with unsafe schema: %d %s", r.Code, r.Body.String())
		}
	}
	if r := doJSON(t, srv, "POST", "/v1/models/"+m.ID+"/versions", map[string]interface{}{"version_label": "ok", "feature_schema": map[string]string{"token": "string", "password_strength": "number"}}); r.Code != 201 {
		t.Fatalf("legitimate feature names: %d %s", r.Code, r.Body.String())
	}
	var models, bad int
	_ = owner.QueryRow(context.Background(), `SELECT count(*) FROM models WHERE tenant_id = $1::uuid AND name = $2`, tenant, unsafeName).Scan(&models)
	_ = owner.QueryRow(context.Background(), `SELECT count(*) FROM model_versions WHERE model_id = $1::uuid AND version_label = 'bad'`, m.ID).Scan(&bad)
	rows := outboxRows(t, owner, tenant)
	if models != 0 || bad != 0 || len(rows) != 2 {
		t.Fatalf("unsafe mutations persisted: models=%d versions=%d outbox=%d (want 0/0/2)", models, bad, len(rows))
	}
	for _, o := range rows {
		if strings.Contains(string(o.Payload), "hunter2") || strings.Contains(string(o.Payload), "Bearer") || strings.Contains(string(o.Payload), "k-123") {
			t.Fatalf("outbox payload carries a secret: %s", o.Payload)
		}
	}
}
