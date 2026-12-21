package main

// Task 27 (ADR-0017): concept-drift metric names on the drift endpoint.

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestParseDriftQuery_ConceptMetricsNeedDaily(t *testing.T) {
	for _, m := range []string{"accuracy", "f1", "auc", "brier", "ece", "macro_f1", "label_count",
		"cusum_accuracy", "cusum_f1", "cusum_auc", "cusum_brier", "cusum_ece", "cusum_macro_f1"} {
		q, errs := parseDriftQuery("resolution=1d&metric_type=" + m)
		if errs != nil || len(q.Metrics) != 1 || q.Metrics[0] != m {
			t.Fatalf("%s at 1d: %+v %v", m, q, errs)
		}
		for _, r := range []string{"", "&resolution=5m", "&resolution=1h"} {
			_, errs := parseDriftQuery("metric_type=" + m + r)
			if len(errs) != 1 || errs[0].Field != paramMetricType || errs[0].Message != msgConceptNeedsDaily {
				t.Fatalf("%s%s: %v", m, r, errs)
			}
		}
	}
	// data-drift metrics still work at every resolution, alone or mixed at 1d
	if _, errs := parseDriftQuery("metric_type=psi&metric_type=auc&resolution=1d"); errs != nil {
		t.Fatalf("mixed at 1d: %v", errs)
	}
	if _, errs := parseDriftQuery("metric_type=cusum_psi&resolution=1d"); len(errs) != 1 || errs[0].Message != msgMetricValue {
		t.Fatalf("unknown cusum name: %v", errs)
	}
}

func TestDrift_ConceptMetricsFromRollups(t *testing.T) {
	h := newHarness(t, oidcPrincipal("viewer"))
	d := fixedNow.Add(-48 * time.Hour).Truncate(24 * time.Hour)
	h.metrics.rows = []metricRow{{ModelVersionID: versionA, FeatureName: "is_fraud", MetricType: "auc", ComputedBy: "batch",
		WindowStart: d, WindowEnd: d.Add(24 * time.Hour), Value: 0.87, SampleCount: 120}}
	code, _, body := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA)+"?resolution=1d&window=7d&metric_type=auc", nil)
	if code != 200 || !strings.Contains(body, `"auc"`) || !strings.Contains(body, "is_fraud") {
		t.Fatalf("status = %d body = %s", code, body)
	}
	code, _, body = do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA)+"?metric_type=auc", nil)
	if code != 400 || !strings.Contains(body, "resolution=1d") {
		t.Fatalf("5m: status = %d body = %s", code, body)
	}
}
