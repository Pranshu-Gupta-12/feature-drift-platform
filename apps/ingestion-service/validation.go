package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// ---------------------------------------------------------------------
// Feature values
//
// openapi.yaml's FeatureValue is oneOf {number, string, boolean,
// array<number>}, mirroring events/v1/common.proto's FeatureValue oneof
// {numeric_value, categorical_value, boolean_value, embedding_value}.
// The mapping (applied in event.go) is exactly:
//
//	number       → numeric_value
//	string       → categorical_value
//	boolean      → boolean_value
//	number-array → embedding_value
// ---------------------------------------------------------------------

type valueKind int

const (
	kindNumber valueKind = iota + 1
	kindString
	kindBoolean
	kindNumberArray
)

func (k valueKind) String() string {
	switch k {
	case kindNumber:
		return "number"
	case kindString:
		return "string"
	case kindBoolean:
		return "boolean"
	case kindNumberArray:
		return "number-array"
	}
	return "unknown"
}

// featureValue is one validated HTTP FeatureValue.
type featureValue struct {
	kind valueKind
	num  float64
	str  string
	b    bool
	arr  []float64
}

// parseFeatureValue decodes one JSON value into a featureValue, or
// returns a human-readable reason it is not a valid FeatureValue.
// null, objects, empty arrays, arrays containing non-numbers, and
// numbers outside float64 range are all rejected.
func parseFeatureValue(raw json.RawMessage) (featureValue, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return featureValue{}, errors.New("value is missing")
	}
	switch raw[0] {
	case 'n':
		return featureValue{}, errors.New("value must not be null")
	case 't', 'f':
		var b bool
		if err := json.Unmarshal(raw, &b); err != nil {
			return featureValue{}, errors.New("value is not a valid boolean")
		}
		return featureValue{kind: kindBoolean, b: b}, nil
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return featureValue{}, errors.New("value is not a valid string")
		}
		return featureValue{kind: kindString, str: s}, nil
	case '[':
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return featureValue{}, errors.New("value is not a valid array")
		}
		if len(items) == 0 {
			return featureValue{}, errors.New("number-array must contain at least one number")
		}
		arr := make([]float64, len(items))
		for i, it := range items {
			n, err := parseJSONNumber(it)
			if err != nil {
				return featureValue{}, fmt.Errorf("number-array element %d: %v", i, err)
			}
			arr[i] = n
		}
		return featureValue{kind: kindNumberArray, arr: arr}, nil
	case '{':
		return featureValue{}, errors.New("value must be a number, string, boolean, or array of numbers (objects are not allowed)")
	default:
		n, err := parseJSONNumber(raw)
		if err != nil {
			return featureValue{}, err
		}
		return featureValue{kind: kindNumber, num: n}, nil
	}
}

func parseJSONNumber(raw json.RawMessage) (float64, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || !(raw[0] == '-' || (raw[0] >= '0' && raw[0] <= '9')) {
		return 0, errors.New("value must be a number")
	}
	n, err := strconv.ParseFloat(string(raw), 64)
	if err != nil {
		return 0, errors.New("number is out of range")
	}
	return n, nil
}

// ---------------------------------------------------------------------
// Registered schemas (model_versions.feature_schema / prediction_schema)
//
// The Model Registry (apps/model-registry-service, Task 11) stores both
// columns verbatim as JSONB; the only format it and its tests produce is
// a flat object mapping field name → type name, e.g. {"age": "number"}.
// Ingestion consumes exactly that format and nothing else:
//
//	{"<field>": "<type>", ...}
//
// where <type> is one of the four HTTP FeatureValue variants: "number",
// "string", "boolean", "number-array". Every declared field is
// required. An absent prediction_schema is stored as SQL NULL by the
// registry (nullableJSONB) and means "no declared prediction schema".
// ---------------------------------------------------------------------

type fieldSpec struct {
	kind     valueKind
	required bool
}

type schemaSpec map[string]fieldSpec

func kindFromName(name string) (valueKind, bool) {
	switch name {
	case "number":
		return kindNumber, true
	case "string":
		return kindString, true
	case "boolean":
		return kindBoolean, true
	case "number-array":
		return kindNumberArray, true
	}
	return 0, false
}

// parseSchemaSpec returns (nil, nil) for an absent/null schema, meaning
// "no declared schema" (only legal for prediction_schema, which is
// nullable in migration 0005).
func parseSchemaSpec(raw json.RawMessage) (schemaSpec, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, errors.New("schema is not a JSON object")
	}
	spec := make(schemaSpec, len(entries))
	for name, entry := range entries {
		var typeName string
		if err := json.Unmarshal(entry, &typeName); err != nil {
			return nil, fmt.Errorf("field %q: type must be a string type name", name)
		}
		k, ok := kindFromName(typeName)
		if !ok {
			return nil, fmt.Errorf("field %q: unsupported type %q (expected number, string, boolean, or number-array)", name, typeName)
		}
		spec[name] = fieldSpec{kind: k, required: true}
	}
	return spec, nil
}

// ---------------------------------------------------------------------
// Request decoding (structural validation, before any schema lookup)
// ---------------------------------------------------------------------

// ingestRequest is a structurally valid POST /v1/predictions body with
// exactly one event. Values are parsed but not yet schema-checked.
type ingestRequest struct {
	ModelID        string
	ModelVersionID string
	Features       map[string]featureValue
	Prediction     map[string]featureValue
	GroundTruth    map[string]featureValue // nil when not supplied
}

type rawIngestRequest struct {
	ModelID        json.RawMessage `json:"model_id"`
	ModelVersionID json.RawMessage `json:"model_version_id"`
	Events         json.RawMessage `json:"events"`
}

type rawEvent struct {
	Features    json.RawMessage `json:"features"`
	Prediction  json.RawMessage `json:"prediction"`
	GroundTruth json.RawMessage `json:"ground_truth"`
}

func isNullOrAbsent(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) == 0 || string(raw) == "null"
}

func isJSONObject(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && raw[0] == '{'
}

// decodeIngestRequest parses and structurally validates the body.
// Unknown fields (including any client-supplied "tenant_id") are
// ignored, never trusted: the contract does not forbid additional
// properties, and tenant identity comes only from the Principal.
func decodeIngestRequest(body io.Reader) (*ingestRequest, []fieldError) {
	data, err := io.ReadAll(body)
	if err != nil {
		// http.MaxBytesReader surfaces an oversized body here.
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, []fieldError{{Field: "body", Message: fmt.Sprintf("request body exceeds the %d-byte limit", maxErr.Limit)}}
		}
		return nil, []fieldError{{Field: "body", Message: "request body could not be read"}}
	}
	if !json.Valid(data) {
		return nil, []fieldError{{Field: "body", Message: "request body must be valid JSON"}}
	}
	if !isJSONObject(data) {
		return nil, []fieldError{{Field: "body", Message: "request body must be a JSON object"}}
	}
	var raw rawIngestRequest
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, []fieldError{{Field: "body", Message: "request body must be valid JSON"}}
	}

	var errs []fieldError
	req := &ingestRequest{}
	req.ModelID, errs = requireUUIDField(raw.ModelID, "model_id", errs)
	req.ModelVersionID, errs = requireUUIDField(raw.ModelVersionID, "model_version_id", errs)

	var events []json.RawMessage
	switch {
	case isNullOrAbsent(raw.Events):
		errs = append(errs, fieldError{Field: "events", Message: "events is required"})
	case json.Unmarshal(raw.Events, &events) != nil:
		errs = append(errs, fieldError{Field: "events", Message: "events must be an array"})
	case len(events) != 1:
		errs = append(errs, fieldError{Field: "events", Message: fmt.Sprintf("events must contain exactly one event (got %d)", len(events))})
	default:
		errs = append(errs, decodeEvent(events[0], req)...)
	}

	if len(errs) > 0 {
		return nil, errs
	}
	return req, nil
}

func requireUUIDField(raw json.RawMessage, name string, errs []fieldError) (string, []fieldError) {
	if isNullOrAbsent(raw) {
		return "", append(errs, fieldError{Field: name, Message: name + " is required"})
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", append(errs, fieldError{Field: name, Message: name + " must be a string"})
	}
	if s == "" {
		return "", append(errs, fieldError{Field: name, Message: name + " is required"})
	}
	if !isValidUUID(s) {
		return "", append(errs, fieldError{Field: name, Message: name + " must be a valid UUID"})
	}
	// Canonical lowercase form (as PostgreSQL renders uuid::text), so the
	// published event, cache key and Kafka key never vary with client casing.
	return strings.ToLower(s), errs
}

func decodeEvent(raw json.RawMessage, req *ingestRequest) []fieldError {
	const p = "events[0]"
	if !isJSONObject(raw) {
		return []fieldError{{Field: p, Message: "event must be a JSON object"}}
	}
	var ev rawEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return []fieldError{{Field: p, Message: "event must be a JSON object"}}
	}

	var errs []fieldError
	var fe []fieldError
	req.Features, fe = decodeValueMap(ev.Features, p+".features", true, false)
	errs = append(errs, fe...)
	req.Prediction, fe = decodeValueMap(ev.Prediction, p+".prediction", true, true)
	errs = append(errs, fe...)
	if !isNullOrAbsent(ev.GroundTruth) {
		req.GroundTruth, fe = decodeValueMap(ev.GroundTruth, p+".ground_truth", true, true)
		errs = append(errs, fe...)
	}
	return errs
}

// decodeValueMap parses a {name: FeatureValue} object.
func decodeValueMap(raw json.RawMessage, path string, required, nonEmpty bool) (map[string]featureValue, []fieldError) {
	if isNullOrAbsent(raw) {
		if required {
			return nil, []fieldError{{Field: path, Message: "is required"}}
		}
		return nil, nil
	}
	if !isJSONObject(raw) {
		return nil, []fieldError{{Field: path, Message: "must be a JSON object"}}
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, []fieldError{{Field: path, Message: "must be a JSON object"}}
	}
	if nonEmpty && len(entries) == 0 {
		return nil, []fieldError{{Field: path, Message: "must contain at least one value"}}
	}
	out := make(map[string]featureValue, len(entries))
	var errs []fieldError
	for _, name := range sortedKeys(entries) {
		if name == "" {
			errs = append(errs, fieldError{Field: path, Message: "names must not be empty"})
			continue
		}
		v, err := parseFeatureValue(entries[name])
		if err != nil {
			errs = append(errs, fieldError{Field: path + "." + name, Message: err.Error()})
			continue
		}
		out[name] = v
	}
	return out, errs
}

// ---------------------------------------------------------------------
// Schema validation (after the model version's schema is resolved)
// ---------------------------------------------------------------------

// validateAgainstSchema checks values against spec: every value's name
// must be declared, its type must match exactly, and (when
// enforceRequired) every required declared field must be present.
func validateAgainstSchema(values map[string]featureValue, spec schemaSpec, path string, enforceRequired bool) []fieldError {
	var errs []fieldError
	for _, name := range sortedKeys(values) {
		fs, ok := spec[name]
		if !ok {
			errs = append(errs, fieldError{Field: path + "." + name, Message: "is not declared in the model version's schema"})
			continue
		}
		if got := values[name].kind; got != fs.kind {
			errs = append(errs, fieldError{Field: path + "." + name, Message: fmt.Sprintf("expected %s, got %s", fs.kind, got)})
		}
	}
	if enforceRequired {
		for _, name := range sortedKeys(spec) {
			if _, ok := values[name]; !ok && spec[name].required {
				errs = append(errs, fieldError{Field: path + "." + name, Message: "is required by the model version's schema"})
			}
		}
	}
	return errs
}

// errUnsupportedSchema marks a registered schema ingestion cannot
// interpret (the registry accepts any JSON object).
var errUnsupportedSchema = errors.New("unsupported registered schema")

// parseVersionSchemas returns a version's feature and prediction schemas
// (the latter nil when the version declares none).
func parseVersionSchemas(s *ModelVersionSchema) (feat, pred schemaSpec, err error) {
	if feat, err = parseSchemaSpec(s.FeatureSchema); err != nil {
		return nil, nil, fmt.Errorf("%w: feature_schema: %v", errUnsupportedSchema, err)
	}
	if feat == nil {
		return nil, nil, fmt.Errorf("%w: feature_schema is missing", errUnsupportedSchema)
	}
	if pred, err = parseSchemaSpec(s.PredictionSchema); err != nil {
		return nil, nil, fmt.Errorf("%w: prediction_schema: %v", errUnsupportedSchema, err)
	}
	return feat, pred, nil
}

// validateEvent applies the resolved model-version schema:
//
//   - features: validated against feature_schema (declared names only,
//     exact types, required fields present).
//   - prediction: validated against prediction_schema the same way; if
//     the version has no prediction_schema (nullable column), any
//     non-empty map of valid FeatureValues is accepted.
//   - ground_truth (optional): labels describe the true value of the
//     prediction outputs, so when prediction_schema exists each label
//     must be a declared prediction field with the same type; partial
//     labels are allowed (required-ness is not enforced).
func validateEvent(req *ingestRequest, s *ModelVersionSchema) ([]fieldError, error) {
	featSpec, predSpec, err := parseVersionSchemas(s)
	if err != nil {
		return nil, err
	}

	var errs []fieldError
	errs = append(errs, validateAgainstSchema(req.Features, featSpec, "events[0].features", true)...)
	if predSpec != nil {
		errs = append(errs, validateAgainstSchema(req.Prediction, predSpec, "events[0].prediction", true)...)
		if req.GroundTruth != nil {
			errs = append(errs, validateAgainstSchema(req.GroundTruth, predSpec, "events[0].ground_truth", false)...)
		}
	}
	return errs, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
