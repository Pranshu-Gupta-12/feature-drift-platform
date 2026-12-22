package main

// Task 34 (ADR-0024): accounts on the real database (migration 0034), as
// the service's own login fddp_rbac, through the real OIDC middleware, the
// real RBAC policy and the real audit recorder (Keycloak is a fake here;
// the accounts-e2e step runs the real one). Skips without a database.
//
// Environment (tasks0-18/run-acceptance.sh module_env): POSTGRES_SERVICE_USER
// = fddp_rbac and its password; POSTGRES_ADMIN_USER / _PASSWORD for the
// table owner (reads audit_outbox and users); TEST_ASSERTION_KEY.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/feature-drift-platform/packages/audit"
	"github.com/feature-drift-platform/packages/audit/audittest"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

func init() {
	// Task 25 pattern: with the run's key, BeginTx mints the assertion the
	// gateway would send (test code only; a service never holds the key).
	if err := authmiddleware.EnableTestAssertionMinting(os.Getenv("TEST_ASSERTION_KEY")); err != nil {
		panic("TEST_ASSERTION_KEY: " + err.Error())
	}
}

func pgPool(t *testing.T, user, password string) *pgxpool.Pool {
	t.Helper()
	c := dbConfigFromEnv()
	c.User, c.Password = user, password
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p, err := newPool(ctx, c)
	if err != nil {
		t.Skipf("skipping: no PostgreSQL as %s: %v", user, err)
	}
	t.Cleanup(p.Close)
	return p
}

type itEnv struct {
	owner, svc *pgxpool.Pool
	repo       *pgxRepository
	idp        *fakeIDP
	iss        *oidcIssuer
	srv        http.Handler
	run        string
}

func newIT(t *testing.T) *itEnv {
	t.Helper()
	if os.Getenv("POSTGRES_SERVICE_USER") == "" {
		t.Skip("skipping: POSTGRES_SERVICE_USER (fddp_rbac) not set")
	}
	e := &itEnv{
		owner: pgPool(t, getEnvDefault("POSTGRES_ADMIN_USER", "fddp_dev"), getEnvDefault("POSTGRES_ADMIN_PASSWORD", "fddp_dev_local_only")),
		svc:   pgPool(t, os.Getenv("POSTGRES_SERVICE_USER"), os.Getenv("POSTGRES_SERVICE_PASSWORD")),
		idp:   &fakeIDP{},
		iss:   newOIDCIssuer(t),
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	e.run = hex.EncodeToString(b)
	e.repo = newPgxRepository(e.svc, audit.NewRecorder())
	h := newHandlers(e.repo, rbacpolicy.MustLoad(), e.idp)
	h.logf = func(string, ...any) {}
	e.srv = newServer(h, authmiddleware.RequireActiveTenant(e.iss.authenticator(t), e.svc), testInternalToken)
	return e
}

func (e *itEnv) email(name string) string { return name + "-" + e.run + "@example.test" }
func (e *itEnv) sub(name string) string   { return "kc-" + name + "-" + e.run }

func (e *itEnv) signIn(t *testing.T, name string) *SignInResult {
	t.Helper()
	r := doRequest(t, e.srv, http.MethodPost, "/internal/v1/sign-in", testInternalToken,
		map[string]any{"subject": e.sub(name), "email": e.email(name), "email_verified": true, "name": name})
	if r.code != http.StatusOK {
		t.Fatalf("sign-in %s: %d %s", name, r.code, r.body)
	}
	var res SignInResult
	if err := json.Unmarshal([]byte(r.body), &res); err != nil {
		t.Fatal(err)
	}
	return &res
}

func (e *itEnv) tok(t *testing.T, s *SignInResult, name string) string {
	return e.iss.token(t, s.TenantID, s.Role, e.sub(name))
}

func (e *itEnv) outbox(t *testing.T, tenant, id string) []audittest.OutboxRow {
	t.Helper()
	rows, err := audittest.OutboxForResource(context.Background(), e.owner, tenant, "user", id)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestIntegration_R34_ServiceLoginIsNarrow(t *testing.T) {
	e := newIT(t)
	var user string
	var tenantsInsert, usersUpdate, roleUpdate, modelsSelect bool
	err := e.svc.QueryRow(context.Background(), `SELECT current_user, has_table_privilege('tenants', 'INSERT'),
		has_table_privilege('users', 'UPDATE'), has_column_privilege('users', 'role', 'UPDATE'), has_table_privilege('models', 'SELECT')`).
		Scan(&user, &tenantsInsert, &usersUpdate, &roleUpdate, &modelsSelect)
	if err != nil || user != "fddp_rbac" || tenantsInsert || usersUpdate || !roleUpdate || modelsSelect {
		t.Fatalf("login %q tenants INSERT %v users UPDATE %v role UPDATE %v models SELECT %v (%v)", user, tenantsInsert, usersUpdate, roleUpdate, modelsSelect, err)
	}
}

func TestIntegration_R34_Accounts(t *testing.T) {
	e := newIT(t)
	ctx := context.Background()

	// Sign-up: a new person gets a new workspace as its owner (U1); again: the same.
	ownA := e.signIn(t, "owna")
	if !ownA.Created || ownA.Role != "owner" || !isValidUUID(ownA.TenantID) {
		t.Fatalf("sign-up: %+v", ownA)
	}
	if again := e.signIn(t, "owna"); again.Created || again.TenantID != ownA.TenantID || again.UserID != ownA.UserID {
		t.Fatalf("second sign-in: %+v", again)
	}
	var tname string
	_ = e.owner.QueryRow(ctx, `SELECT name FROM tenants WHERE id = $1::uuid`, ownA.TenantID).Scan(&tname)
	if tname != "owna's workspace" {
		t.Fatalf("tenant name %q", tname)
	}
	// unverified e-mail: refused by the database function too
	if _, err := e.repo.SignIn(ctx, e.sub("x"), e.email("x"), false, "x"); !errors.Is(err, ErrEmailNotVerified) {
		t.Fatalf("unverified: %v", err)
	}
	tokA := e.tok(t, ownA, "owna")

	// Invite pat as viewer: 201 invited, audited without the e-mail.
	r := doRequest(t, e.srv, http.MethodPost, "/v1/users/invite", tokA, map[string]any{"email": strings.ToUpper(e.email("pat")), "role": "viewer"})
	if r.code != http.StatusCreated {
		t.Fatalf("invite: %d %s", r.code, r.body)
	}
	var pat User
	_ = json.Unmarshal([]byte(r.body), &pat)
	if pat.Status != "invited" || pat.Email != e.email("pat") || pat.TenantID != ownA.TenantID {
		t.Fatalf("invited: %+v", pat)
	}
	rows := e.outbox(t, ownA.TenantID, pat.ID)
	if len(rows) != 1 || rows[0].Action != "user.created" || strings.Contains(string(rows[0].Payload), "example.test") {
		t.Fatalf("audit: %+v", rows)
	}
	if r := doRequest(t, e.srv, http.MethodPost, "/v1/users/invite", tokA, map[string]any{"email": e.email("pat"), "role": "admin"}); r.code != http.StatusConflict {
		t.Fatalf("duplicate invite: %d", r.code)
	}

	// pat signs up with the invited e-mail: joins A as viewer (no new workspace).
	ps := e.signIn(t, "pat")
	if ps.Created || ps.TenantID != ownA.TenantID || ps.Role != "viewer" || ps.UserID != pat.ID {
		t.Fatalf("invited sign-in: %+v", ps)
	}
	// a viewer cannot manage users
	if r := doRequest(t, e.srv, http.MethodDelete, "/v1/users/"+ownA.UserID, e.tok(t, ps, "pat"), nil); r.code != http.StatusForbidden {
		t.Fatalf("viewer delete: %d", r.code)
	}

	// Someone with an own workspace B is invited to A: the invite wins at the
	// next sign-in, and A stays the one used last.
	ownB := e.signIn(t, "sam")
	if !ownB.Created {
		t.Fatalf("sam: %+v", ownB)
	}
	if r := doRequest(t, e.srv, http.MethodPost, "/v1/users/invite", tokA, map[string]any{"email": e.email("sam"), "role": "ml_engineer"}); r.code != http.StatusCreated {
		t.Fatalf("invite sam: %d", r.code)
	}
	if s := e.signIn(t, "sam"); s.TenantID != ownA.TenantID || s.Role != "ml_engineer" {
		t.Fatalf("sam joins A: %+v", s)
	}
	if s := e.signIn(t, "sam"); s.TenantID != ownA.TenantID {
		t.Fatalf("sam stays in A: %+v", s)
	}
	tokB := e.iss.token(t, ownB.TenantID, "owner", e.sub("sam"))

	// Tenant isolation: B's owner cannot see or change A's users.
	for _, c := range []struct{ m, p string }{{http.MethodPatch, "/v1/users/" + pat.ID + "/role"}, {http.MethodDelete, "/v1/users/" + pat.ID}} {
		if r := doRequest(t, e.srv, c.m, c.p, tokB, map[string]any{"role": "owner"}); r.code != http.StatusNotFound {
			t.Fatalf("B %s: %d %s", c.m, r.code, r.body)
		}
	}

	// Role change: audited, Keycloak told; the last owner cannot be demoted or removed.
	if r := doRequest(t, e.srv, http.MethodPatch, "/v1/users/"+pat.ID+"/role", tokA, map[string]any{"role": "admin"}); r.code != http.StatusOK || !strings.Contains(r.body, `"status":"active"`) {
		t.Fatalf("role: %d %s", r.code, r.body)
	}
	if c := e.idp.calls[len(e.idp.calls)-1]; c != (idpCall{"role", e.sub("pat"), ownA.TenantID, "admin"}) {
		t.Fatalf("keycloak: %+v", c)
	}
	if rows := e.outbox(t, ownA.TenantID, pat.ID); len(rows) != 2 || rows[1].Action != "user.role_changed" {
		t.Fatalf("role audit: %+v", rows)
	}
	if r := doRequest(t, e.srv, http.MethodPatch, "/v1/users/"+ownA.UserID+"/role", tokA, map[string]any{"role": "viewer"}); r.code != http.StatusConflict {
		t.Fatalf("last owner demoted: %d", r.code)
	}
	if r := doRequest(t, e.srv, http.MethodDelete, "/v1/users/"+ownA.UserID, tokA, nil); r.code != http.StatusConflict {
		t.Fatalf("last owner removed: %d", r.code)
	}

	// A Keycloak failure rolls the database change back.
	e.idp.err = ErrIdentity
	if r := doRequest(t, e.srv, http.MethodPatch, "/v1/users/"+pat.ID+"/role", tokA, map[string]any{"role": "viewer"}); r.code != http.StatusServiceUnavailable {
		t.Fatalf("keycloak down: %d", r.code)
	}
	e.idp.err = nil
	var role string
	_ = e.owner.QueryRow(ctx, `SELECT role FROM users WHERE id = $1::uuid`, pat.ID).Scan(&role)
	if role != "admin" {
		t.Fatalf("role after failed sync: %q", role)
	}

	// Remove pat: 204, audited, Keycloak revoked; pat's next sign-in is a new workspace.
	if r := doRequest(t, e.srv, http.MethodDelete, "/v1/users/"+pat.ID, tokA, nil); r.code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", r.code, r.body)
	}
	if c := e.idp.calls[len(e.idp.calls)-1]; c != (idpCall{"revoke", e.sub("pat"), ownA.TenantID, ""}) {
		t.Fatalf("keycloak revoke: %+v", c)
	}
	if rows := e.outbox(t, ownA.TenantID, pat.ID); len(rows) != 3 || rows[2].Action != "user.deleted" {
		t.Fatalf("delete audit: %+v", rows)
	}
	if again := e.signIn(t, "pat"); !again.Created || again.TenantID == ownA.TenantID {
		t.Fatalf("removed user signs in: %+v", again)
	}

	// The login without the gateway's assertion sees no user, even with app.tenant_id set.
	tx, err := e.svc.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL app.tenant_id = '"+ownA.TenantID+"'"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("users visible without an assertion: %d %v", n, err)
	}
}
