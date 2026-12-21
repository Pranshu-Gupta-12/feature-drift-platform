package main

// Compliance-audit behavior through the evaluator loop (ADR-0008 D12):
// an audit database failure is retried with the offset uncommitted and
// never quarantined (AE-73, AE-64); an audit rejection rolls the event back
// and quarantines it as "audit_rejected" with no alert (AE-74). kfake is
// NOT a real broker.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/feature-drift-platform/packages/audit"
)

// flakyWriter fails the first n Record calls with err, then delegates to
// the real recorder.
type flakyWriter struct {
	n     atomic.Int64
	err   error
	calls atomic.Int64
	real  audit.Writer
}

func (w *flakyWriter) Record(ctx context.Context, tx pgx.Tx, p audit.Principal, e audit.Event) (string, error) {
	w.calls.Add(1)
	if w.n.Add(-1) >= 0 {
		return "", w.err
	}
	return w.real.Record(ctx, tx, p, e)
}

func TestAudit_DatabaseFailureRetriedNotQuarantined(t *testing.T) {
	k := newKafka(t)
	owner := ownerPool(t, sharedDB())
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	k.produce(t, f.tenant, f.version, spec(f, t0, m{"age", "psi", 0.3}).bytes(t))
	w := &flakyWriter{err: fmt.Errorf("%w: connection reset by peer", audit.ErrWrite), real: newEngineAudit()}
	w.n.Store(1 << 40)
	r1 := k.startEvaluator(t, newStore(t, w), nil)
	waitFor(t, "audit write retried", func() bool { return w.calls.Load() >= 3 })
	if len(k.committed(t)) != 0 || len(alertsOf(t, owner, rule)) != 0 || len(quarantineRows(t, f.tenant)) != 0 {
		t.Fatal("audit database failure committed, applied or quarantined the event")
	}
	_ = r1.stop(t)
	w2 := &flakyWriter{err: fmt.Errorf("%w: connection reset by peer", audit.ErrWrite), real: newEngineAudit()}
	w2.n.Store(2)
	r2 := k.startEvaluator(t, newStore(t, w2), nil)
	waitFor(t, "committed after recovery", func() bool { return k.allCommitted(t) })
	_ = r2.stop(t)
	if len(alertsOf(t, owner, rule)) != 1 || len(auditOf(t, owner, f.tenant)) != 1 || len(outboxOf(t, owner, f.tenant)) != 1 {
		t.Fatal("not applied exactly once after the audit store recovered")
	}
	if !strings.Contains(r2.logs.String(), `"stage":"evaluate"`) || strings.Contains(r2.logs.String(), "record_quarantined") {
		t.Fatal("audit write failure must be logged as transient, never quarantined")
	}
}

func TestAudit_RejectionQuarantinesWithoutAlert(t *testing.T) {
	k := newKafka(t)
	owner := ownerPool(t, sharedDB())
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	k.produce(t, f.tenant, f.version, spec(f, t0, m{"age", "psi", 0.3}).bytes(t))
	r := k.startEvaluator(t, newStore(t, failingWriter{fmt.Errorf("%w: field not allowlisted", audit.ErrInvalidEvent)}), nil)
	waitFor(t, "quarantined and committed", func() bool { return k.allCommitted(t) })
	_ = r.stop(t)
	if q := quarantineRows(t, f.tenant); len(q) != 1 || q[0] != "audit_rejected" {
		t.Fatalf("quarantine = %v", q)
	}
	if len(alertsOf(t, owner, rule)) != 0 || stateOf(t, owner, rule) != nil || len(outboxOf(t, owner, f.tenant)) != 0 {
		t.Fatal("an alert exists without its audit record")
	}
}

// AE-73 with a real database fault in the audit insert: the outbox insert
// is made to fail inside PostgreSQL (a CHECK that rejects every row, on a
// scratch database). The whole event rolls back, and because audit.ErrWrite
// carries no SQLSTATE (G3) the failure is classified retryable — never
// quarantined; once the fault is removed the event applies exactly once.
func TestAudit_RealDatabaseFaultInAuditInsert(t *testing.T) {
	db, _ := scratchDB(t)
	applyMigrations(t, db, "")
	owner := ownerPool(t, db)
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	ctx := context.Background()
	if _, err := owner.Exec(ctx, `ALTER TABLE audit_outbox ADD CONSTRAINT ae_test_reject_all CHECK (false) NOT VALID`); err != nil {
		t.Fatal(err)
	}
	s := &store{pool: appPool(t, db), audit: newEngineAudit(), timeout: 10 * time.Second, defaultWindow: time.Hour}
	ev := f.event(t, t0, m{"age", "psi", 0.3})
	_, err := s.process(ctx, ev)
	if !errors.Is(err, audit.ErrWrite) {
		t.Fatalf("err = %v, want audit.ErrWrite", err)
	}
	if retry, _ := classify(err); !retry {
		t.Fatal("audit database failure classified permanent")
	}
	if len(alertsOf(t, owner, rule)) != 0 || stateOf(t, owner, rule) != nil || len(outboxOf(t, owner, f.tenant)) != 0 {
		t.Fatal("alert committed without its audit record")
	}
	if _, err := owner.Exec(ctx, `ALTER TABLE audit_outbox DROP CONSTRAINT ae_test_reject_all`); err != nil {
		t.Fatal(err)
	}
	mustProcess(t, s, ev)
	mustProcess(t, s, ev)
	if len(alertsOf(t, owner, rule)) != 1 || len(auditOf(t, owner, f.tenant)) != 1 || len(outboxOf(t, owner, f.tenant)) != 1 {
		t.Fatal("not applied exactly once after the fault was removed")
	}
}
