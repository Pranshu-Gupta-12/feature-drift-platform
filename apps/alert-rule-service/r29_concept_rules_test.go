package main

// Task 29 (ADR-0019, owner decisions M3, M5): concept-drift rules. The label
// must be a performance_spec target, the metric must suit the target's task
// (and score), thresholds lie in the metric's domain, and concept rules take
// suppression in days only (stream rules keep minutes and hours).

import (
	"net/http"
	"testing"
)

// performanceSpecA: is_fraud binary with a score, segment multiclass, approved binary without a score.
const performanceSpecA = `{"targets":[{"label":"is_fraud","task":"binary","score":"fraud_score","positive":true,"threshold":0.5},` +
	`{"label":"segment","task":"multiclass"},{"label":"approved","task":"binary","positive":true,"threshold":0.5}]}`

func TestConceptRules_TargetAndMetric(t *testing.T) {
	for _, c := range []struct {
		label, metric, field string // field "" = valid
	}{
		{"is_fraud", "accuracy", ""}, {"is_fraud", "auc", ""}, {"is_fraud", "brier", ""}, {"is_fraud", "ece", ""},
		{"is_fraud", "f1", ""}, {"is_fraud", "label_count", ""}, {"is_fraud", "cusum_accuracy", ""}, {"is_fraud", "cusum_auc", ""},
		{"segment", "macro_f1", ""}, {"segment", "cusum_macro_f1", ""}, {"segment", "accuracy", ""},
		{"approved", "f1", ""},
		{"approved", "auc", "metric_type"}, {"approved", "cusum_brier", "metric_type"}, // no score
		{"segment", "f1", "metric_type"}, {"is_fraud", "macro_f1", "metric_type"},
		{"nope", "accuracy", "feature_name"}, {"age", "accuracy", "feature_name"}, // a feature is not a target
	} {
		fe := checkConceptTarget([]byte(performanceSpecA), c.label, c.metric)
		switch {
		case c.field == "" && fe != nil:
			t.Errorf("%s/%s: %v", c.label, c.metric, fe)
		case c.field != "" && (fe == nil || fe.Field != c.field):
			t.Errorf("%s/%s: %v, want an error on %s", c.label, c.metric, fe, c.field)
		}
	}
	if fe := checkConceptTarget(nil, "is_fraud", "accuracy"); fe == nil || fe.Field != "feature_name" {
		t.Errorf("no spec: %v", fe)
	}
	// stream metrics still name features
	if fe := checkRuleTarget([]byte(`{"age":"number"}`), []byte(performanceSpecA), "age", "psi"); fe != nil {
		t.Errorf("stream rule: %v", fe)
	}
	if fe := checkRuleTarget([]byte(`{"age":"number"}`), []byte(performanceSpecA), "is_fraud", "psi"); fe == nil {
		t.Error("a label accepted as a feature for psi")
	}
}

func TestConceptRules_DomainsAndSuppression(t *testing.T) {
	for m, ok := range map[string]map[float64]bool{
		"accuracy":       {0: true, 0.8: true, 1: true, 1.1: false, -0.1: false},
		"brier":          {0.25: true, 2: false},
		"label_count":    {0: true, 1e6: true, -1: false},
		"cusum_accuracy": {5: true, 50: true, -1: false},
	} {
		for v, want := range ok {
			if got := thresholdInDomain(m, v); got != want {
				t.Errorf("%s %v: %v, want %v", m, v, got, want)
			}
		}
	}
	s := func(v string) *string { return &v }
	for _, c := range []struct {
		metric string
		w      *string
		ok     bool
	}{
		{"accuracy", nil, true}, {"accuracy", s("7d"), true}, {"accuracy", s("1d"), true}, {"accuracy", s("30d"), true},
		{"accuracy", s("31d"), false}, {"accuracy", s("0d"), false}, {"accuracy", s("24h"), false}, {"cusum_f1", s("90m"), false},
		{"psi", s("1h"), true}, {"psi", s("7d"), false}, {"psi", nil, true},
	} {
		if got := suppressionFits(c.metric, c.w); got != c.ok {
			t.Errorf("%s %v: %v, want %v", c.metric, c.w, got, c.ok)
		}
	}
}

func TestConceptRules_ThroughTheHandlers(t *testing.T) {
	e := newAPI(t)
	tok := e.iss.token(t, tenantA, "owner")
	path := rulesPath(modelA, versionA)
	ok := map[string]interface{}{"feature_name": "is_fraud", "metric_type": "accuracy", "threshold": 0.8, "comparison": "lt", "suppression_window": "7d"}
	rule := e.createRule(t, tok, ok)
	e.createRule(t, tok, map[string]interface{}{"feature_name": "is_fraud", "metric_type": "cusum_accuracy", "threshold": 5.0, "comparison": "gte"})
	for name, body := range map[string]map[string]interface{}{
		"hours for a concept rule": {"feature_name": "is_fraud", "metric_type": "accuracy", "threshold": 0.8, "comparison": "lt", "suppression_window": "24h"},
		"days for a stream rule":   {"feature_name": "age", "metric_type": "psi", "threshold": 0.2, "comparison": "gt", "suppression_window": "7d"},
		"accuracy above 1":         {"feature_name": "is_fraud", "metric_type": "accuracy", "threshold": 1.5, "comparison": "lt"},
		"not a target":             {"feature_name": "age", "metric_type": "accuracy", "threshold": 0.8, "comparison": "lt"},
		"unsuited metric":          {"feature_name": "segment", "metric_type": "auc", "threshold": 0.8, "comparison": "lt"},
	} {
		if r := e.do(t, http.MethodPost, path, tok, body); r.code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, r.code, r.body)
		}
	}
	// PATCH: days only for the concept rule
	if r := e.do(t, http.MethodPatch, rulePath(modelA, versionA, rule.ID), tok, map[string]interface{}{"suppression_window": "2h"}); r.code != http.StatusBadRequest {
		t.Errorf("patch hours: %d %s", r.code, r.body)
	}
	if r := e.do(t, http.MethodPatch, rulePath(modelA, versionA, rule.ID), tok, map[string]interface{}{"suppression_window": "14d"}); r.code != http.StatusOK {
		t.Errorf("patch days: %d %s", r.code, r.body)
	}
	// a stream rule refuses days on PATCH (the stored metric decides)
	stream := e.createRule(t, tok, map[string]interface{}{"feature_name": "age", "metric_type": "psi", "threshold": 0.2, "comparison": "gt"})
	if r := e.do(t, http.MethodPatch, rulePath(modelA, versionA, stream.ID), tok, map[string]interface{}{"suppression_window": "1d"}); r.code != http.StatusBadRequest {
		t.Errorf("stream patch days: %d %s", r.code, r.body)
	}
	// a version without a performance_spec takes no concept rule
	tokB := e.iss.token(t, tenantB, "owner")
	if r := e.do(t, http.MethodPost, rulesPath(modelB, versionB), tokB, ok); r.code != http.StatusBadRequest {
		t.Errorf("no spec: %d %s", r.code, r.body)
	}
}
