package main

// Task 33 (ADR-0023): the alerts inbox on the real database (migration
// 0033), as the service's own login, through the real OIDC middleware and
// RBAC. Skips without a database, like every integration test here.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/feature-drift-platform/packages/audit/audittest"
)

// seedAlert inserts, as the table owner, an open alert of rule with 0019
// evidence, as the alert engine would have written it.
func (e *itEnv) seedOpenAlert(t *testing.T, tenant, rule string, at time.Time) string {
	t.Helper()
	var id string
	if err := e.owner.QueryRow(context.Background(), `INSERT INTO alerts (alert_rule_id, tenant_id, triggered_at, severity, status,
		first_window_start, last_window_start, last_seen_at, last_observed_value, breach_count, threshold_at_trigger, comparison_at_trigger)
		VALUES ($1::uuid, $2::uuid, $3, 'warning', 'new', $3, $3, $3, 0.42, 3, 0.25, 'gte') RETURNING id::text`, rule, tenant, at).Scan(&id); err != nil {
		t.Fatalf("seed alert: %v", err)
	}
	return id
}

func TestIntegration_R33_AlertsInbox(t *testing.T) {
	e := newIT(t)
	a, b := seed(t, e.pool), seed(t, e.pool)
	tokA := e.iss.token(t, a.tenant, "ml_engineer")
	tokB := e.iss.token(t, b.tenant, "owner")
	rule := map[string]interface{}{"feature_name": "age", "metric_type": "psi", "threshold": 0.25, "comparison": "gte"}
	ruleA := e.create(t, a, tokA, rule)
	ruleB := e.create(t, b, tokB, rule)
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	alertA := e.seedOpenAlert(t, a.tenant, ruleA.ID, at)
	alertB := e.seedOpenAlert(t, b.tenant, ruleB.ID, at)

	// List: tenant A sees exactly its alert, with its rule's context.
	r := e.do(t, http.MethodGet, "/v1/alerts?"+url.Values{"model_version_id": {a.version}}.Encode(), tokA, nil)
	l := AlertList{}
	_ = json.Unmarshal([]byte(r.body), &l)
	if r.code != http.StatusOK || len(l.Alerts) != 1 {
		t.Fatalf("list A: %d %s", r.code, r.body)
	}
	got := l.Alerts[0]
	if got.ID != alertA || got.AlertRuleID != ruleA.ID || got.ModelID != a.model || got.ModelVersionID != a.version ||
		got.FeatureName != "age" || got.MetricType != "psi" || got.Status != "new" || got.BreachCount != 3 ||
		got.LastObservedValue == nil || *got.LastObservedValue != 0.42 || got.ThresholdAtTrigger == nil || *got.ThresholdAtTrigger != 0.25 ||
		got.ComparisonAtTrigger == nil || *got.ComparisonAtTrigger != "gte" || !got.TriggeredAt.Equal(at) {
		t.Fatalf("alert A: %+v", got)
	}
	r = e.do(t, http.MethodGet, "/v1/alerts?limit=100", tokA, nil)
	if strings.Contains(r.body, alertB) {
		t.Fatal("tenant A's list contains tenant B's alert")
	}

	// Another tenant's alert is a 404, the same as a missing one; nothing changes.
	r1 := e.do(t, http.MethodPatch, "/v1/alerts/"+alertA, tokB, map[string]string{"status": "resolved"})
	r2 := e.do(t, http.MethodPatch, "/v1/alerts/"+newUUID(t), tokB, map[string]string{"status": "resolved"})
	if r1.code != http.StatusNotFound || r2.code != http.StatusNotFound || r1.body != r2.body {
		t.Fatalf("cross-tenant update: %d %s / %d %s", r1.code, r1.body, r2.code, r2.body)
	}

	// The service login with a caller-set app.tenant_id and no assertion
	// sees nothing; it cannot insert alerts or change another column.
	svc := servicePool(t)
	ctx := context.Background()
	tx, err := svc.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "SET LOCAL app.tenant_id = '"+a.tenant+"'"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM alerts WHERE id = $1::uuid`, alertA).Scan(&n); err != nil || n != 0 {
		t.Fatalf("app.tenant_id without an assertion: %d rows (%v), want 0", n, err)
	}
	_ = tx.Rollback(ctx)
	for _, stmt := range []string{
		`INSERT INTO alerts (alert_rule_id, tenant_id, severity, status) VALUES ('` + ruleA.ID + `', '` + a.tenant + `', 'warning', 'new')`,
		`UPDATE alerts SET severity = 'critical' WHERE id = '` + alertA + `'`,
		`DELETE FROM alerts WHERE id = '` + alertA + `'`,
	} {
		_, err := svc.Exec(ctx, stmt)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			t.Fatalf("%s: %v, want 42501", strings.SplitN(stmt, " ", 3)[0], err)
		}
	}

	// Acknowledge, again (no change), resolve; then 409.
	path := "/v1/alerts/" + alertA
	for i, want := range []string{"acknowledged", "acknowledged", "resolved"} {
		r := e.do(t, http.MethodPatch, path, tokA, map[string]string{"status": want})
		if r.code != http.StatusOK || !strings.Contains(r.body, `"status":"`+want+`"`) {
			t.Fatalf("step %d %s: %d %s", i, want, r.code, r.body)
		}
	}
	if r := e.do(t, http.MethodPatch, path, tokA, map[string]string{"status": "acknowledged"}); r.code != http.StatusConflict {
		t.Fatalf("after resolve: %d %s", r.code, r.body)
	}
	var status string
	var resolvedAt *time.Time
	if err := e.owner.QueryRow(ctx, `SELECT status, resolved_at FROM alerts WHERE id = $1::uuid`, alertA).Scan(&status, &resolvedAt); err != nil ||
		status != "resolved" || resolvedAt == nil {
		t.Fatalf("stored: %s %v (%v)", status, resolvedAt, err)
	}

	// Exactly two audit records, the user as actor.
	rows, err := audittest.OutboxForResource(ctx, e.owner, a.tenant, "alert", alertA)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Action != "alert.acknowledged" || rows[1].Action != "alert.resolved" {
		t.Fatalf("audit rows: %+v", rows)
	}
	for _, o := range rows {
		if o.ActorType == "system" || o.ActorSubject == "" || o.ActorSubject == "alert-engine" {
			t.Fatalf("audit actor: %+v", o)
		}
	}

	// The alert engine's evidence function refuses the resolved alert, and
	// the rule can open a new alert.
	_, err = e.pool.Exec(ctx, `SELECT alert_engine_alert_evidence($1::uuid, now() - interval '5 minutes', now(), 0.5, false)`, alertA)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("evidence on a resolved alert: %v, want 42501", err)
	}
	var next string
	if err := e.pool.QueryRow(ctx, `SELECT alert_engine_alert_new($1::uuid, now() - interval '5 minutes', now(), 0.5, now() + interval '1 hour')`,
		ruleA.ID).Scan(&next); err != nil || next == "" || next == alertA {
		t.Fatalf("a new alert after resolve: %q (%v)", next, err)
	}
	r = e.do(t, http.MethodGet, "/v1/alerts?status=new&model_version_id="+a.version, tokA, nil)
	if !strings.Contains(r.body, next) || strings.Contains(r.body, alertA) {
		t.Fatalf("open alerts after resolve: %s", r.body)
	}
}
