package main

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// ErrNotFound covers every "not visible to this tenant at this path"
// case: nonexistent rows, rows owned by another tenant (invisible under
// RLS — the two are indistinguishable to fddp_baseline), a model version
// whose parent model is not the {id} in the URL, and a baseline whose
// parent version/model is not the one in the URL. Handlers map it to a
// single 404 body, so responses never reveal cross-tenant existence
// (EDD §28).
var ErrNotFound = errors.New("baseline-service: not found")

// Baseline is a baselines row (migration 0006) in openapi.yaml's
// `Baseline` response shape. tenant_id and created_at exist in the table
// but are not part of the contract, so they are not serialized.
//
// computed_stats is omitted when NULL: the service never computes
// statistics itself (r8: workers/baseline-stats-worker fills them later),
// and the 3.0.3 contract does not declare the property nullable, so an
// absent property — not `null` — is the faithful representation.
//
// r8: stats_status (pending | ready | failed), stats_error (failed only)
// and stats_skipped (features left out of computed_stats, with the reason)
// come from migration 0022. They are omitted when empty, like
// computed_stats.
type Baseline struct {
	ID               string          `json:"id"`
	ModelVersionID   string          `json:"model_version_id"`
	Type             string          `json:"type"`
	ReferencePointer *string         `json:"reference_pointer,omitempty"`
	ComputedStats    json.RawMessage `json:"computed_stats,omitempty"`
	StatsStatus      string          `json:"stats_status,omitempty"`
	StatsError       *string         `json:"stats_error,omitempty"`
	StatsSkipped     json.RawMessage `json:"stats_skipped,omitempty"`

	// Task 39B (migration 0040): rolling baselines only.
	RollingWindowConfig *RollingWindowConfig `json:"rolling_window_config,omitempty"`
	Window              *BaselineWindow      `json:"window,omitempty"`
	RefreshedAt         *time.Time           `json:"refreshed_at,omitempty"`
	RefreshError        *string              `json:"refresh_error,omitempty"`
}

// RollingWindowConfig is the window's length: the last Days complete UTC days.
type RollingWindowConfig struct {
	Days int `json:"days"`
}

// BaselineWindow is what the statistics in use cover: From to To (UTC days,
// inclusive), of which DaysWithData held predictions of the version.
type BaselineWindow struct {
	From         string `json:"from"`
	To           string `json:"to"`
	DaysWithData int    `json:"days_with_data"`
}

// Repository is the PostgreSQL boundary. tenantID must be
// authmiddleware.Principal.TenantID — no other source is ever passed.
type Repository interface {
	// CreateStaticBaseline verifies (under RLS) that versionID exists for
	// the tenant and belongs to modelID, then inserts a static baseline
	// with tenant_id = tenantID and computed_stats = NULL.
	CreateStaticBaseline(ctx context.Context, tenantID, modelID, versionID, referencePointer string) (*Baseline, error)

	// CreateRollingBaseline (Task 39B) is the same for a rolling baseline
	// over the last days complete UTC days.
	CreateRollingBaseline(ctx context.Context, tenantID, modelID, versionID string, days int) (*Baseline, error)

	// GetBaseline returns the baseline only if, under RLS, it belongs to
	// versionID and that version belongs to modelID.
	GetBaseline(ctx context.Context, tenantID, modelID, versionID, baselineID string) (*Baseline, error)

	// ListBaselines (Task 32) returns up to limit baselines of versionID,
	// newest first, after the cursor when one is given, and the cursor
	// after the page when more follow. ErrNotFound when, under RLS, the
	// version is not the tenant's or does not belong to modelID.
	ListBaselines(ctx context.Context, tenantID, modelID, versionID string, limit int, after *baselineCursor) ([]BaselineSummary, *baselineCursor, error)
}

// BaselineSummary is one entry of openapi.yaml's BaselineList (Task 32):
// a baseline without computed_stats, which can be large.
type BaselineSummary struct {
	ID             string    `json:"id"`
	ModelVersionID string    `json:"model_version_id"`
	Type           string    `json:"type"`
	StatsStatus    string    `json:"stats_status"`
	StatsError     *string   `json:"stats_error,omitempty"`
	CreatedAt      time.Time `json:"created_at"`

	// Task 39B: rolling baselines only.
	RollingWindowConfig *RollingWindowConfig `json:"rolling_window_config,omitempty"`
}

// BaselineList is openapi.yaml's BaselineList.
type BaselineList struct {
	Baselines  []BaselineSummary `json:"baselines"`
	NextCursor string            `json:"next_cursor,omitempty"`
}
