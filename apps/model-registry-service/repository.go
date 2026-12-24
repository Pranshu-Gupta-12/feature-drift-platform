package main

import (
	"context"
	"encoding/json"
	"errors"
)

// ErrNotFound is returned by any Repository read/update method when
// the requested row does not exist for the given tenant — whether
// because it never existed or because it belongs to a different
// tenant. Deliberately the SAME error in both cases: a caller must
// never be able to distinguish "no such model" from "that model
// belongs to someone else" by inspecting the returned error, which is
// exactly what prevents cross-tenant existence probing (EDD §28-style
// reasoning, the same principle apikey_authenticator.go already
// applies to authentication failures).
var ErrNotFound = errors.New("model-registry-service: not found")

// ErrConflict is returned when a create would violate a uniqueness
// constraint already enforced by the database — models(tenant_id,
// name) or model_versions(model_id, version_label), per
// packages/db-schema/migrations/0004 and 0005.
var ErrConflict = errors.New("model-registry-service: conflict")

// ErrParentNotFound is returned by CreateModelVersion when the parent
// model_id does not exist (or is not visible to this tenant, which —
// per RLS — looks identical). Distinct from ErrNotFound so handlers
// can 404 on the model resource specifically, versus a
// model_versions-shaped 404.
var ErrParentNotFound = errors.New("model-registry-service: parent model not found")

// Repository is the persistence seam apps/model-registry-service's
// handlers depend on. Handlers are written against this interface —
// never against *pgxpool.Pool directly — so they can be unit-tested
// with a fake, in-memory implementation (repository_fake_test.go)
// without a live PostgreSQL connection, while pgxRepository (repository_pgx.go)
// is the real implementation, exercised by this package's integration
// tests (repository_pgx_test.go) against an actual PostgreSQL instance
// with RLS enabled (packages/db-schema/migrations/0013_enable_rls.sql).
//
// Every method takes tenantID explicitly and — this is the whole
// point — every real implementation MUST derive its actual row-level
// access from that value alone, applied via a transaction-scoped
// PostgreSQL session variable (SET LOCAL app.tenant_id), never from
// anything else. Handlers, in turn, must source tenantID exclusively
// from authmiddleware.Principal.TenantID (see handlers.go) — never
// from a request body, path, or query parameter. Two independent
// layers enforce the same rule: RLS at the database (defense in
// depth, per packages/rbac-policy/README.md), and this interface
// shape at the application layer (there is no method here that could
// even accept a client-supplied tenant_id by mistake).
type Repository interface {
	CreateModel(ctx context.Context, tenantID, name, description, ownerTeam string) (*Model, error)
	ListModels(ctx context.Context, tenantID string) ([]Model, error)
	GetModel(ctx context.Context, tenantID, id string) (*Model, error)
	CreateModelVersion(ctx context.Context, tenantID, modelID, versionLabel string, featureSchema, predictionSchema, performanceSpec json.RawMessage) (*ModelVersion, error)
	// ListModelVersions (Task 39E) returns a model's versions by label;
	// ErrParentNotFound when the model is not the tenant's.
	ListModelVersions(ctx context.Context, tenantID, modelID string) ([]ModelVersion, error)
	UpdateModelVersionStatus(ctx context.Context, tenantID, modelID, versionID, status string) (*ModelVersion, error)
	// SetModelVersionPerformanceSpec (Task 27) validates spec against the
	// stored prediction_schema (a *specInvalidError if it does not fit) and
	// stores it normalized; the JSON literal null removes it.
	SetModelVersionPerformanceSpec(ctx context.Context, tenantID, modelID, versionID string, spec json.RawMessage) (*ModelVersion, error)

	// Task 28 (ADR-0018): reprocess jobs. CreateReprocessJob returns
	// ErrNotFound (version), errBaselineNotFound, errBaselineNotReady,
	// errArchiveDeleted or errTooManyWaiting; CancelReprocessJob ErrNotFound
	// or errJobFinished; ListReprocessJobs ErrNotFound (version) and the
	// cursor after the page when more jobs follow.
	CreateReprocessJob(ctx context.Context, tenantID, modelID, versionID string, in reprocessInput) (*ReprocessJob, error)
	ListReprocessJobs(ctx context.Context, tenantID, modelID, versionID string, limit int, after *jobCursor) ([]ReprocessJob, *jobCursor, error)
	GetReprocessJob(ctx context.Context, tenantID, jobID string) (*ReprocessJob, error)
	CancelReprocessJob(ctx context.Context, tenantID, jobID string) (*ReprocessJob, error)

	// Task 43 (ADR-0035): model repairs; errors in repair.go. Get, approve and
	// reject return the result too, a list does not.
	CreateRepair(ctx context.Context, tenantID, modelID, versionID string, in repairInput) (*Repair, error)
	ListRepairs(ctx context.Context, tenantID, modelID, versionID string, limit int, after *jobCursor) ([]Repair, *jobCursor, error)
	GetRepair(ctx context.Context, tenantID, id string) (*Repair, error)
	ApproveRepair(ctx context.Context, tenantID, id, candidate, versionLabel string) (*Repair, error)
	RejectRepair(ctx context.Context, tenantID, id string) (*Repair, error)
	RepairModelFile(ctx context.Context, tenantID, id string) ([]byte, error)
	GetTrainingSetting(ctx context.Context, tenantID string) (*TrainingSetting, error)
	SetTrainingSetting(ctx context.Context, tenantID string, enabled bool) (*TrainingSetting, error)
}
