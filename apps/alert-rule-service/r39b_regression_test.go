package main

import "testing"

// Task 39B (ADR-0030): rules on a regression target.
func TestR39B_RegressionRules(t *testing.T) {
	spec := []byte(`{"targets":[{"label":"price","task":"regression"},{"label":"is_fraud","task":"binary","positive":true}]}`)
	for metric, ok := range map[string]bool{"mae": true, "rmse": true, "bias": true, "label_count": true, "cusum_mae": true, "cusum_rmse": true,
		"accuracy": false, "macro_f1": false, "cusum_accuracy": false} {
		if fe := checkRuleTarget(nil, spec, "price", metric); (fe == nil) != ok {
			t.Errorf("price %s: %v, want ok=%v", metric, fe, ok)
		}
	}
	for _, metric := range []string{"mae", "rmse", "bias", "cusum_mae"} {
		if checkRuleTarget(nil, spec, "is_fraud", metric) == nil {
			t.Errorf("%s accepted for a binary target", metric)
		}
	}
	if conceptMetric("cusum_bias") || conceptMetric("cusum_label_count") {
		t.Error("a CUSUM that is never computed is accepted")
	}
	for _, c := range []struct {
		metric string
		v      float64
		ok     bool
	}{{"mae", 1500, true}, {"rmse", 0, true}, {"mae", -1, false}, {"bias", -20, true}, {"bias", 20, true}, {"cusum_rmse", 5, true}, {"cusum_rmse", -1, false}} {
		if thresholdInDomain(c.metric, c.v) != c.ok {
			t.Errorf("%s %v: want %v", c.metric, c.v, c.ok)
		}
	}
	// a bias alert may look for guesses that are too low
	if !criticalThresholdFits("bias", "lt", -10, -20) || criticalThresholdFits("bias", "lt", -10, -5) {
		t.Error("critical threshold of a negative bias")
	}
}
