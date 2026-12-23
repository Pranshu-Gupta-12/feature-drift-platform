package main

// Task 27 (ADR-0017, owner decision C3): a model version's optional
// performance_spec says what the nightly batch job compares for concept
// drift. It is validated against the version's prediction_schema and
// stored normalized (defaults filled in), so the batch worker reads one
// shape only.

import (
	"bytes"
	"encoding/json"
	"fmt"
)

const (
	taskBinary     = "binary"
	taskMulticlass = "multiclass"
	taskRegression = "regression" // Task 39B (ADR-0030)
	maxSpecTargets = 16
	maxSpecName    = 256
)

// PerformanceTarget is one entry of performance_spec.targets (openapi
// PerformanceTarget). Positive is a JSON boolean or string.
type PerformanceTarget struct {
	Label     string          `json:"label"`
	Task      string          `json:"task"`
	Score     string          `json:"score,omitempty"`
	Positive  json.RawMessage `json:"positive,omitempty"`
	Threshold *float64        `json:"threshold,omitempty"`
}

// PerformanceSpec is openapi PerformanceSpec.
type PerformanceSpec struct {
	Targets []PerformanceTarget `json:"targets"`
}

// isJSONNull reports whether raw is the JSON literal null.
func isJSONNull(raw json.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == "null"
}

// normalizePerformanceSpec validates raw against predictionSchema (a JSON
// object mapping output names to types, or empty) and returns the
// normalized spec. Errors use the given field prefix.
func normalizePerformanceSpec(raw, predictionSchema json.RawMessage, field string) (json.RawMessage, []fieldError) {
	fail := func(msg string) (json.RawMessage, []fieldError) {
		return nil, []fieldError{{Field: field, Message: msg}}
	}
	if !json.Valid(raw) || !isJSONObject(raw) {
		return fail(field + " must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var spec PerformanceSpec
	if err := dec.Decode(&spec); err != nil {
		return fail(field + " has an unknown or mistyped field (allowed: targets[].label, task, score, positive, threshold)")
	}
	if len(spec.Targets) == 0 || len(spec.Targets) > maxSpecTargets {
		return fail(fmt.Sprintf("%s.targets must have 1 to %d entries", field, maxSpecTargets))
	}
	outputs := map[string]string{}
	if len(predictionSchema) == 0 || isJSONNull(predictionSchema) {
		return fail(field + " requires the version's prediction_schema")
	}
	if err := json.Unmarshal(predictionSchema, &outputs); err != nil {
		return fail(field + " requires a prediction_schema that maps output names to types")
	}
	var errs []fieldError
	seen := map[string]bool{}
	for i := range spec.Targets {
		tg := &spec.Targets[i]
		p := fmt.Sprintf("%s.targets[%d]", field, i)
		bad := func(sub, msg string) { errs = append(errs, fieldError{Field: p + sub, Message: msg}) }
		if tg.Label == "" || len(tg.Label) > maxSpecName {
			bad(".label", "label must be 1 to 256 bytes")
			continue
		}
		if seen[tg.Label] {
			bad(".label", "label must be unique across targets")
		}
		seen[tg.Label] = true
		labelType, declared := outputs[tg.Label]
		if !declared {
			bad(".label", "label must be a declared prediction_schema output")
			continue
		}
		switch tg.Task {
		case taskBinary:
			if labelType != "boolean" && labelType != "string" {
				bad(".label", "a binary target's label must be a boolean or string output")
				continue
			}
			if len(tg.Positive) == 0 || isJSONNull(tg.Positive) {
				if labelType == "string" {
					bad(".positive", "positive is required for a string label")
					continue
				}
				tg.Positive = json.RawMessage("true")
			}
			var pb bool
			var ps string
			switch {
			case labelType == "boolean" && json.Unmarshal(tg.Positive, &pb) == nil:
			case labelType == "string" && json.Unmarshal(tg.Positive, &ps) == nil && ps != "":
			default:
				bad(".positive", "positive must have the label's type ("+labelType+")")
				continue
			}
			if tg.Score != "" {
				if t, ok := outputs[tg.Score]; !ok || t != "number" {
					bad(".score", "score must be a declared number output")
					continue
				}
				if tg.Score == tg.Label {
					bad(".score", "score must differ from label")
					continue
				}
			}
			if tg.Threshold == nil {
				v := 0.5
				tg.Threshold = &v
			}
			if *tg.Threshold < 0 || *tg.Threshold > 1 {
				bad(".threshold", "threshold must be between 0 and 1")
				continue
			}
		case taskMulticlass:
			if labelType != "string" {
				bad(".label", "a multiclass target's label must be a string output")
				continue
			}
			if tg.Score != "" || len(tg.Positive) > 0 || tg.Threshold != nil {
				bad("", "a multiclass target takes only label and task")
				continue
			}
		case taskRegression:
			if labelType != "number" {
				bad(".label", "a regression target's label must be a number output")
				continue
			}
			if tg.Score != "" || len(tg.Positive) > 0 || tg.Threshold != nil {
				bad("", "a regression target takes only label and task")
				continue
			}
		default:
			bad(".task", "task must be one of: binary, multiclass, regression")
		}
	}
	if len(errs) > 0 {
		return nil, errs
	}
	out, err := json.Marshal(spec)
	if err != nil {
		return fail(field + " could not be encoded")
	}
	return out, nil
}

// specInvalidError carries validation errors found inside a repository
// transaction (PATCH validates against the stored prediction_schema).
type specInvalidError struct{ errs []fieldError }

func (e *specInvalidError) Error() string { return "performance_spec is invalid" }
