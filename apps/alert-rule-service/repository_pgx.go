package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/feature-drift-platform/packages/audit"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// dbOperationTimeout bounds every repository call (one transaction).
const dbOperationTimeout = 10 * time.Second

var errInvalidTenantID = errors.New("tenant id is not a well-formed UUID")

// pgxRepository is the PostgreSQL Repository. It connects as fddp_alert_rules so
// migration 0013's tenant_isolation policies apply, and records every
// successful mutation through packages/audit inside the same transaction
// (ADR-0006, ADR-0007): the audit record commits if and only if the
// mutation does.
type pgxRepository struct {
	pool      *pgxpool.Pool
	audit     audit.Writer
	txTimeout time.Duration
}

func newPgxRepository(pool *pgxpool.Pool, w audit.Writer) *pgxRepository {
	return &pgxRepository{pool: pool, audit: w, txTimeout: dbOperationTimeout}
}

// withTenantTx is the Task 11 RLS pattern: begin, SET LOCAL app.tenant_id
// (bound to this transaction and discarded at COMMIT/ROLLBACK), run fn on
// the same transaction, commit. SET does not accept bind parameters, so
// the tenant id is interpolated only after isValidUUID has proven it
// contains nothing but hex digits and hyphens; every other value is a
// bind parameter.
func (r *pgxRepository) withTenantTx(ctx context.Context, tenantID string, fn func(ctx context.Context, tx pgx.Tx) error) error {
	if !isValidUUID(tenantID) {
		return fmt.Errorf("alert-rule-service: %w", errInvalidTenantID)
	}
	ctx, cancel := context.WithTimeout(ctx, r.txTimeout)
	defer cancel()
	// Task 25 (ADR-0015): with the gateway's assertion for this login, the
	// database verifies it and binds the tenant first (authmiddleware.BeginTx).
	tx, err := authmiddleware.BeginTx(ctx, r.pool, tenantID, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("alert-rule-service: begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL app.tenant_id = '%s'", tenantID)); err != nil {
		return fmt.Errorf("alert-rule-service: set app.tenant_id: %w", err)
	}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("alert-rule-service: commit transaction: %w", err)
	}
	return nil
}

// record writes one audit event inside tx. Tenant and actor come only from
// the authenticated principal; packages/audit also verifies that the
// tenant equals this transaction's app.tenant_id.
func (r *pgxRepository) record(ctx context.Context, tx pgx.Tx, p *authmiddleware.Principal, action, summary, ruleID string, before, after any) error {
	e := audit.Event{Action: action, ResourceType: "alert_rule", ResourceID: ruleID, Summary: summary}
	var err error
	if before != nil {
		if e.Before, err = json.Marshal(before); err != nil {
			return fmt.Errorf("alert-rule-service: audit payload: %w", err)
		}
	}
	if after != nil {
		if e.After, err = json.Marshal(after); err != nil {
			return fmt.Errorf("alert-rule-service: audit payload: %w", err)
		}
	}
	if _, err := r.audit.Record(ctx, tx, audit.Principal{TenantID: p.TenantID, Subject: p.Subject, AuthMethod: p.AuthMethod}, e); err != nil {
		return fmt.Errorf("alert-rule-service: audit: %w", err)
	}
	return nil
}

// Audit DTOs (AUD-02): the only shapes this service writes into audit
// payloads, matching packages/audit's allowlist for alert_rule.
//
// alertRuleAudit is the full rule (created → after, deleted → before).
type alertRuleAudit struct {
	ID                string   `json:"id"`
	ModelVersionID    string   `json:"model_version_id"`
	FeatureName       string   `json:"feature_name"`
	MetricType        string   `json:"metric_type"`
	Threshold         float64  `json:"threshold"`
	Comparison        string   `json:"comparison"`
	SuppressionWindow *string  `json:"suppression_window"`
	CriticalThreshold *float64 `json:"critical_threshold"`
	CriticalAfter     *int     `json:"critical_after"`
	Enabled           bool     `json:"enabled"`
}

func newAlertRuleAudit(a *AlertRule) alertRuleAudit {
	return alertRuleAudit{ID: a.ID, ModelVersionID: a.ModelVersionID, FeatureName: a.FeatureName, MetricType: a.MetricType,
		Threshold: a.Threshold, Comparison: a.Comparison, SuppressionWindow: a.SuppressionWindow,
		CriticalThreshold: a.CriticalThreshold, CriticalAfter: a.CriticalAfter, Enabled: a.Enabled}
}

// alertRuleChangeAudit holds the before or after values of the supplied
// fields of an update. json.RawMessage keeps "absent" (nil, omitted) apart
// from an explicit null.
type alertRuleChangeAudit struct {
	Threshold         json.RawMessage `json:"threshold,omitempty"`
	Comparison        json.RawMessage `json:"comparison,omitempty"`
	SuppressionWindow json.RawMessage `json:"suppression_window,omitempty"`
	CriticalThreshold json.RawMessage `json:"critical_threshold,omitempty"`
	CriticalAfter     json.RawMessage `json:"critical_after,omitempty"`
	Enabled           json.RawMessage `json:"enabled,omitempty"`
}

// changeOf returns the values of the supplied fields of patch, read from a.
func changeOf(patch RulePatch, a *AlertRule) (alertRuleChangeAudit, error) {
	var c alertRuleChangeAudit
	var err error
	set := func(dst *json.RawMessage, v any) {
		if err == nil {
			*dst, err = json.Marshal(v)
		}
	}
	if patch.Threshold != nil {
		set(&c.Threshold, a.Threshold)
	}
	if patch.Comparison != nil {
		set(&c.Comparison, a.Comparison)
	}
	if patch.SuppressionSet {
		set(&c.SuppressionWindow, a.SuppressionWindow)
	}
	if patch.CriticalThresholdSet {
		set(&c.CriticalThreshold, a.CriticalThreshold)
	}
	if patch.CriticalAfterSet {
		set(&c.CriticalAfter, a.CriticalAfter)
	}
	if patch.Enabled != nil {
		set(&c.Enabled, a.Enabled)
	}
	return c, err
}

const ruleColumns = `id::text, model_version_id::text, feature_name, metric_type, threshold, comparison, suppression_window, critical_threshold, critical_after, enabled`

func scanRule(row pgx.Row) (*AlertRule, error) {
	var a AlertRule
	if err := row.Scan(&a.ID, &a.ModelVersionID, &a.FeatureName, &a.MetricType, &a.Threshold, &a.Comparison, &a.SuppressionWindow,
		&a.CriticalThreshold, &a.CriticalAfter, &a.Enabled); err != nil {
		return nil, err
	}
	return &a, nil
}

// CreateRule confirms the parent chain under the caller's tenant (the
// version is visible under RLS and belongs to modelID), validates the
// feature against the version's feature_schema, inserts with tenant_id =
// the principal's tenant, and records alert_rule.created — all in one
// transaction.
func (r *pgxRepository) CreateRule(ctx context.Context, p *authmiddleware.Principal, modelID, versionID string, in NewRule) (*AlertRule, error) {
	var out *AlertRule
	err := r.withTenantTx(ctx, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		var parentModel string
		var schema, spec []byte
		err := tx.QueryRow(ctx, `SELECT model_id::text, feature_schema, performance_spec FROM model_versions WHERE id = $1::uuid FOR KEY SHARE`, versionID).Scan(&parentModel, &schema, &spec)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrVersionNotFound
		}
		if err != nil {
			return fmt.Errorf("alert-rule-service: read model version: %w", err)
		}
		if !strings.EqualFold(parentModel, modelID) {
			return ErrVersionNotFound
		}
		if fe := checkRuleTarget(schema, spec, in.FeatureName, in.MetricType); fe != nil {
			return &SchemaValidationError{Field: *fe}
		}
		rule, err := scanRule(tx.QueryRow(ctx,
			`INSERT INTO alert_rules (model_version_id, tenant_id, feature_name, metric_type, threshold, comparison, suppression_window,
			                          critical_threshold, critical_after, enabled)
			 VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8, $9, $10)
			 RETURNING `+ruleColumns,
			versionID, p.TenantID, in.FeatureName, in.MetricType, in.Threshold, in.Comparison, in.SuppressionWindow,
			in.CriticalThreshold, in.CriticalAfter, in.Enabled))
		if err != nil {
			return fmt.Errorf("alert-rule-service: insert alert rule: %w", err)
		}
		if err := r.record(ctx, tx, p, "alert_rule.created", "Alert rule created", rule.ID, nil, newAlertRuleAudit(rule)); err != nil {
			return err
		}
		out = rule
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListRules returns one page of a version's rules, ordered bytewise.
func (r *pgxRepository) ListRules(ctx context.Context, tenantID, modelID, versionID string, limit, offset int64) ([]AlertRule, error) {
	rules := make([]AlertRule, 0)
	err := r.withTenantTx(ctx, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM model_versions WHERE id = $1::uuid AND model_id = $2::uuid)`, versionID, modelID).Scan(&exists); err != nil {
			return fmt.Errorf("alert-rule-service: read model version: %w", err)
		}
		if !exists {
			return ErrVersionNotFound
		}
		rows, err := tx.Query(ctx, `SELECT `+ruleColumns+` FROM alert_rules
			WHERE model_version_id = $1::uuid
			ORDER BY feature_name COLLATE "C", metric_type COLLATE "C", id
			LIMIT $2 OFFSET $3`, versionID, limit, offset)
		if err != nil {
			return fmt.Errorf("alert-rule-service: list alert rules: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			a, err := scanRule(rows)
			if err != nil {
				return fmt.Errorf("alert-rule-service: scan alert rule: %w", err)
			}
			rules = append(rules, *a)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return rules, nil
}

// lockRule loads a rule through the full parent chain and locks it.
func lockRule(ctx context.Context, tx pgx.Tx, modelID, versionID, ruleID string) (*AlertRule, error) {
	rule, err := scanRule(tx.QueryRow(ctx,
		`SELECT r.id::text, r.model_version_id::text, r.feature_name, r.metric_type, r.threshold, r.comparison, r.suppression_window,
		        r.critical_threshold, r.critical_after, r.enabled
		   FROM alert_rules r
		   JOIN model_versions mv ON mv.id = r.model_version_id
		  WHERE r.id = $1::uuid AND r.model_version_id = $2::uuid AND mv.model_id = $3::uuid
		    FOR UPDATE OF r`, ruleID, versionID, modelID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrRuleNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("alert-rule-service: read alert rule: %w", err)
	}
	return rule, nil
}

// UpdateRule sets only the supplied columns (never model_version_id,
// tenant_id, feature_name or metric_type) and records alert_rule.updated
// with the before and after values of the supplied fields.
func (r *pgxRepository) UpdateRule(ctx context.Context, p *authmiddleware.Principal, modelID, versionID, ruleID string, patch RulePatch) (*AlertRule, error) {
	var out *AlertRule
	err := r.withTenantTx(ctx, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		old, err := lockRule(ctx, tx, modelID, versionID, ruleID)
		if err != nil {
			return err
		}
		if patch.Threshold != nil && !thresholdInDomain(old.MetricType, *patch.Threshold) {
			return &SchemaValidationError{Field: fieldError{Field: "threshold", Message: msgThresholdDomain}}
		}
		// Task 29: days for concept-drift rules, minutes or hours otherwise.
		if patch.SuppressionSet && !suppressionFits(old.MetricType, patch.SuppressionWindow) {
			msg := msgSuppression
			if conceptMetric(old.MetricType) {
				msg = msgConceptSuppression
			}
			return &SchemaValidationError{Field: fieldError{Field: "suppression_window", Message: msg}}
		}
		if fe := patch.checkCritical(old); fe != nil {
			return &SchemaValidationError{Field: *fe}
		}
		var sets []string
		args := []any{ruleID}
		add := func(col string, v any) {
			args = append(args, v)
			sets = append(sets, fmt.Sprintf("%s = $%d", col, len(args)))
		}
		if patch.Threshold != nil {
			add("threshold", *patch.Threshold)
		}
		if patch.Comparison != nil {
			add("comparison", *patch.Comparison)
		}
		if patch.SuppressionSet {
			add("suppression_window", patch.SuppressionWindow)
		}
		if patch.CriticalThresholdSet {
			add("critical_threshold", patch.CriticalThreshold)
		}
		if patch.CriticalAfterSet {
			add("critical_after", patch.CriticalAfter)
		}
		if patch.Enabled != nil {
			add("enabled", *patch.Enabled)
		}
		rule, err := scanRule(tx.QueryRow(ctx,
			`UPDATE alert_rules SET `+strings.Join(sets, ", ")+` WHERE id = $1::uuid RETURNING `+ruleColumns, args...))
		if err != nil {
			return fmt.Errorf("alert-rule-service: update alert rule: %w", err)
		}
		before, err := changeOf(patch, old)
		if err != nil {
			return fmt.Errorf("alert-rule-service: audit payload: %w", err)
		}
		after, err := changeOf(patch, rule)
		if err != nil {
			return fmt.Errorf("alert-rule-service: audit payload: %w", err)
		}
		if err := r.record(ctx, tx, p, "alert_rule.updated", "Alert rule updated", rule.ID, before, after); err != nil {
			return err
		}
		out = rule
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteRule deletes a rule no alert references and records
// alert_rule.deleted with the rule as it was. A referencing alert
// (SQLSTATE 23503) aborts the transaction: nothing is deleted or audited.
func (r *pgxRepository) DeleteRule(ctx context.Context, p *authmiddleware.Principal, modelID, versionID, ruleID string) error {
	return r.withTenantTx(ctx, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		old, err := lockRule(ctx, tx, modelID, versionID, ruleID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM alert_rules WHERE id = $1::uuid`, ruleID); err != nil {
			var pe *pgconn.PgError
			if errors.As(err, &pe) && pe.Code == "23503" {
				return ErrReferenced
			}
			return fmt.Errorf("alert-rule-service: delete alert rule: %w", err)
		}
		return r.record(ctx, tx, p, "alert_rule.deleted", "Alert rule deleted", old.ID, newAlertRuleAudit(old), nil)
	})
}

// safeError describes err for operational logs without any value that may
// carry request content: database errors are reduced to their SQLSTATE
// (driver messages can quote values such as feature names), and audit
// errors to their class.
func safeError(err error) string {
	var pe *pgconn.PgError
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, errInvalidTenantID):
		return "malformed tenant claim"
	case errors.Is(err, audit.ErrInvalidEvent):
		return "audit: invalid event"
	case errors.Is(err, audit.ErrTenantMismatch):
		return "audit: tenant mismatch"
	case errors.Is(err, audit.ErrWrite) && errors.As(err, &pe):
		return "audit: write failed (SQLSTATE " + pe.Code + ")"
	case errors.Is(err, audit.ErrWrite):
		return "audit: write failed"
	case errors.As(err, &pe):
		return "database error (SQLSTATE " + pe.Code + ")"
	case pgconn.Timeout(err):
		return "timeout"
	}
	var ce *pgconn.ConnectError
	if errors.As(err, &ce) {
		return "connection failed"
	}
	return "unexpected error"
}
