package main

// Task 31 (ADR-0021, migration 0032): the alert engine's login,
// fddp_alert_engine, has no table or sequence privilege; it calls one
// definer function per step, each taking the tenant from the stored rule or
// alert. These tests run only as that login (the acceptance harness sets
// POSTGRES_USER=fddp_alert_engine for this module); as any other login they
// skip.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func requireEngineLogin(t *testing.T) {
	t.Helper()
	if u, _ := appCreds(); u != "fddp_alert_engine" {
		t.Skipf("skipping: POSTGRES_USER is %q, not fddp_alert_engine", u)
	}
}

// T31: no direct read or write, whatever app.tenant_id says.
func TestR31_EngineLoginHasNoTableAccess(t *testing.T) {
	requireEngineLogin(t)
	owner := ownerPool(t, sharedDB())
	app := appPool(t, sharedDB())
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	ctx := context.Background()
	for name, sql := range map[string]string{
		"reads rules":        `SELECT count(*) FROM alert_rules`,
		"reads versions":     `SELECT count(*) FROM model_versions`,
		"reads alerts":       `SELECT count(*) FROM alerts`,
		"reads state":        `SELECT count(*) FROM alert_rule_evaluations`,
		"reads quarantine":   `SELECT topic FROM alert_engine_quarantine`,
		"locks rules":        `SELECT id FROM alert_rules FOR NO KEY UPDATE`,
		"inserts alert":      `INSERT INTO alerts (alert_rule_id, tenant_id, severity, status) VALUES ('` + rule + `', '` + f.tenant + `', 'warning', 'new')`,
		"inserts state":      `INSERT INTO alert_rule_evaluations (alert_rule_id, tenant_id, last_window_start, last_value, last_breached) VALUES ('` + rule + `', '` + f.tenant + `', now(), 0.1, false)`,
		"inserts outbox":     `INSERT INTO alert_event_outbox (event_id, tenant_id, alert_id, kind, payload) VALUES (gen_random_uuid(), '` + f.tenant + `', gen_random_uuid(), 'new', '\x0a'::bytea)`,
		"inserts audit":      `INSERT INTO audit_outbox (event_id, tenant_id, action, resource_type, resource_id, actor_subject, actor_type, summary, payload, payload_sha256) VALUES (gen_random_uuid(), '` + f.tenant + `', 'alert.created', 'alert', 'x', 'alert-engine', 'system', 'x', '{}', repeat('a', 64))`,
		"inserts quarantine": `INSERT INTO alert_engine_quarantine (topic, kafka_partition, kafka_offset, reason, record_value, record_sha256) VALUES ('t', 0, 1, 'r', '\x01'::bytea, repeat('a', 64))`,
		"uses a sequence":    `SELECT nextval('alert_event_outbox_seq_seq')`,
	} {
		if err := tenantExec(ctx, app, f.tenant, sql); pgCode(err) != "42501" {
			t.Fatalf("%s: err = %v, want 42501", name, err)
		}
	}
}

// T31: the tenant always comes from the stored rule or alert; an event
// tenant that does not own a rule matches nothing; the engine's audit
// function accepts only the engine's records about the tenant's alerts.
func TestR31_FunctionsTakeTenantFromStoredRows(t *testing.T) {
	requireEngineLogin(t)
	owner := ownerPool(t, sharedDB())
	app := appPool(t, sharedDB())
	a, b := newFixture(t, owner), newFixture(t, owner)
	ruleB := b.addRule(ruleSpec{threshold: 0.2, enabled: true})
	ctx := context.Background()

	// Rules: b's version asked for with a's tenant matches nothing.
	var n int
	if err := app.QueryRow(ctx, `SELECT count(*) FROM alert_engine_rules($1::uuid, $2::uuid, ARRAY['age'], ARRAY['psi'])`,
		b.version, a.tenant).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rules of b's version under a's tenant: %d (err %v), want 0", n, err)
	}
	if err := app.QueryRow(ctx, `SELECT count(*) FROM alert_engine_rules($1::uuid, $2::uuid, ARRAY['age'], ARRAY['psi'])`,
		b.version, b.tenant).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rules of b's version under b's tenant: %d (err %v), want 1", n, err)
	}

	// A new alert, its state and its outbox row carry the rule's tenant,
	// even with app.tenant_id set to a.
	tx, err := app.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL app.tenant_id = '"+a.tenant+"'"); err != nil {
		t.Fatal(err)
	}
	var alertID string
	if err := tx.QueryRow(ctx, `SELECT alert_engine_alert_new($1::uuid, now(), now(), 0.3, now() + interval '1 hour')`, ruleB).Scan(&alertID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT alert_engine_state_upsert($1::uuid, now(), 0.3, true, 1, false)`, ruleB); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT alert_engine_outbox_add(gen_random_uuid(), $1::uuid, 'new', '\x0a'::bytea)`, alertID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var alertT, stateT, outboxT string
	if err := owner.QueryRow(ctx, `SELECT (SELECT tenant_id::text FROM alerts WHERE id = $1::uuid),
		(SELECT tenant_id::text FROM alert_rule_evaluations WHERE alert_rule_id = $2::uuid),
		(SELECT tenant_id::text FROM alert_event_outbox WHERE alert_id = $1::uuid)`, alertID, ruleB).Scan(&alertT, &stateT, &outboxT); err != nil {
		t.Fatal(err)
	}
	if alertT != b.tenant || stateT != b.tenant || outboxT != b.tenant {
		t.Fatalf("tenants alert=%s state=%s outbox=%s, want all %s", alertT, stateT, outboxT, b.tenant)
	}

	// Audit: only the engine's two actions, about the tenant's alert, with
	// a digest that matches the payload.
	payload := []byte(`{"id":"` + alertID + `"}`)
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	audit := `SELECT alert_engine_audit_add(gen_random_uuid(), $1::uuid, $2, $3::uuid, 'Alert raised by the alert engine', $4, $5, '')`
	for name, c := range map[string]struct {
		tenant, action, digest string
	}{
		"another tenant's alert":  {a.tenant, "alert.created", digest},
		"not the engine's action": {b.tenant, "alert_rule.deleted", digest},
		"digest mismatch":         {b.tenant, "alert.created", hex.EncodeToString(make([]byte, 32))},
	} {
		if err := tenantExec(ctx, app, "", audit, c.tenant, c.action, alertID, payload, c.digest); pgCode(err) != "42501" {
			t.Fatalf("%s: err = %v, want 42501", name, err)
		}
	}
	if err := tenantExec(ctx, app, "", audit, b.tenant, "alert.created", alertID, payload, digest); err != nil {
		t.Fatalf("the engine's own record: %v", err)
	}
	var actor, actorType, tenant string
	if err := owner.QueryRow(ctx, `SELECT actor_subject, actor_type, tenant_id::text FROM audit_outbox
		WHERE resource_type = 'alert' AND resource_id = $1`, alertID).Scan(&actor, &actorType, &tenant); err != nil {
		t.Fatal(err)
	}
	if actor != "alert-engine" || actorType != "system" || tenant != b.tenant {
		t.Fatalf("audit row actor=%s/%s tenant=%s", actor, actorType, tenant)
	}

	// Evidence and reminders only on an open alert.
	if _, err := owner.Exec(ctx, `UPDATE alerts SET status = 'resolved', resolved_at = now() WHERE id = $1::uuid`, alertID); err != nil {
		t.Fatal(err)
	}
	for name, sql := range map[string]string{
		"evidence": `SELECT alert_engine_alert_evidence($1::uuid, now(), now(), 0.3, false)`,
		"reminder": `SELECT alert_engine_alert_reminder($1::uuid, now(), now(), 0.3, now(), true)`,
	} {
		if err := tenantExec(ctx, app, "", sql, alertID); pgCode(err) != "42501" {
			t.Fatalf("%s on a resolved alert: err = %v, want 42501", name, err)
		}
	}
}
