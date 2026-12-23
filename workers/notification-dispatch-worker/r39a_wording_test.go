package main

// Task 39A (ADR-0029): an accuracy alert's e-mail names the label and the
// prediction day; a data-drift e-mail keeps its text.

import (
	"strings"
	"testing"
)

func TestR39A_EmailWording(t *testing.T) {
	at, bad, v := "2026-12-19T00:00:00Z", "not a time", 0.5
	ev := &dispatchEvent{NotificationID: "n"}
	body := func(feature, metric string, occurred *string) string {
		return emailBody(ev, alertSnapshot{FeatureName: feature, MetricType: metric, Threshold: &v, ObservedValue: &v,
			ConsecutiveBreachCount: 2, Severity: "critical", Status: "escalated", OccurredAt: occurred, EventID: "e"})
	}
	drift := body("age", "psi", &at)
	want := "A drift alert was triggered.\n\nSeverity: critical\nStatus: escalated\nAlert: \nAlert rule: \nModel: \nModel version: \n" +
		"Feature: age\nMetric: psi\nThreshold: 0.5\nObserved value: 0.5\nConsecutive breaches: 2\nOccurred at: 2026-12-19T00:00:00Z\n" +
		"Event: e\nNotification: n\nSchema version: 1\n"
	if drift != want {
		t.Fatalf("data-drift text changed:\n%s", drift)
	}
	for _, metric := range []string{"accuracy", "macro_f1", "label_count", "cusum_accuracy", "mae", "bias", "cusum_rmse"} {
		got := body("is_fraud", metric, &at)
		if !strings.Contains(got, "\nLabel: is_fraud\n") || !strings.Contains(got, "\nDay: 2026-12-18\n") ||
			strings.Contains(got, "Feature:") || strings.Contains(got, "Occurred at:") {
			t.Errorf("%s:\n%s", metric, got)
		}
	}
	if got := body("is_fraud", "accuracy", &bad); !strings.Contains(got, "\nDay: not a time\n") {
		t.Errorf("unparsable time:\n%s", got)
	}
	if got := body("is_fraud", "accuracy", nil); !strings.Contains(got, "\nDay: n/a\n") {
		t.Errorf("missing time:\n%s", got)
	}
	if isConceptMetric("ks") || isConceptMetric("") || !isConceptMetric("ece") {
		t.Error("isConceptMetric")
	}
}
