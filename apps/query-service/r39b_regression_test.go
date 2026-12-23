package main

import "testing"

// Task 39B (ADR-0030): the regression metrics are daily concept metrics.
func TestR39B_RegressionMetricNames(t *testing.T) {
	for _, m := range []string{"mae", "rmse", "bias", "cusum_mae", "cusum_rmse"} {
		if !conceptMetricTypes[m] {
			t.Errorf("%s is not queryable", m)
		}
	}
	if conceptMetricTypes["cusum_bias"] {
		t.Error("cusum_bias is never computed")
	}
}
