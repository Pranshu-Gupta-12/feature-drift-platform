package main

import "encoding/json"

// Model mirrors packages/schema-contracts/openapi/openapi.yaml's Model
// schema exactly (field names, JSON tags, and nullability) and
// packages/db-schema/migrations/0004_create_models.sql's columns.
type Model struct {
	ID          string `json:"id"`
	TenantID    string `json:"tenant_id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	OwnerTeam   string `json:"owner_team,omitempty"`
}

// ModelVersion mirrors the OpenAPI ModelVersion schema and
// packages/db-schema/migrations/0005_create_model_versions.sql's
// columns. Note that, per the OpenAPI contract, ModelVersion does NOT
// expose tenant_id — only Model does. This is a deliberate fidelity
// choice: the contract's ModelVersion schema (openapi.yaml) lists only
// id, model_id, version_label, feature_schema, prediction_schema,
// status, and this type does not add a field the contract does not
// define, even though the row itself carries a denormalized tenant_id
// column (see 0005's header comment).
type ModelVersion struct {
	ID               string          `json:"id"`
	ModelID          string          `json:"model_id"`
	VersionLabel     string          `json:"version_label"`
	FeatureSchema    json.RawMessage `json:"feature_schema"`
	PredictionSchema json.RawMessage `json:"prediction_schema,omitempty"`
	Status           string          `json:"status"`
	// PerformanceSpec (Task 27, ADR-0017): normalized; omitted when unset.
	PerformanceSpec json.RawMessage `json:"performance_spec,omitempty"`
}

// Valid model_version.status values, matching the CHECK constraint in
// packages/db-schema/migrations/0005_create_model_versions.sql and the
// enum in openapi.yaml's ModelVersion/ModelVersionUpdateRequest
// schemas exactly — no third value is introduced here.
const (
	StatusActive     = "active"
	StatusDeprecated = "deprecated"
)

func isValidModelVersionStatus(s string) bool {
	return s == StatusActive || s == StatusDeprecated
}
