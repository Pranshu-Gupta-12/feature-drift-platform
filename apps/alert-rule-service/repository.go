package main

import (
	"context"
	"errors"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// Sentinel errors. Each not-found error covers every "not visible to this
// tenant at this path" case — nonexistent rows, rows of another tenant
// (invisible under RLS) and rows under a different version or model — so
// responses never reveal cross-tenant existence (EDD §28).
var (
	ErrVersionNotFound = errors.New("alert-rule-service: model version not found")
	ErrRuleNotFound    = errors.New("alert-rule-service: alert rule not found")
	// ErrReferenced: the rule is referenced by alerts (SQLSTATE 23503 on
	// delete). Nothing is deleted (decision D-10).
	ErrReferenced = errors.New("alert-rule-service: alert rule is referenced by alerts")
)

// SchemaValidationError is a 400 that can only be decided inside the
// tenant transaction, after the parent chain is confirmed: a feature
// missing from the version's feature_schema, a metric unsuited to the
// feature type, a new threshold outside the stored metric's domain, or a
// critical threshold that does not lie beyond the threshold (Task 39A).
type SchemaValidationError struct{ Field fieldError }

func (e *SchemaValidationError) Error() string {
	return "alert-rule-service: invalid " + e.Field.Field
}

// AlertRule is the openapi.yaml AlertRule response: exactly 10 fields,
// always present; never tenant_id.
type AlertRule struct {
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

// Repository is the PostgreSQL boundary. Every mutation receives the
// authenticated principal: its TenantID scopes the transaction (SET LOCAL
// app.tenant_id) and, with Subject and AuthMethod, attributes the audit
// record. No method accepts a client-supplied tenant.
type Repository interface {
	CreateRule(ctx context.Context, p *authmiddleware.Principal, modelID, versionID string, in NewRule) (*AlertRule, error)
	ListRules(ctx context.Context, tenantID, modelID, versionID string, limit, offset int64) ([]AlertRule, error)
	UpdateRule(ctx context.Context, p *authmiddleware.Principal, modelID, versionID, ruleID string, patch RulePatch) (*AlertRule, error)
	DeleteRule(ctx context.Context, p *authmiddleware.Principal, modelID, versionID, ruleID string) error

	// Task 33 (ADR-0023). ListAlerts returns up to f.Limit alerts of the
	// tenant, newest first, after f.After, and the cursor after the page
	// when more follow. UpdateAlert applies the A4 transition under a row
	// lock and records alert.acknowledged / alert.resolved for a real
	// change; ErrAlertNotFound, ErrAlertResolved.
	ListAlerts(ctx context.Context, tenantID string, f AlertFilter) ([]Alert, *alertCursor, error)
	UpdateAlert(ctx context.Context, p *authmiddleware.Principal, alertID, status string) (*Alert, error)
}
