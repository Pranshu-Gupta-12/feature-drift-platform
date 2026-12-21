package main

// Task 29 (ADR-0019): queued concept target-days evaluated on the real
// database by the engine's login: a breach of accuracy and of the CUSUM each
// raise one alert with its audit record and outbox row; a revised older day
// adds evidence only and never moves the alert's window back; the same
// values queued again are not new; a day outside the revision window is not
// evaluated. Skips without PostgreSQL or migration 0030.

import (
	"context"
	"testing"
	"time"
)

func TestIntegration_ConceptQueueAlerts(t *testing.T) {
	owner := ownerPool(t, sharedDB())
	ctx := context.Background()
	var ready bool
	if err := owner.QueryRow(ctx, `SELECT to_regclass('public.concept_evaluation_queue') IS NOT NULL`).Scan(&ready); err != nil || !ready {
		t.Skip("skipping: migration 0030 not applied")
	}
	f := newFixture(t, owner)
	acc := f.addRule(ruleSpec{feature: "is_fraud", metric: "accuracy", comparison: "lt", threshold: 0.8, window: strp("7d"), enabled: true})
	cus := f.addRule(ruleSpec{feature: "is_fraud", metric: "cusum_accuracy", comparison: "gte", threshold: 5, enabled: true})
	today := time.Now().UTC().Truncate(24 * time.Hour)
	enqueue := func(day time.Time, metrics string) bool {
		t.Helper()
		var isNew bool
		if err := owner.QueryRow(ctx, `SELECT concept_enqueue($1::uuid, $2::uuid, 'is_fraud', $3::date, $4::jsonb)`,
			f.tenant, f.version, day.Format("2006-01-02"), metrics).Scan(&isNew); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
		return isNew
	}
	st := newStore(t, newEngineAudit())
	st.conceptWindow = 7 * 24 * time.Hour
	l := &conceptLoop{db: st, log: newTestLogger(&logBuffer{}), lookback: 30, batch: 100, now: time.Now}
	drain := func() {
		t.Helper()
		for i := 0; i < 20; i++ {
			n, err := l.once(ctx)
			if err != nil {
				t.Fatalf("once: %v", err)
			}
			if n == 0 {
				return
			}
		}
	}
	count := func(sql string, args ...any) int {
		t.Helper()
		var n int
		if err := owner.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	if !enqueue(today.AddDate(0, 0, -1), `{"accuracy":0.5,"label_count":40,"cusum_accuracy":6.2}`) {
		t.Fatal("first enqueue not new")
	}
	drain()
	if n := count(`SELECT count(*) FROM alerts WHERE alert_rule_id IN ($1, $2) AND status = 'new'`, acc, cus); n != 2 {
		t.Fatalf("open alerts: %d, want 2", n)
	}
	if n := count(`SELECT count(*) FROM audit_outbox WHERE tenant_id = $1 AND action = 'alert.created'`, f.tenant); n != 2 {
		t.Fatalf("alert.created audit rows: %d", n)
	}
	if n := count(`SELECT count(*) FROM alert_event_outbox WHERE tenant_id = $1`, f.tenant); n != 2 {
		t.Fatalf("outbox rows: %d", n)
	}
	// the same values again: not new, nothing changes
	if enqueue(today.AddDate(0, 0, -1), `{"accuracy":0.5,"label_count":40,"cusum_accuracy":6.2}`) {
		t.Fatal("a repeated enqueue was new")
	}
	// a revised older day: evidence only, the window does not move back
	enqueue(today.AddDate(0, 0, -3), `{"accuracy":0.4,"label_count":45}`)
	drain()
	var breaches int
	var last time.Time
	if err := owner.QueryRow(ctx, `SELECT breach_count, last_window_start FROM alerts WHERE alert_rule_id = $1 AND status = 'new'`, acc).Scan(&breaches, &last); err != nil {
		t.Fatal(err)
	}
	if breaches != 2 || !last.UTC().Equal(today.AddDate(0, 0, -1)) {
		t.Fatalf("after the revision: breaches %d, last window %s", breaches, last)
	}
	if n := count(`SELECT count(*) FROM alert_event_outbox WHERE tenant_id = $1`, f.tenant); n != 2 {
		t.Fatalf("a revision notified: %d outbox rows", n)
	}
	// outside the revision window: finished, not evaluated
	enqueue(today.AddDate(0, 0, -40), `{"accuracy":0.1}`)
	drain()
	if n := count(`SELECT count(*) FROM concept_evaluation_queue WHERE tenant_id = $1 AND error_code = 'outside_revision_window'`, f.tenant); n != 1 {
		t.Fatalf("old day: %d", n)
	}
	if n := count(`SELECT count(*) FROM concept_evaluation_queue WHERE tenant_id = $1 AND processed_at IS NULL`, f.tenant); n != 0 {
		t.Fatalf("unprocessed rows left: %d", n)
	}
}
