package main

// Task 40 (ADR-0039): check, suspend and resume on the real database, as the
// login that runs the migrations. Skips without a database.

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/feature-drift-platform/packages/audit/audittest"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

func (e *itEnv) operator(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := runWorkspace(context.Background(), e.owner, args[0], strings.Join(args[1:], ""), &out)
	return out.String(), err
}

func (e *itEnv) ownerExec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := e.owner.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// line returns the row of one workspace, its columns separated by one space.
func line(out, id string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, id) {
			return strings.Join(strings.Fields(l), " ")
		}
	}
	return ""
}

func TestIntegration_R40_CheckShowsStatusPeopleAndPredictions(t *testing.T) {
	e := newIT(t)
	a, b := e.signIn(t, "w40a"), e.signIn(t, "w40b")
	e.ownerExec(t, `INSERT INTO users (tenant_id, email, role) VALUES ($1::uuid, $2, 'viewer')`, a.TenantID, e.email("w40-invited"))
	e.ownerExec(t, `INSERT INTO usage_counters (tenant_id, period, predictions_ingested)
		VALUES ($1::uuid, to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM'), 1234), ($1::uuid, '2020-01', 99)`, a.TenantID)
	e.ownerExec(t, "UPDATE tenants SET name = E'Red\\x1b[31m & Co' WHERE id = $1::uuid", a.TenantID)

	out, err := e.operator(t, "check", strings.ToUpper(a.TenantID))
	if err != nil {
		t.Fatal(err)
	}
	// The name is what a person typed: it must not reach the terminal as a command.
	if got, want := line(out, a.TenantID), a.TenantID+` active 1 1234 "Red\x1b[31m & Co"`; got != want {
		t.Errorf("checked %q, want %q", got, want)
	}
	if strings.Contains(out, b.TenantID) || !strings.Contains(out, "PREDICTIONS THIS MONTH") {
		t.Errorf("one workspace asked for, got %s", out)
	}
	all, err := e.operator(t, "check")
	if err != nil || line(all, a.TenantID) == "" || line(all, b.TenantID) != b.TenantID+` active 1 0 "w40b's workspace"` {
		t.Errorf("all workspaces: %v\n%s", err, all)
	}
}

func TestIntegration_R40_SuspendRefusesPeopleAndKeysAndResumeAllowsThem(t *testing.T) {
	e := newIT(t)
	a, b := e.signIn(t, "s40a"), e.signIn(t, "s40b")
	tokA, tokB := e.tok(t, a, "s40a"), e.tok(t, b, "s40b")
	key := e.newKey(t, tokA, "ingest")
	// A fresh guard each time: the running services remember a status for 30 seconds.
	settings := func(tok string) int {
		h := newHandlers(e.repo, rbacpolicy.MustLoad(), e.idp)
		return doRequest(t, newServer(h, authmiddleware.RequireActiveTenant(e.iss.authenticator(t), e.svc), testInternalToken), http.MethodGet, "/v1/tenant", tok, nil).code
	}
	keyWorks := func() (n int) {
		if err := e.owner.QueryRow(context.Background(), `SELECT count(*) FROM lookup_api_key_by_hash($1)`, authmiddleware.HashKey(key.Key)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	events := func() []audittest.OutboxRow {
		rows, err := audittest.OutboxForResource(context.Background(), e.owner, a.TenantID, "tenant", a.TenantID)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	if settings(tokA) != 200 || keyWorks() != 1 {
		t.Fatal("the workspace does not work before the test")
	}

	out, err := e.operator(t, "suspend", strings.ToUpper(a.TenantID))
	if err != nil || !strings.Contains(out, `"s40a's workspace" is suspended`) || !strings.Contains(out, "30 seconds") {
		t.Fatalf("suspend: %v %s", err, out)
	}
	if s, k, other := settings(tokA), keyWorks(), settings(tokB); s != 401 || k != 0 || other != 200 {
		t.Errorf("suspended: person %d, key found %d times, another workspace %d", s, k, other)
	}
	if out, _ := e.operator(t, "check", a.TenantID); !strings.Contains(line(out, a.TenantID), " suspended 1 ") {
		t.Errorf("check: %s", out)
	}
	if out, err := e.operator(t, "suspend", a.TenantID); err != nil || !strings.Contains(out, "already suspended") || len(events()) != 1 {
		t.Errorf("twice: %v %s, %d events", err, out, len(events()))
	}

	out, err = e.operator(t, "resume", a.TenantID)
	if err != nil || !strings.Contains(out, `"s40a's workspace" is active`) || settings(tokA) != 200 || keyWorks() != 1 {
		t.Errorf("resume: %v %s", err, out)
	}
	if out, err := e.operator(t, "resume", a.TenantID); err != nil || !strings.Contains(out, "already active") {
		t.Errorf("resume twice: %v %s", err, out)
	}
	rows := events()
	if len(rows) != 2 || rows[0].Action != "tenant.suspended" || rows[1].Action != "tenant.resumed" {
		t.Fatalf("activity log: %+v", rows)
	}
	for _, r := range rows {
		if r.ActorType != "system" || r.ActorSubject != "workspace-command" {
			t.Errorf("%s by %s %q", r.Action, r.ActorType, r.ActorSubject)
		}
	}
}

func TestIntegration_R40_UnknownWorkspaceAndServiceLoginAreRefused(t *testing.T) {
	e := newIT(t)
	a := e.signIn(t, "u40")
	for _, verb := range []string{"check", "suspend", "resume"} {
		if out, err := e.operator(t, verb, "0fdd9de0-0000-4000-8000-00000000dead"); !errors.Is(err, errNoWorkspace) || out != "" {
			t.Errorf("%s of an unknown workspace: %v %q", verb, err, out)
		}
		// The service's own login cannot see other workspaces: say so, not "none".
		var out bytes.Buffer
		if err := runWorkspace(context.Background(), e.svc, verb, a.TenantID, &out); !errors.Is(err, errWorkspaceLogin) || out.Len() != 0 {
			t.Errorf("%s as %s: %v %q", verb, os.Getenv("POSTGRES_SERVICE_USER"), err, out.String())
		}
	}
}
