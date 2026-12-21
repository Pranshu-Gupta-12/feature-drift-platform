package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/feature-drift-platform/packages/audit"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// Task 33 (ADR-0023): the alerts inbox's reads and the acknowledge/resolve
// write, as fddp_alert_rules (0033: SELECT on alerts, UPDATE of status and
// resolved_at only) in the same tenant transaction as the rule operations.

const alertSelect = `SELECT a.id::text, a.alert_rule_id::text, a.triggered_at, a.resolved_at, a.severity, a.status,
       mv.model_id::text, r.model_version_id::text, r.feature_name, r.metric_type,
       a.threshold_at_trigger, a.comparison_at_trigger, a.last_observed_value, a.breach_count,
       a.first_window_start, a.last_window_start
  FROM alerts a
  JOIN alert_rules r ON r.id = a.alert_rule_id
  JOIN model_versions mv ON mv.id = r.model_version_id`

func scanAlert(row pgx.Row) (*Alert, error) {
	var a Alert
	if err := row.Scan(&a.ID, &a.AlertRuleID, &a.TriggeredAt, &a.ResolvedAt, &a.Severity, &a.Status,
		&a.ModelID, &a.ModelVersionID, &a.FeatureName, &a.MetricType,
		&a.ThresholdAtTrigger, &a.ComparisonAtTrigger, &a.LastObservedValue, &a.BreachCount,
		&a.FirstWindowStart, &a.LastWindowStart); err != nil {
		return nil, err
	}
	utc := func(t *time.Time) {
		if t != nil {
			*t = t.UTC()
		}
	}
	a.TriggeredAt = a.TriggeredAt.UTC()
	utc(a.ResolvedAt)
	utc(a.FirstWindowStart)
	utc(a.LastWindowStart)
	return &a, nil
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// ListAlerts reads one page, newest first (keyset on triggered_at, id). The
// tenant predicate repeats what row-level security already enforces, so
// the per-tenant index is used.
func (r *pgxRepository) ListAlerts(ctx context.Context, tenantID string, f AlertFilter) ([]Alert, *alertCursor, error) {
	out := make([]Alert, 0, f.Limit)
	var afterAt *time.Time
	var afterID *string
	if f.After != nil {
		afterAt, afterID = &f.After.TriggeredAt, &f.After.ID
	}
	err := r.withTenantTx(ctx, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, alertSelect+`
 WHERE a.tenant_id = $1::uuid
   AND ($2::uuid IS NULL OR mv.model_id = $2::uuid)
   AND ($3::uuid IS NULL OR r.model_version_id = $3::uuid)
   AND ($4::text IS NULL OR a.severity = $4::text)
   AND ($5::text IS NULL OR a.status = $5::text)
   AND ($6::timestamptz IS NULL OR a.triggered_at >= $6::timestamptz)
   AND ($7::timestamptz IS NULL OR a.triggered_at < $7::timestamptz)
   AND ($8::timestamptz IS NULL OR (a.triggered_at, a.id) < ($8::timestamptz, $9::uuid))
 ORDER BY a.triggered_at DESC, a.id DESC
 LIMIT $10`,
			tenantID, nullable(f.ModelID), nullable(f.ModelVersionID), nullable(f.Severity), nullable(f.Status),
			f.From, f.To, afterAt, afterID, f.Limit+1)
		if err != nil {
			return fmt.Errorf("alert-rule-service: list alerts: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			a, err := scanAlert(rows)
			if err != nil {
				return fmt.Errorf("alert-rule-service: scan alert: %w", err)
			}
			out = append(out, *a)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, nil, err
	}
	var next *alertCursor
	if len(out) > f.Limit {
		out = out[:f.Limit]
		last := out[f.Limit-1]
		next = &alertCursor{TriggeredAt: last.TriggeredAt, ID: last.ID}
	}
	return out, next, nil
}

// alertStatusAudit is the before/after payload of alert.acknowledged and
// alert.resolved (packages/audit allowlist): status and resolved_at only.
type alertStatusAudit struct {
	Status     string  `json:"status"`
	ResolvedAt *string `json:"resolved_at"`
}

func statusAudit(status string, resolvedAt *time.Time) alertStatusAudit {
	s := alertStatusAudit{Status: status}
	if resolvedAt != nil {
		v := resolvedAt.UTC().Format(time.RFC3339Nano)
		s.ResolvedAt = &v
	}
	return s
}

// UpdateAlert locks the alert row (as the alert engine does), applies the
// A4 transition and, for a real change, records the audit event in the
// same transaction. Acknowledging an acknowledged alert changes nothing.
func (r *pgxRepository) UpdateAlert(ctx context.Context, p *authmiddleware.Principal, alertID, status string) (*Alert, error) {
	var out *Alert
	err := r.withTenantTx(ctx, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		var cur string
		var resolvedAt *time.Time
		err := tx.QueryRow(ctx, `SELECT status, resolved_at FROM alerts WHERE id = $1::uuid FOR UPDATE`, alertID).Scan(&cur, &resolvedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrAlertNotFound
		}
		if err != nil {
			return fmt.Errorf("alert-rule-service: lock alert: %w", err)
		}
		if cur == "resolved" {
			return ErrAlertResolved
		}
		if cur != status {
			var newResolved *time.Time
			if err := tx.QueryRow(ctx, `UPDATE alerts
				   SET status = $2::text, resolved_at = CASE WHEN $2::text = 'resolved' THEN now() ELSE resolved_at END
				 WHERE id = $1::uuid
				RETURNING resolved_at`, alertID, status).Scan(&newResolved); err != nil {
				return fmt.Errorf("alert-rule-service: update alert: %w", err)
			}
			before, err := json.Marshal(statusAudit(cur, resolvedAt))
			if err != nil {
				return err
			}
			after, err := json.Marshal(statusAudit(status, newResolved))
			if err != nil {
				return err
			}
			action, summary := "alert.acknowledged", "Alert acknowledged"
			if status == "resolved" {
				action, summary = "alert.resolved", "Alert resolved"
			}
			e := audit.Event{Action: action, ResourceType: "alert", ResourceID: alertID, Summary: summary, Before: before, After: after}
			if _, err := r.audit.Record(ctx, tx, audit.Principal{TenantID: p.TenantID, Subject: p.Subject, AuthMethod: p.AuthMethod}, e); err != nil {
				return fmt.Errorf("alert-rule-service: audit: %w", err)
			}
		}
		a, err := scanAlert(tx.QueryRow(ctx, alertSelect+` WHERE a.id = $1::uuid`, alertID))
		if err != nil {
			return fmt.Errorf("alert-rule-service: read alert: %w", err)
		}
		out = a
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
