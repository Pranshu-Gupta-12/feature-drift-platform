package main

// PostgreSQL side of the Alert Engine (ADR-0008 D4, D5, D8, D10–D12, D15).
//
// One measurement event is ONE transaction as fddp_alert_engine:
//
//	BEGIN
//	alert_engine_rules: matching enabled rules ... ORDER BY id FOR NO KEY UPDATE OF r
//	alert_engine_critical_settings: their escalation settings (Task 39A)
//	alert_engine_states: their evaluation state (watermarks)
//	per rule, in id order:
//	  stale (window_start <= watermark) → nothing
//	  otherwise evaluate; on breach lock the open alert (FOR UPDATE) and
//	  insert or update it; on a new alert, escalation or reminder write the audit
//	  record (alert_engine_audit_add, same transaction) and the alert-event
//	  outbox row; upsert the evaluation state
//	COMMIT
//
// Any failure rolls everything back: there is no alert, reminder or
// notification without its audit record and evaluation state, and no audit
// record without the change. The Kafka offset is committed only after
// COMMIT (consumer.go), so a crash before COMMIT redelivers the event and a
// crash after COMMIT redelivers an event the watermark turns into a no-op.
// Delivery is at-least-once with idempotent persistence, not exactly-once.
//
// Task 31 (ADR-0021, migration 0032): fddp_alert_engine has no table
// privilege. Every step is a SECURITY DEFINER function that takes the tenant
// from the stored rule or alert; this code no longer sets app.tenant_id. An
// alert, its state, notification intent and audit record therefore always
// carry their rule's tenant. The event's tenant only selects the rules (a
// tenant that does not own the version's rules matches none).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/feature-drift-platform/packages/audit"

	eventsv1 "github.com/feature-drift-platform/workers/alert-engine/gen/eventsv1"
)

const (
	severityWarning  = "warning"
	severityCritical = "critical"
	statusNew        = "new"
	statusEscalated  = "escalated"
	kindNew          = "new"
	kindRenotify     = "renotify"
	kindEscalated    = "escalated"
)

// processResult counts the per-rule outcomes of one event.
type processResult struct {
	Rules, Stale, NoBreach, NewAlerts, Evidence, Reminders, Escalated int
}

type store struct {
	pool          *pgxpool.Pool
	audit         audit.Writer
	timeout       time.Duration
	defaultWindow time.Duration
	// conceptWindow: suppression of concept rules without their own (Task 29).
	conceptWindow time.Duration

	// failAt, when set (tests only), is called at named points inside the
	// transaction; a non-nil error aborts it exactly as a crash would.
	failAt func(stage string) error
}

func (s *store) hook(stage string) error {
	if s.failAt == nil {
		return nil
	}
	return s.failAt(stage)
}

type rule struct {
	ID, Feature, Metric, Comparison, ModelID string
	Threshold                                float64
	Window                                   *string
	Critical                                 criticalSettings
}

// Each step is one definer function of migration 0032 (Task 31, A1) or 0039
// (Task 39A).
const rulesQuery = `
SELECT id, feature_name, metric_type, threshold, comparison, suppression_window, model_id
  FROM alert_engine_rules($1::uuid, $2::uuid, $3::text[], $4::text[])`

const stateQuery = `
SELECT alert_rule_id, last_window_start, consecutive_breaches FROM alert_engine_states($1::uuid[])`

const criticalQuery = `
SELECT alert_rule_id, critical_threshold, critical_after FROM alert_engine_critical_settings($1::uuid[])`

const openAlertQuery = `
SELECT id, status, severity, suppressed_until, last_notified_at, breach_count FROM alert_engine_open_alert($1::uuid)`

// Threshold and comparison at trigger are the locked rule's (the function
// reads them from the same row this transaction loaded).
const insertAlert = `SELECT alert_engine_alert_new($1::uuid, $2, $3, $4, $5)`

const insertCriticalAlert = `SELECT alert_engine_alert_new_critical($1::uuid, $2, $3, $4, $5)`

const updateEscalated = `SELECT alert_engine_alert_escalate($1::uuid, $2, $3, $4, $5, $6)`

const updateEvidence = `SELECT alert_engine_alert_evidence($1::uuid, $2, $3, $4, false)`

const updateReminder = `SELECT alert_engine_alert_reminder($1::uuid, $2, $3, $4, $5, false)`

// Task 29: a concept day may be older than the alert's latest evidence or the
// rule's watermark (a revised day, M4); the window columns never move back.
const updateEvidenceConcept = `SELECT alert_engine_alert_evidence($1::uuid, $2, $3, $4, true)`

const updateReminderConcept = `SELECT alert_engine_alert_reminder($1::uuid, $2, $3, $4, $5, true)`

const upsertStateConcept = `SELECT alert_engine_state_upsert($1::uuid, $2, $3, $4, $5, true)`

const upsertState = `SELECT alert_engine_state_upsert($1::uuid, $2, $3, $4, $5, false)`

const insertOutbox = `SELECT alert_engine_outbox_add($1::uuid, $2::uuid, $3, $4)`

// alertEventID is the deterministic id of one notification: the new-alert
// event, the escalation and each reminder interval (identified by its window) differ; a
// retry of the same one reproduces the same id.
func alertEventID(alertID, kind string, windowStart time.Time) string {
	return uuidV5(alertEventNamespace, "alert-event|"+strings.ToLower(alertID)+"|"+kind+"|"+windowStart.UTC().Format(time.RFC3339))
}

func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// process evaluates one validated event in one transaction.
func (s *store) process(ctx context.Context, ev *measurementEvent) (processResult, error) {
	var res processResult
	if !isUUID(ev.TenantID) {
		return res, invalid("tenant_id is not a UUID")
	}
	features, metrics := ev.matchable()
	if len(features) == 0 {
		return res, nil
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return res, fmt.Errorf("alert-engine: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	rows, err := tx.Query(ctx, rulesQuery, ev.ModelVersionID, ev.TenantID, features, metrics)
	if err != nil {
		return res, fmt.Errorf("alert-engine: load rules: %w", err)
	}
	var rules []rule
	for rows.Next() {
		var r rule
		if err := rows.Scan(&r.ID, &r.Feature, &r.Metric, &r.Threshold, &r.Comparison, &r.Window, &r.ModelID); err != nil {
			rows.Close()
			return res, fmt.Errorf("alert-engine: load rules: %w", err)
		}
		rules = append(rules, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, fmt.Errorf("alert-engine: load rules: %w", err)
	}
	res.Rules = len(rules)
	if len(rules) == 0 {
		return res, tx.Commit(ctx)
	}
	if err := s.hook("rules_locked"); err != nil {
		return res, err
	}

	ids := make([]string, len(rules))
	for i, r := range rules {
		ids[i] = r.ID
	}
	if err := loadCritical(ctx, tx, ids, rules); err != nil {
		return res, err
	}
	states := map[string]*evalState{}
	srows, err := tx.Query(ctx, stateQuery, ids)
	if err != nil {
		return res, fmt.Errorf("alert-engine: load state: %w", err)
	}
	for srows.Next() {
		var id string
		st := &evalState{}
		if err := srows.Scan(&id, &st.LastWindowStart, &st.ConsecutiveBreaches); err != nil {
			srows.Close()
			return res, fmt.Errorf("alert-engine: load state: %w", err)
		}
		states[id] = st
	}
	srows.Close()
	if err := srows.Err(); err != nil {
		return res, fmt.Errorf("alert-engine: load state: %w", err)
	}

	actx := audit.WithTraceID(ctx, ev.TraceID)
	principal := audit.NewSystemPrincipal(ev.TenantID, auditSubject)
	for _, r := range rules {
		m := ev.Measurements[measurementKey{feature: r.Feature, metric: r.Metric}]
		state := states[r.ID]
		if !ev.Concept && state != nil && !ev.WindowStart.After(state.LastWindowStart) {
			res.Stale++
			continue
		}
		// Task 29 (M4): a concept day is evaluated whatever the watermark.
		decideState := state
		if ev.Concept {
			decideState = nil
		}
		breached := breaches(r.Comparison, m.Value, r.Threshold)
		var open *openAlert
		if breached {
			open, err = lockOpenAlert(ctx, tx, r.ID)
			if err != nil {
				return res, err
			}
		}
		consecutive := nextConsecutive(state, breached)
		w := ruleWindow(r.Window, s.defaultWindow)
		if ev.Concept {
			consecutive = nextConsecutiveDay(state, ev.WindowStart, breached)
			w = conceptRuleWindow(r.Window, s.conceptWindow)
		}
		critical := breached && criticalBreach(r.Critical, r.Comparison, m.Value, consecutive)
		switch out := escalate(decide(decideState, open, ev.WindowStart, ev.WindowEnd, breached), open, critical); out {
		case outcomeNoBreach:
			res.NoBreach++
		case outcomeNewAlert:
			if err := s.newAlert(actx, tx, principal, ev, r, m, critical, consecutive, w); err != nil {
				return res, err
			}
			res.NewAlerts++
		case outcomeEvidence:
			q := updateEvidence
			if ev.Concept {
				q = updateEvidenceConcept
			}
			if _, err := tx.Exec(ctx, q, open.ID, ev.WindowStart, ev.WindowEnd, m.Value); err != nil {
				return res, fmt.Errorf("alert-engine: update alert evidence: %w", err)
			}
			res.Evidence++
		case outcomeReminder:
			if err := s.reminder(actx, tx, principal, ev, r, m, open, consecutive, w); err != nil {
				return res, err
			}
			res.Reminders++
		case outcomeEscalated:
			if err := s.escalated(actx, tx, principal, ev, r, m, open, consecutive, w); err != nil {
				return res, err
			}
			res.Escalated++
		default:
			return res, fmt.Errorf("alert-engine: unexpected outcome %s", out)
		}
		uq := upsertState
		if ev.Concept {
			uq = upsertStateConcept
		}
		if _, err := tx.Exec(ctx, uq, r.ID, ev.WindowStart, m.Value, breached, consecutive); err != nil {
			return res, fmt.Errorf("alert-engine: upsert evaluation state: %w", err)
		}
	}
	if err := s.hook("before_commit"); err != nil {
		return res, err
	}
	if err := tx.Commit(ctx); err != nil {
		return res, fmt.Errorf("alert-engine: commit: %w", err)
	}
	return res, nil
}

// loadCritical sets the escalation settings of the locked rules (Task 39A).
func loadCritical(ctx context.Context, tx pgx.Tx, ids []string, rules []rule) error {
	settings := map[string]criticalSettings{}
	rows, err := tx.Query(ctx, criticalQuery, ids)
	if err != nil {
		return fmt.Errorf("alert-engine: load critical settings: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var c criticalSettings
		if err := rows.Scan(&id, &c.Threshold, &c.After); err != nil {
			return fmt.Errorf("alert-engine: load critical settings: %w", err)
		}
		settings[id] = c
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("alert-engine: load critical settings: %w", err)
	}
	for i := range rules {
		rules[i].Critical = settings[rules[i].ID]
	}
	return nil
}

func lockOpenAlert(ctx context.Context, tx pgx.Tx, ruleID string) (*openAlert, error) {
	var a openAlert
	var suppressed, notified *time.Time
	err := tx.QueryRow(ctx, openAlertQuery, ruleID).Scan(&a.ID, &a.Status, &a.Severity, &suppressed, &notified, &a.BreachCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("alert-engine: lock open alert: %w", err)
	}
	if suppressed != nil {
		a.SuppressedUntil = suppressed.UTC()
	}
	if notified != nil {
		a.LastNotifiedAt = notified.UTC()
	}
	return &a, nil
}

func (s *store) newAlert(ctx context.Context, tx pgx.Tx, p audit.Principal, ev *measurementEvent, r rule, m measurement, critical bool, consecutive int, w time.Duration) error {
	until := ev.WindowEnd.Add(w)
	insert, severity := insertAlert, severityWarning
	if critical {
		insert, severity = insertCriticalAlert, severityCritical
	}
	var alertID string
	if err := tx.QueryRow(ctx, insert, r.ID, ev.WindowStart, ev.WindowEnd, m.Value, until).Scan(&alertID); err != nil {
		return fmt.Errorf("alert-engine: insert alert: %w", err)
	}
	if err := s.hook("alert_written"); err != nil {
		return err
	}
	after, err := json.Marshal(map[string]any{
		"id": alertID, "alert_rule_id": r.ID, "model_version_id": ev.ModelVersionID,
		"status": statusNew, "severity": severity, "comparison_at_trigger": r.Comparison,
		"first_window_start": rfc3339(ev.WindowStart), "window_end": rfc3339(ev.WindowEnd), "suppressed_until": rfc3339(until),
		"threshold_at_trigger": r.Threshold, "observed_value": m.Value,
	})
	if err != nil {
		return fmt.Errorf("alert-engine: audit payload: %w", err)
	}
	if _, err := s.audit.Record(ctx, tx, p, audit.Event{Action: "alert.created", ResourceType: "alert", ResourceID: alertID,
		Summary: "Alert raised by the alert engine", After: after}); err != nil {
		return fmt.Errorf("alert-engine: audit alert.created: %w", err)
	}
	if err := s.hook("audit_written"); err != nil {
		return err
	}
	return s.outbox(ctx, tx, ev, r, m, alertID, kindNew, severity, statusNew, consecutive)
}

func (s *store) reminder(ctx context.Context, tx pgx.Tx, p audit.Principal, ev *measurementEvent, r rule, m measurement, open *openAlert, consecutive int, w time.Duration) error {
	until := ev.WindowEnd.Add(w)
	q := updateReminder
	if ev.Concept {
		q = updateReminderConcept
	}
	if _, err := tx.Exec(ctx, q, open.ID, ev.WindowStart, ev.WindowEnd, m.Value, until); err != nil {
		return fmt.Errorf("alert-engine: update alert for reminder: %w", err)
	}
	if err := s.hook("alert_written"); err != nil {
		return err
	}
	nullable := func(t time.Time) any {
		if t.IsZero() {
			return nil
		}
		return rfc3339(t)
	}
	before, err := json.Marshal(map[string]any{"suppressed_until": nullable(open.SuppressedUntil), "last_notified_at": nullable(open.LastNotifiedAt)})
	if err != nil {
		return fmt.Errorf("alert-engine: audit payload: %w", err)
	}
	after, err := json.Marshal(map[string]any{"suppressed_until": rfc3339(until), "last_notified_at": rfc3339(ev.WindowEnd)})
	if err != nil {
		return fmt.Errorf("alert-engine: audit payload: %w", err)
	}
	if _, err := s.audit.Record(ctx, tx, p, audit.Event{Action: "alert.reminder_issued", ResourceType: "alert", ResourceID: open.ID,
		Summary: "Alert reminder issued by the alert engine", Before: before, After: after}); err != nil {
		return fmt.Errorf("alert-engine: audit alert.reminder_issued: %w", err)
	}
	if err := s.hook("audit_written"); err != nil {
		return err
	}
	return s.outbox(ctx, tx, ev, r, m, open.ID, kindRenotify, open.Severity, open.Status, consecutive)
}

// escalated turns an open warning alert critical (Task 39A, ADR-0029): the
// evidence of this breach, one notification at once and a fresh suppression
// window, in the same transaction as the audit record.
func (s *store) escalated(ctx context.Context, tx pgx.Tx, p audit.Principal, ev *measurementEvent, r rule, m measurement, open *openAlert, consecutive int, w time.Duration) error {
	if _, err := tx.Exec(ctx, updateEscalated, open.ID, ev.WindowStart, ev.WindowEnd, m.Value, ev.WindowEnd.Add(w), ev.Concept); err != nil {
		return fmt.Errorf("alert-engine: escalate alert: %w", err)
	}
	if err := s.hook("alert_written"); err != nil {
		return err
	}
	before, err := json.Marshal(map[string]any{"status": open.Status, "severity": open.Severity})
	if err != nil {
		return fmt.Errorf("alert-engine: audit payload: %w", err)
	}
	after, err := json.Marshal(map[string]any{"status": statusEscalated, "severity": severityCritical})
	if err != nil {
		return fmt.Errorf("alert-engine: audit payload: %w", err)
	}
	if _, err := s.audit.Record(ctx, tx, p, audit.Event{Action: "alert.escalated", ResourceType: "alert", ResourceID: open.ID,
		Summary: "Alert escalated by the alert engine", Before: before, After: after}); err != nil {
		return fmt.Errorf("alert-engine: audit alert.escalated: %w", err)
	}
	if err := s.hook("audit_written"); err != nil {
		return err
	}
	return s.outbox(ctx, tx, ev, r, m, open.ID, kindEscalated, severityCritical, statusEscalated, consecutive)
}

// outbox writes the notification intent: a serialized AlertTriggeredEvent
// (existing contract; a reminder repeats the alert's severity and status
// with the same alert_id).
func (s *store) outbox(ctx context.Context, tx pgx.Tx, ev *measurementEvent, r rule, m measurement, alertID, kind, severity, status string, consecutive int) error {
	if consecutive > 1<<31-1 {
		consecutive = 1<<31 - 1
	}
	// A revised older concept day may breach while the newest one does not.
	consecutive = max(consecutive, 1)
	eventID := alertEventID(alertID, kind, ev.WindowStart)
	sev, st := eventsv1.AlertSeverity_ALERT_SEVERITY_WARNING, eventsv1.AlertStatus_ALERT_STATUS_NEW
	if severity == severityCritical {
		sev = eventsv1.AlertSeverity_ALERT_SEVERITY_CRITICAL
	}
	if status == statusEscalated {
		st = eventsv1.AlertStatus_ALERT_STATUS_ESCALATED
	}
	payload, err := proto.MarshalOptions{Deterministic: true}.Marshal(&eventsv1.AlertTriggeredEvent{
		Metadata: &eventsv1.EventMetadata{EventId: eventID, TenantId: ev.TenantID, TraceId: ev.TraceID,
			OccurredAt: timestamppb.New(ev.WindowEnd)},
		AlertId: alertID, AlertRuleId: r.ID, ModelId: r.ModelID, ModelVersionId: ev.ModelVersionID,
		FeatureName: r.Feature, MetricType: r.Metric, Threshold: r.Threshold, ObservedValue: m.Value,
		ConsecutiveBreachCount: int32(consecutive),
		Severity:               sev,
		Status:                 st,
	})
	if err != nil {
		return fmt.Errorf("alert-engine: marshal alert event: %w", err)
	}
	if _, err := tx.Exec(ctx, insertOutbox, eventID, alertID, kind, payload); err != nil {
		return fmt.Errorf("alert-engine: insert alert-event outbox: %w", err)
	}
	return s.hook("outbox_written")
}

// quarantine stores a record the engine can never process, durably and
// idempotently (same position and bytes → one row). It is the only
// statement without a tenant context and touches no tenant-owned table.
// Values above the column bound are stored truncated; record_sha256 is
// always the digest of the full value.
func (s *store) quarantine(ctx context.Context, topic string, partition int32, offset int64, reason string, value []byte) error {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	sum := sha256.Sum256(value)
	stored := value
	if len(stored) > MaxRecordBytes {
		stored = stored[:MaxRecordBytes]
		reason += " (value truncated to 1 MiB)"
	}
	if len(reason) > 512 {
		reason = reason[:512]
	}
	eventID, tenantID := decodedIDs(value)
	nullIfEmpty := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	_, err := s.pool.Exec(ctx, `SELECT alert_engine_quarantine_add($1, $2, $3, $4, $5, $6, $7::text, $8::text)`,
		topic, partition, offset, reason, stored, hex.EncodeToString(sum[:]), nullIfEmpty(eventID), nullIfEmpty(tenantID))
	if err != nil {
		return fmt.Errorf("alert-engine: quarantine: %w", err)
	}
	return nil
}

// errorClass is a sanitized, loggable description of err: whitespace
// collapsed, bounded. pgx/pgconn errors carry the SQLSTATE and message, not
// row values.
func errorClass(err error) string {
	s := strings.Join(strings.Fields(err.Error()), " ")
	s = strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", "?"), "?")
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

// classify decides between retry and quarantine (ADR-0008 D15):
// permanent = the record itself can never be processed; everything else —
// connection loss, timeouts, serialization failures, deadlocks, concurrent
// rule deletion (23503), open-alert races (23505), audit database failures
// (audit.ErrWrite) — is retried and never quarantined.
func classify(err error) (retryable bool, reason string) {
	var inv *invalidRecordError
	if errors.As(err, &inv) {
		return false, inv.reason
	}
	if errors.Is(err, audit.ErrInvalidEvent) || errors.Is(err, audit.ErrTenantMismatch) {
		return false, "audit_rejected"
	}
	if errors.Is(err, audit.ErrWrite) {
		return true, ""
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch {
		case strings.HasPrefix(pe.Code, "22"):
			return false, "data_exception " + pe.Code
		case pe.Code == "23514":
			return false, "check_violation 23514"
		case pe.Code == "42501":
			return false, "insufficient_privilege 42501"
		}
	}
	return true, ""
}

// engineAudit is the engine's audit.Writer (Task 31, owner decision A2): it
// applies every check audit.Recorder.Record makes before SQL (through
// audit.Recorder.Prepare) and writes the record through
// alert_engine_audit_add, which takes the tenant and actor from the alert.
// fddp_alert_engine has no INSERT on audit_outbox. The guarantees are
// Record's: one record in the caller's transaction, or an error that rolls
// it back. A refusal by the function (an alert that is not the principal's
// tenant's, an action that is not the engine's) is ErrTenantMismatch; any
// other database failure is ErrWrite and retried.
type engineAudit struct{ rec *audit.Recorder }

func newEngineAudit(opts ...audit.Option) *engineAudit {
	return &engineAudit{rec: audit.NewRecorder(opts...)}
}

var _ audit.Writer = (*engineAudit)(nil)

func (w *engineAudit) Record(ctx context.Context, tx pgx.Tx, p audit.Principal, e audit.Event) (string, error) {
	if tx == nil {
		return "", fmt.Errorf("%w: nil transaction", audit.ErrInvalidEvent)
	}
	r, err := w.rec.Prepare(ctx, p, e)
	if err != nil {
		return "", err
	}
	if r.ActorType != audit.ActorSystem || r.ActorSubject != auditSubject || r.ResourceType != "alert" {
		return "", fmt.Errorf("%w: not an alert-engine record", audit.ErrInvalidEvent)
	}
	if _, err := tx.Exec(ctx, `SELECT alert_engine_audit_add($1::uuid, $2::uuid, $3, $4::uuid, $5, $6, $7, $8)`,
		r.EventID, r.TenantID, r.Action, r.ResourceID, r.Summary, r.Payload, r.PayloadSHA256, r.TraceID); err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "42501" {
			return "", fmt.Errorf("%w: %v", audit.ErrTenantMismatch, err)
		}
		return "", fmt.Errorf("%w: %v", audit.ErrWrite, err)
	}
	return r.EventID, nil
}
