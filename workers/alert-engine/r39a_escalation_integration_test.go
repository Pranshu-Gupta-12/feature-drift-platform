package main

// Task 39A (ADR-0029, migration 0039) on the real database: a warning alert
// becomes critical once, by value or by breaches in a row, with one
// notification intent and one audit record in the same transaction. Skips
// without PostgreSQL.

import (
	"context"
	"errors"
	"testing"
	"time"

	eventsv1 "github.com/feature-drift-platform/workers/alert-engine/gen/eventsv1"
)

func floatp(v float64) *float64 { return &v }
func intp(v int) *int           { return &v }

func kinds(rows []outboxRow) string {
	s := ""
	for _, r := range rows {
		s += r.Kind + " "
	}
	return s
}

func TestIntegration_R39A_EscalatesByValue(t *testing.T) {
	owner := ownerPool(t, sharedDB())
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{threshold: 0.2, critical: floatp(0.4), enabled: true})
	plain := f.addRule(ruleSpec{feature: "income", threshold: 0.2, enabled: true})
	s := newStore(t, nil)
	at := func(i int, v float64) processResult {
		return mustProcess(t, s, f.event(t, t0.Add(time.Duration(i)*windowLen), m{"age", "psi", v}, m{"income", "psi", v}))
	}
	at(0, 0.3)
	if a := alertsOf(t, owner, rule)[0]; a.Status != "new" || a.Severity != "warning" {
		t.Fatalf("first breach: %+v", a)
	}
	// Inside the suppression window: notified at once, suppression restarts.
	if res := at(1, 0.5); res.Escalated != 1 || res.Evidence != 1 {
		t.Fatalf("result %+v", res)
	}
	a := alertsOf(t, owner, rule)[0]
	end := t0.Add(2 * windowLen)
	if a.Status != "escalated" || a.Severity != "critical" || a.Breaches != 2 || a.Value != 0.5 ||
		!a.Until.Equal(end.Add(time.Hour)) || !a.Notified.Equal(end) {
		t.Fatalf("escalated: %+v", a)
	}
	// Once and one way: more critical and then milder breaches are evidence.
	at(2, 0.9)
	at(3, 0.25)
	if a := alertsOf(t, owner, rule)[0]; a.Status != "escalated" || a.Severity != "critical" || a.Breaches != 4 {
		t.Fatalf("after more breaches: %+v", a)
	}
	// The next reminder repeats severity and status.
	at(13, 0.25)
	var mine []outboxRow
	for _, o := range outboxOf(t, owner, f.tenant) {
		if o.Event.GetAlertId() == a.ID {
			mine = append(mine, o)
		}
	}
	if kinds(mine) != "new escalated renotify " {
		t.Fatalf("notifications: %s", kinds(mine))
	}
	if mine[0].Event.GetSeverity() != eventsv1.AlertSeverity_ALERT_SEVERITY_WARNING {
		t.Fatalf("first event: %v", mine[0].Event)
	}
	for _, o := range mine[1:] {
		if o.Event.GetSeverity() != eventsv1.AlertSeverity_ALERT_SEVERITY_CRITICAL || o.Event.GetStatus() != eventsv1.AlertStatus_ALERT_STATUS_ESCALATED {
			t.Fatalf("%s event: %v", o.Kind, o.Event)
		}
	}
	// Audit: one alert.escalated with before and after.
	n := 0
	for _, r := range auditOf(t, owner, f.tenant) {
		if r.Action != "alert.escalated" {
			continue
		}
		n++
		before, _ := r.Payload["before"].(map[string]any)
		after, _ := r.Payload["after"].(map[string]any)
		if r.ResourceID != a.ID || r.ActorSubject != "alert-engine" || before["severity"] != "warning" || before["status"] != "new" ||
			after["severity"] != "critical" || after["status"] != "escalated" {
			t.Fatalf("audit %+v", r)
		}
	}
	if n != 1 {
		t.Fatalf("alert.escalated records: %d", n)
	}
	// A rule without settings stays a warning.
	if p := alertsOf(t, owner, plain)[0]; p.Severity != "warning" || p.Status != "new" {
		t.Fatalf("rule without settings: %+v", p)
	}
}

func TestIntegration_R39A_EscalatesByCountAndAfterAcknowledge(t *testing.T) {
	owner := ownerPool(t, sharedDB())
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{threshold: 0.2, criticalAfter: intp(3), enabled: true})
	s := newStore(t, nil)
	at := func(i int, v float64) processResult {
		return mustProcess(t, s, f.event(t, t0.Add(time.Duration(i)*windowLen), m{"age", "psi", v}))
	}
	at(0, 0.3)
	at(1, 0.3)
	at(2, 0.1) // recovers: the count starts again
	at(3, 0.3)
	at(4, 0.3)
	if a := alertsOf(t, owner, rule)[0]; a.Severity != "warning" {
		t.Fatalf("two in a row: %+v", a)
	}
	if _, err := owner.Exec(context.Background(), `UPDATE alerts SET status = 'acknowledged' WHERE alert_rule_id = $1::uuid`, rule); err != nil {
		t.Fatal(err)
	}
	if res := at(5, 0.3); res.Escalated != 1 {
		t.Fatalf("third in a row: %+v", res)
	}
	if a := alertsOf(t, owner, rule)[0]; a.Severity != "critical" || a.Status != "escalated" {
		t.Fatalf("acknowledged alert: %+v", a)
	}
	// Acknowledged again: quiet, whatever follows.
	if _, err := owner.Exec(context.Background(), `UPDATE alerts SET status = 'acknowledged' WHERE alert_rule_id = $1::uuid`, rule); err != nil {
		t.Fatal(err)
	}
	for i := 6; i < 30; i++ {
		at(i, 0.9)
	}
	if a := alertsOf(t, owner, rule)[0]; a.Status != "acknowledged" || kinds(outboxOf(t, owner, f.tenant)) != "new escalated " {
		t.Fatalf("after the second acknowledge: %+v, %s", a, kinds(outboxOf(t, owner, f.tenant)))
	}
}

func TestIntegration_R39A_NewAlertMayStartCritical(t *testing.T) {
	owner := ownerPool(t, sharedDB())
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{metric: "ks", comparison: "lt", threshold: 0.8, critical: floatp(0.6), enabled: true})
	s := newStore(t, nil)
	mustProcess(t, s, f.event(t, t0, m{"age", "ks", 0.5}))
	a, ob := alertsOf(t, owner, rule)[0], outboxOf(t, owner, f.tenant)
	if a.Severity != "critical" || a.Status != "new" || kinds(ob) != "new " ||
		ob[0].Event.GetSeverity() != eventsv1.AlertSeverity_ALERT_SEVERITY_CRITICAL || ob[0].Event.GetStatus() != eventsv1.AlertStatus_ALERT_STATUS_NEW {
		t.Fatalf("alert %+v, outbox %+v", a, ob)
	}
}

func TestIntegration_R39A_EscalationIsAtomic(t *testing.T) {
	owner := ownerPool(t, sharedDB())
	crash := errors.New("simulated crash")
	for _, stage := range []string{"alert_written", "audit_written", "outbox_written", "before_commit"} {
		t.Run(stage, func(t *testing.T) {
			f := newFixture(t, owner)
			rule := f.addRule(ruleSpec{threshold: 0.2, critical: floatp(0.4), enabled: true})
			s := newStore(t, nil)
			mustProcess(t, s, f.event(t, t0, m{"age", "psi", 0.3}))
			before := alertsOf(t, owner, rule)[0]
			s.failAt = func(st string) error {
				if st == stage {
					return crash
				}
				return nil
			}
			ev := f.event(t, t0.Add(windowLen), m{"age", "psi", 0.5})
			if _, err := s.process(context.Background(), ev); !errors.Is(err, crash) {
				t.Fatalf("err = %v", err)
			}
			if a := alertsOf(t, owner, rule)[0]; a != before || len(outboxOf(t, owner, f.tenant)) != 1 || len(auditOf(t, owner, f.tenant)) != 1 {
				t.Fatal("partial escalation commit")
			}
			s.failAt = nil
			mustProcess(t, s, ev)
			mustProcess(t, s, ev) // redelivered
			if kinds(outboxOf(t, owner, f.tenant)) != "new escalated " || len(auditOf(t, owner, f.tenant)) != 2 {
				t.Fatal("the retry did not escalate exactly once")
			}
		})
	}
}

// E5: a prediction day evaluated again (late labels) counts once.
func TestIntegration_R39A_ConceptDaysInARow(t *testing.T) {
	owner := ownerPool(t, sharedDB())
	ctx := context.Background()
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{feature: "is_fraud", metric: "accuracy", comparison: "lt", threshold: 0.8, criticalAfter: intp(2), enabled: true})
	st := newStore(t, nil)
	st.conceptWindow = 7 * 24 * time.Hour
	l := &conceptLoop{db: st, log: newTestLogger(&logBuffer{}), lookback: 30, batch: 100, now: time.Now}
	day := func(ago int, accuracy string) {
		t.Helper()
		if _, err := owner.Exec(ctx, `SELECT concept_enqueue($1::uuid, $2::uuid, 'is_fraud', $3::date, $4::jsonb)`, f.tenant, f.version,
			time.Now().UTC().AddDate(0, 0, -ago).Format("2006-01-02"), `{"accuracy":`+accuracy+`}`); err != nil {
			t.Fatal(err)
		}
		for {
			n, err := l.once(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if n == 0 {
				return
			}
		}
	}
	day(4, "0.7")
	day(4, "0.69")
	day(4, "0.68")
	if a := alertsOf(t, owner, rule)[0]; a.Severity != "warning" || a.Breaches != 3 {
		t.Fatalf("one day evaluated three times: %+v", a)
	}
	day(3, "0.7")
	if a := alertsOf(t, owner, rule)[0]; a.Severity != "critical" || a.Status != "escalated" {
		t.Fatalf("second day in a row: %+v", a)
	}
}
