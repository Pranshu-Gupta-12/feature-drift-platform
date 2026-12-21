package main

// Task 29 (ADR-0019): concept-drift rules on the real database through the
// service login: the label is checked against the stored performance_spec
// (migration 0028), the rule is stored and audited like any rule, and a
// version without a spec takes none. Skips without PostgreSQL.

import (
	"context"
	"net/http"
	"testing"
)

func TestIntegration_ConceptRules(t *testing.T) {
	e := newIT(t)
	s := seed(t, e.pool)
	if _, err := e.owner.Exec(context.Background(), `UPDATE model_versions SET performance_spec = $1::jsonb WHERE id = $2::uuid`,
		performanceSpecA, s.version); err != nil {
		t.Fatal(err)
	}
	tok := e.iss.token(t, s.tenant, "ml_engineer")
	a := e.create(t, s, tok, map[string]interface{}{"feature_name": "is_fraud", "metric_type": "accuracy", "threshold": 0.8,
		"comparison": "lt", "suppression_window": "7d"})
	row, ok := e.readRule(t, s.tenant, a.ID)
	if !ok || row.feature != "is_fraud" || row.metric != "accuracy" || row.suppression == nil || *row.suppression != "7d" {
		t.Fatalf("stored concept rule: %+v (found=%v)", row, ok)
	}
	if rows := e.auditRows(t, s.tenant, a.ID); len(rows) != 1 || rows[0].Action != "alert_rule.created" {
		t.Fatalf("audit: %+v", rows)
	}
	e.create(t, s, tok, map[string]interface{}{"feature_name": "is_fraud", "metric_type": "cusum_accuracy", "threshold": 5.0, "comparison": "gte"})
	for name, body := range map[string]map[string]interface{}{
		"not a target": {"feature_name": "age", "metric_type": "accuracy", "threshold": 0.8, "comparison": "lt"},
		"hours":        {"feature_name": "is_fraud", "metric_type": "accuracy", "threshold": 0.8, "comparison": "lt", "suppression_window": "24h"},
		"unsuited":     {"feature_name": "segment", "metric_type": "auc", "threshold": 0.8, "comparison": "lt"},
	} {
		if r := e.do(t, http.MethodPost, rulesPath(s.model, s.version), tok, body); r.code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, r.code, r.body)
		}
	}
	// the deprecated version has no performance_spec
	if r := e.do(t, http.MethodPost, rulesPath(s.model, s.deprecated), tok, map[string]interface{}{
		"feature_name": "is_fraud", "metric_type": "accuracy", "threshold": 0.8, "comparison": "lt"}); r.code != http.StatusBadRequest {
		t.Errorf("no spec: %d %s", r.code, r.body)
	}
}
