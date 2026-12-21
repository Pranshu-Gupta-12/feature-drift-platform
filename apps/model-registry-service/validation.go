package main

import (
	"encoding/json"
	"strings"
)

// modelCreateRequest mirrors openapi.yaml's ModelCreateRequest schema:
// required [name], optional description/owner_team.
type modelCreateRequest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	OwnerTeam   string `json:"owner_team"`
}

func (r modelCreateRequest) validate() []fieldError {
	var errs []fieldError
	if strings.TrimSpace(r.Name) == "" {
		errs = append(errs, fieldError{Field: "name", Message: "name is required"})
	}
	return errs
}

// modelVersionCreateRequest mirrors openapi.yaml's
// ModelVersionCreateRequest schema: required [version_label,
// feature_schema], optional prediction_schema.
type modelVersionCreateRequest struct {
	VersionLabel     string          `json:"version_label"`
	FeatureSchema    json.RawMessage `json:"feature_schema"`
	PredictionSchema json.RawMessage `json:"prediction_schema"`
	// PerformanceSpec (Task 27): optional; normalized by validate.
	PerformanceSpec json.RawMessage `json:"performance_spec"`
}

func (r *modelVersionCreateRequest) validate() []fieldError {
	var errs []fieldError
	if strings.TrimSpace(r.VersionLabel) == "" {
		errs = append(errs, fieldError{Field: "version_label", Message: "version_label is required"})
	}
	if len(r.FeatureSchema) == 0 || string(r.FeatureSchema) == "null" {
		errs = append(errs, fieldError{Field: "feature_schema", Message: "feature_schema is required"})
	} else if !json.Valid(r.FeatureSchema) {
		errs = append(errs, fieldError{Field: "feature_schema", Message: "feature_schema must be valid JSON"})
	} else if !isJSONObject(r.FeatureSchema) {
		errs = append(errs, fieldError{Field: "feature_schema", Message: "feature_schema must be a JSON object"})
	} else if msg := fieldSchemaProblem(r.FeatureSchema); msg != "" {
		errs = append(errs, fieldError{Field: "feature_schema", Message: "feature_schema " + msg})
	}
	if len(r.PredictionSchema) > 0 && string(r.PredictionSchema) != "null" {
		if !json.Valid(r.PredictionSchema) {
			errs = append(errs, fieldError{Field: "prediction_schema", Message: "prediction_schema must be valid JSON"})
		} else if !isJSONObject(r.PredictionSchema) {
			errs = append(errs, fieldError{Field: "prediction_schema", Message: "prediction_schema must be a JSON object"})
		} else if msg := fieldSchemaProblem(r.PredictionSchema); msg != "" {
			errs = append(errs, fieldError{Field: "prediction_schema", Message: "prediction_schema " + msg})
		}
	}
	if len(errs) == 0 && len(r.PerformanceSpec) > 0 && !isJSONNull(r.PerformanceSpec) {
		norm, specErrs := normalizePerformanceSpec(r.PerformanceSpec, r.PredictionSchema, "performance_spec")
		errs = append(errs, specErrs...)
		r.PerformanceSpec = norm
	} else if isJSONNull(r.PerformanceSpec) {
		r.PerformanceSpec = nil
	}
	return errs
}

// supportedFieldTypes are the value types a schema may declare. They are
// exactly what the ingestion service (Task 12, parseSchemaSpec) and the
// alert-rule service (Task 18, checkFeature) understand; r7 rejects any
// other shape here, because a version registered with it could never
// accept a single prediction.
var supportedFieldTypes = map[string]bool{"number": true, "string": true, "boolean": true, "number-array": true}

// fieldSchemaProblem returns "" when raw (already known to be a JSON
// object) maps non-empty field names to a supported type name, and
// otherwise a message completing "<field> ...".
func fieldSchemaProblem(raw json.RawMessage) string {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return "must be a JSON object"
	}
	for name, def := range fields {
		if name == "" {
			return "must not contain an empty field name"
		}
		var typ string
		if err := json.Unmarshal(def, &typ); err != nil || !supportedFieldTypes[typ] {
			return "must map each field name to one of: number, string, boolean, number-array"
		}
	}
	return ""
}

func isJSONObject(raw json.RawMessage) bool {
	var v interface{}
	if err := json.Unmarshal(raw, &v); err != nil {
		return false
	}
	_, ok := v.(map[string]interface{})
	return ok
}

// modelVersionUpdateRequest mirrors openapi.yaml's
// ModelVersionUpdateRequest schema. Exactly one of status or (Task 27)
// performance_spec must be given; a request with neither has nothing to
// do and is rejected rather than accepted as a no-op, and one with both is
// rejected so each PATCH is one audited change. performance_spec null
// removes the spec; its content is checked against the stored
// prediction_schema inside the update's transaction.
type modelVersionUpdateRequest struct {
	Status          string          `json:"status"`
	PerformanceSpec json.RawMessage `json:"performance_spec"`
}

func (r modelVersionUpdateRequest) hasSpec() bool { return len(r.PerformanceSpec) > 0 }

func (r modelVersionUpdateRequest) validate() []fieldError {
	var errs []fieldError
	if r.hasSpec() {
		if r.Status != "" {
			errs = append(errs, fieldError{Field: "body", Message: "give either status or performance_spec, not both"})
		}
		return errs
	}
	if r.Status == "" {
		errs = append(errs, fieldError{Field: "status", Message: "status is required"})
	} else if !isValidModelVersionStatus(r.Status) {
		errs = append(errs, fieldError{Field: "status", Message: "status must be one of: active, deprecated"})
	}
	return errs
}
