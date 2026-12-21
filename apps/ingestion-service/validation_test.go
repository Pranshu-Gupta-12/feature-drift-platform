package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseFeatureValue(t *testing.T) {
	valid := map[string]valueKind{
		`42`: kindNumber, `-1.5e3`: kindNumber, `0`: kindNumber,
		`"IN"`: kindString, `""`: kindString,
		`true`: kindBoolean, `false`: kindBoolean,
		`[0.1, 2, -3]`: kindNumberArray,
	}
	for raw, want := range valid {
		v, err := parseFeatureValue(json.RawMessage(raw))
		if err != nil || v.kind != want {
			t.Errorf("%s: got (%v, %v), want kind %v", raw, v.kind, err, want)
		}
	}
	invalid := []string{`null`, `{"a":1}`, `[]`, `[1,"x"]`, `[1,null]`, `[[1]]`, `1e400`, ``}
	for _, raw := range invalid {
		if _, err := parseFeatureValue(json.RawMessage(raw)); err == nil {
			t.Errorf("%q: expected error", raw)
		}
	}
}

func TestParseSchemaSpec(t *testing.T) {
	spec, err := parseSchemaSpec(json.RawMessage(`{"a":"number","b":"string","c":"boolean","d":"number-array"}`))
	if err != nil {
		t.Fatal(err)
	}
	if spec["a"] != (fieldSpec{kindNumber, true}) || spec["b"] != (fieldSpec{kindString, true}) ||
		spec["c"] != (fieldSpec{kindBoolean, true}) || spec["d"] != (fieldSpec{kindNumberArray, true}) {
		t.Fatalf("unexpected spec %+v", spec)
	}
	if s, err := parseSchemaSpec(json.RawMessage(`null`)); s != nil || err != nil {
		t.Fatal("JSON null schema should mean 'no schema'")
	}
	if s, err := parseSchemaSpec(nil); s != nil || err != nil {
		t.Fatal("SQL NULL schema should mean 'no schema'")
	}
	// Formats the Model Registry never produces are rejected, not guessed at.
	for _, bad := range []string{`{"a":"float"}`, `{"a":5}`, `{"a":{"type":"number"}}`, `[1]`} {
		if _, err := parseSchemaSpec(json.RawMessage(bad)); err == nil {
			t.Errorf("%s: expected error", bad)
		}
	}
}

// TestSchemaCompatibility_ModelRegistryFormat uses the exact schema
// payloads Task 11's Model Registry creates (apps/model-registry-service
// handlers_test.go / integration_test.go), plus PostgreSQL's jsonb text
// rendering of them, and the registry's {} default and SQL-NULL
// prediction_schema.
func TestSchemaCompatibility_ModelRegistryFormat(t *testing.T) {
	for _, raw := range []string{`{"age":"number"}`, `{"age": "number"}`, `{"x":"number"}`, `{"a":"number"}`} {
		spec, err := parseSchemaSpec(json.RawMessage(raw))
		if err != nil || len(spec) != 1 {
			t.Fatalf("registry fixture %s: (%v, %v)", raw, spec, err)
		}
	}
	s := &ModelVersionSchema{ModelVersionID: versionA, ModelID: modelA, FeatureSchema: json.RawMessage(`{"age": "number"}`), PredictionSchema: nil}
	req := decodeOK(t, withEvent(map[string]interface{}{"features": map[string]interface{}{"age": 31}, "prediction": map[string]interface{}{"churn": 0.2}}))
	if errs, err := validateEvent(req, s); err != nil || len(errs) != 0 {
		t.Fatalf("registry-format version rejected: (%+v, %v)", errs, err)
	}
	req = decodeOK(t, withEvent(map[string]interface{}{"features": map[string]interface{}{"age": "31"}, "prediction": map[string]interface{}{"churn": 0.2}}))
	if errs, _ := validateEvent(req, s); !hasFieldError(errs, "events[0].features.age", "expected number, got string") {
		t.Fatalf("type mismatch not caught: %+v", errs)
	}
	// Registry default when feature_schema is absent: {} → no features declared.
	s.FeatureSchema = json.RawMessage(`{}`)
	req = decodeOK(t, withEvent(map[string]interface{}{"features": map[string]interface{}{}, "prediction": map[string]interface{}{"churn": 0.2}}))
	if errs, err := validateEvent(req, s); err != nil || len(errs) != 0 {
		t.Fatalf("empty registry schema: (%+v, %v)", errs, err)
	}
}

func decodeOK(t *testing.T, body map[string]interface{}) *ingestRequest {
	t.Helper()
	req, errs := decodeIngestRequest(strings.NewReader(mustJSON(t, body)))
	if len(errs) > 0 {
		t.Fatalf("decode errors: %+v", errs)
	}
	return req
}

func withEvent(ev map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{"model_id": modelA, "model_version_id": versionA, "events": []interface{}{ev}}
}

func baseFeatures() map[string]interface{} {
	return map[string]interface{}{"age": 30, "country": "IN", "is_member": false, "embedding": []float64{1, 2, 3}}
}

func TestValidateEvent(t *testing.T) {
	schema := schemaFixture(versionA, modelA)
	type tc struct {
		name  string
		event map[string]interface{}
		field string
		msg   string // "" = expect valid
	}
	feat := func(mut func(m map[string]interface{})) map[string]interface{} {
		m := baseFeatures()
		mut(m)
		return m
	}
	pred := map[string]interface{}{"score": 0.5, "label": "approve"}
	cases := []tc{
		{"valid features+prediction", map[string]interface{}{"features": baseFeatures(), "prediction": pred}, "", ""},
		{"invalid feature value (null)", map[string]interface{}{"features": feat(func(m map[string]interface{}) { m["age"] = nil }), "prediction": pred}, "events[0].features.age", "null"},
		{"invalid feature value (object)", map[string]interface{}{"features": feat(func(m map[string]interface{}) { m["age"] = map[string]int{"x": 1} }), "prediction": pred}, "events[0].features.age", "objects are not allowed"},
		{"missing required feature", map[string]interface{}{"features": feat(func(m map[string]interface{}) { delete(m, "country") }), "prediction": pred}, "events[0].features.country", "required"},
		{"wrong feature type", map[string]interface{}{"features": feat(func(m map[string]interface{}) { m["is_member"] = "yes" }), "prediction": pred}, "events[0].features.is_member", "expected boolean, got string"},
		{"wrong embedding type", map[string]interface{}{"features": feat(func(m map[string]interface{}) { m["embedding"] = 3 }), "prediction": pred}, "events[0].features.embedding", "expected number-array, got number"},
		{"undeclared feature", map[string]interface{}{"features": feat(func(m map[string]interface{}) { m["zip"] = "600001" }), "prediction": pred}, "events[0].features.zip", "not declared"},
		{"invalid prediction value", map[string]interface{}{"features": baseFeatures(), "prediction": map[string]interface{}{"score": []interface{}{}, "label": "a"}}, "events[0].prediction.score", "at least one"},
		{"wrong prediction type", map[string]interface{}{"features": baseFeatures(), "prediction": map[string]interface{}{"score": "high", "label": "a"}}, "events[0].prediction.score", "expected number, got string"},
		{"missing prediction field", map[string]interface{}{"features": baseFeatures(), "prediction": map[string]interface{}{"score": 1}}, "events[0].prediction.label", "required"},
		{"empty prediction", map[string]interface{}{"features": baseFeatures(), "prediction": map[string]interface{}{}}, "events[0].prediction", "at least one"},
		{"valid ground truth (partial)", map[string]interface{}{"features": baseFeatures(), "prediction": pred, "ground_truth": map[string]interface{}{"label": "deny"}}, "", ""},
		{"null ground truth = absent", map[string]interface{}{"features": baseFeatures(), "prediction": pred, "ground_truth": nil}, "", ""},
		{"ground truth wrong type", map[string]interface{}{"features": baseFeatures(), "prediction": pred, "ground_truth": map[string]interface{}{"label": 1}}, "events[0].ground_truth.label", "expected string, got number"},
		{"ground truth undeclared label", map[string]interface{}{"features": baseFeatures(), "prediction": pred, "ground_truth": map[string]interface{}{"other": 1}}, "events[0].ground_truth.other", "not declared"},
		{"ground truth empty", map[string]interface{}{"features": baseFeatures(), "prediction": pred, "ground_truth": map[string]interface{}{}}, "events[0].ground_truth", "at least one"},
		{"ground truth not object", map[string]interface{}{"features": baseFeatures(), "prediction": pred, "ground_truth": "deny"}, "events[0].ground_truth", "JSON object"},
		{"ground truth invalid value", map[string]interface{}{"features": baseFeatures(), "prediction": pred, "ground_truth": map[string]interface{}{"label": nil}}, "events[0].ground_truth.label", "null"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req, errs := decodeIngestRequest(strings.NewReader(mustJSON(t, withEvent(c.event))))
			if len(errs) == 0 {
				var err error
				errs, err = validateEvent(req, schema)
				if err != nil {
					t.Fatal(err)
				}
			}
			if c.msg == "" {
				if len(errs) != 0 {
					t.Fatalf("expected valid, got %+v", errs)
				}
				return
			}
			if !hasFieldError(errs, c.field, c.msg) {
				t.Fatalf("want error on %q containing %q, got %+v", c.field, c.msg, errs)
			}
		})
	}
}

func TestValidateEvent_NoPredictionSchemaAcceptsAnyValidValues(t *testing.T) {
	s := schemaFixture(versionA, modelA)
	s.PredictionSchema = nil
	req := decodeOK(t, withEvent(map[string]interface{}{
		"features": baseFeatures(), "prediction": map[string]interface{}{"anything": []float64{1}}, "ground_truth": map[string]interface{}{"y": true},
	}))
	errs, err := validateEvent(req, s)
	if err != nil || len(errs) != 0 {
		t.Fatalf("got (%+v, %v)", errs, err)
	}
}

func TestValidateEvent_UnsupportedSchema(t *testing.T) {
	s := schemaFixture(versionA, modelA)
	s.FeatureSchema = json.RawMessage(`{"age":"int64"}`)
	req := decodeOK(t, withEvent(map[string]interface{}{"features": map[string]interface{}{"age": 1}, "prediction": map[string]interface{}{"score": 1, "label": "x"}}))
	if _, err := validateEvent(req, s); err == nil {
		t.Fatal("expected unsupported-schema error")
	}
}
