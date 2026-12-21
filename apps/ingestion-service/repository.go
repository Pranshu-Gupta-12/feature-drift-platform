package main

import (
	"context"
	"encoding/json"
	"errors"
)

// ErrNotFound is returned when a model version is not visible to the
// calling tenant. Under RLS (packages/db-schema/migrations/0013) a
// nonexistent row and another tenant's row are indistinguishable to
// the fddp_ingestion role, which is exactly what lets the handler answer
// 404 for both without leaking cross-tenant existence.
var ErrNotFound = errors.New("ingestion-service: model version not found")

// ModelVersionSchema is the subset of a model_versions row
// (migration 0005) the ingestion hot path needs to validate an event.
// It is also the value stored in the Redis schema cache, so its JSON
// shape is the cache's wire format.
type ModelVersionSchema struct {
	ModelVersionID   string          `json:"model_version_id"`
	ModelID          string          `json:"model_id"`
	FeatureSchema    json.RawMessage `json:"feature_schema"`
	PredictionSchema json.RawMessage `json:"prediction_schema,omitempty"`
	// Status is model_versions.status ("active" or "deprecated", Task 11).
	// An empty status (an entry cached before r7) counts as active.
	Status string `json:"status,omitempty"`
}

// statusDeprecated is the model_versions.status value that closes ingestion.
const statusDeprecated = "deprecated"

// Repository is the PostgreSQL source of truth for model-version
// schemas. tenantID must come from authmiddleware.Principal.TenantID.
type Repository interface {
	GetModelVersionSchema(ctx context.Context, tenantID, modelVersionID string) (*ModelVersionSchema, error)
}
