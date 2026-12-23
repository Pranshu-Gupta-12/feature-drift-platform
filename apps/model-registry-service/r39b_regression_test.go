package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Task 39B (ADR-0030): regression targets, and no reprocessing against a
// rolling baseline.

func TestR39B_RegressionTarget(t *testing.T) {
	srv, _, modelID := r27Server(t)
	pred := json.RawMessage(r27PredSchema)
	code, v, body := createWithSpec(t, srv, modelID, pred, json.RawMessage(`{"targets":[{"label":"fraud_score","task":"regression"}]}`))
	if code != http.StatusCreated || string(v.PerformanceSpec) != `{"targets":[{"label":"fraud_score","task":"regression"}]}` {
		t.Fatalf("%d %s", code, body)
	}
	for spec, want := range map[string]string{
		`{"targets":[{"label":"is_fraud","task":"regression"}]}`:                          "number output",
		`{"targets":[{"label":"segment","task":"regression"}]}`:                           "number output",
		`{"targets":[{"label":"fraud_score","task":"regression","threshold":1}]}`:         "only label and task",
		`{"targets":[{"label":"fraud_score","task":"regression","score":"fraud_score"}]}`: "only label and task",
		`{"targets":[{"label":"fraud_score","task":"ranking"}]}`:                          "binary, multiclass, regression",
	} {
		if code, _, body := createWithSpec(t, srv, modelID, pred, json.RawMessage(spec)); code != http.StatusBadRequest || !strings.Contains(body, want) {
			t.Errorf("%s: %d %s", spec, code, body)
		}
	}
}

func TestR39B_ReprocessNeedsAStaticBaseline(t *testing.T) {
	f := newReprocessFixture(t, ownerPrincipal(testTenantA))
	s := f.repo.reprocess()
	b := s.baselines[f.readyBaseline]
	b.rolling = true
	s.baselines[f.readyBaseline] = b
	yesterday := time.Now().UTC().AddDate(0, 0, -1).Format(dayLayout)
	rec := doJSON(t, f.srv, http.MethodPost, "/v1/models/"+f.modelID+"/versions/"+f.versionID+"/reprocess",
		map[string]string{"baseline_id": f.readyBaseline, "from": yesterday, "to": yesterday})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "static baseline") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}
