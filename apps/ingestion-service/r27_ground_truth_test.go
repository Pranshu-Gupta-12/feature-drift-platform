package main

// Task 27 (ADR-0017): POST /v1/ground-truth.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/feature-drift-platform/apps/ingestion-service/gen/eventsv1"
)

const predictionEventA = "5e5e5e5e-5e5e-4e5e-8e5e-5e5e5e5e5e5e"

func newLabelEnv(t *testing.T) (*testEnv, *fakePublisher) {
	t.Helper()
	env := newTestEnv(t)
	labels := &fakePublisher{}
	env.handlers.labels = labels
	return env, labels
}

func validLabelBody(modelID, versionID string) map[string]interface{} {
	return map[string]interface{}{
		"model_id":         modelID,
		"model_version_id": versionID,
		"event_id":         predictionEventA,
		"labels":           map[string]interface{}{"label": "decline"},
	}
}

func doLabelRequest(t *testing.T, h http.Handler, apiKey string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	var buf []byte
	switch b := body.(type) {
	case string:
		buf = []byte(b)
	default:
		var err error
		if buf, err = json.Marshal(b); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/ground-truth", bytes.NewReader(buf))
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("X-Api-Key", apiKey)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestGroundTruth_AcceptedAndPublished(t *testing.T) {
	env, labels := newLabelEnv(t)
	rec := doLabelRequest(t, env.server, rawKeyTenantA, validLabelBody(modelA, versionA))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 (%s)", rec.Code, rec.Body.String())
	}
	var body ingestAcceptedBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.EventID == "" {
		t.Fatalf("body = %s", rec.Body.String())
	}
	recs := labels.Records()
	if len(recs) != 1 {
		t.Fatalf("published %d labels, want 1", len(recs))
	}
	if len(env.publisher.Records()) != 0 {
		t.Fatal("a label must not be published to predictions.raw")
	}
	var ev eventsv1.GroundTruthEvent
	if err := proto.Unmarshal(recs[0].value, &ev); err != nil {
		t.Fatal(err)
	}
	if ev.GetMetadata().GetTenantId() != tenantA || ev.GetMetadata().GetEventId() != body.EventID {
		t.Fatalf("metadata = %+v", ev.GetMetadata())
	}
	if ev.GetPredictionEventId() != predictionEventA || ev.GetModelId() != modelA || ev.GetModelVersionId() != versionA {
		t.Fatalf("event = %+v", &ev)
	}
	if got := ev.GetLabels()["label"].GetCategoricalValue(); got != "decline" {
		t.Fatalf("label = %q", got)
	}
	if ev.GetObservedAt() == nil || ev.GetMetadata().GetOccurredAt() == nil {
		t.Fatal("observed_at and occurred_at must be set")
	}
	if string(recs[0].key) != string(partitionKey(tenantA, modelA)) {
		t.Fatal("labels must use the predictions' partition key")
	}
}

func TestGroundTruth_EventIDRequired(t *testing.T) {
	env, labels := newLabelEnv(t)
	body := validLabelBody(modelA, versionA)
	delete(body, "event_id")
	rec := doLabelRequest(t, env.server, rawKeyTenantA, body)
	if rec.Code != http.StatusBadRequest || !hasFieldError(decodeValidation(t, rec), "event_id", "required") {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	body["event_id"] = "not-a-uuid"
	rec = doLabelRequest(t, env.server, rawKeyTenantA, body)
	if rec.Code != http.StatusBadRequest || !hasFieldError(decodeValidation(t, rec), "event_id", "UUID") {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	if len(labels.Records()) != 0 {
		t.Fatal("an invalid label must not be published")
	}
}

func TestGroundTruth_LabelsChecked(t *testing.T) {
	env, labels := newLabelEnv(t)
	cases := []struct {
		labels interface{}
		field  string
		msg    string
	}{
		{map[string]interface{}{}, "labels", ""},
		{nil, "labels", "required"},
		{map[string]interface{}{"age": 3}, "labels.age", "not declared"},
		{map[string]interface{}{"label": 1}, "labels.label", "expected"},
		{map[string]interface{}{"score": "high"}, "labels.score", "expected"},
	}
	for i, c := range cases {
		body := validLabelBody(modelA, versionA)
		if c.labels == nil {
			delete(body, "labels")
		} else {
			body["labels"] = c.labels
		}
		rec := doLabelRequest(t, env.server, rawKeyTenantA, body)
		if rec.Code != http.StatusBadRequest || !hasFieldError(decodeValidation(t, rec), c.field, c.msg) {
			t.Fatalf("case %d: status = %d body = %s", i, rec.Code, rec.Body.String())
		}
	}
	if len(labels.Records()) != 0 {
		t.Fatal("invalid labels must not be published")
	}
}

func TestGroundTruth_PartialLabelsAllowed(t *testing.T) {
	env, labels := newLabelEnv(t)
	body := validLabelBody(modelA, versionA)
	body["labels"] = map[string]interface{}{"score": 1}
	if rec := doLabelRequest(t, env.server, rawKeyTenantA, body); rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	if len(labels.Records()) != 1 {
		t.Fatal("a partial label must be published")
	}
}

func TestGroundTruth_OtherTenantOrModelIsNotFound(t *testing.T) {
	env, labels := newLabelEnv(t)
	// tenant B's version, asked for with tenant A's key
	if rec := doLabelRequest(t, env.server, rawKeyTenantA, validLabelBody(modelB, versionB)); rec.Code != http.StatusNotFound {
		t.Fatalf("other tenant: status = %d", rec.Code)
	}
	// tenant A's version under another model
	if rec := doLabelRequest(t, env.server, rawKeyTenantA, validLabelBody(modelB, versionA)); rec.Code != http.StatusNotFound {
		t.Fatalf("other model: status = %d", rec.Code)
	}
	if len(labels.Records()) != 0 {
		t.Fatal("nothing must be published")
	}
}

func TestGroundTruth_ClientTenantIgnored(t *testing.T) {
	env, labels := newLabelEnv(t)
	body := validLabelBody(modelA, versionA)
	body["tenant_id"] = tenantB
	if rec := doLabelRequest(t, env.server, rawKeyTenantA, body); rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d", rec.Code)
	}
	var ev eventsv1.GroundTruthEvent
	if err := proto.Unmarshal(labels.Records()[0].value, &ev); err != nil {
		t.Fatal(err)
	}
	if ev.GetMetadata().GetTenantId() != tenantA {
		t.Fatal("tenant must come from the API key only")
	}
}

func TestGroundTruth_NoPredictionSchema(t *testing.T) {
	env, labels := newLabelEnv(t)
	env.repo.mu.Lock()
	env.repo.rows[tenantA+"/"+versionA].PredictionSchema = nil
	env.repo.mu.Unlock()
	rec := doLabelRequest(t, env.server, rawKeyTenantA, validLabelBody(modelA, versionA))
	if rec.Code != http.StatusBadRequest || !hasFieldError(decodeValidation(t, rec), "model_version_id", "prediction_schema") {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	if len(labels.Records()) != 0 {
		t.Fatal("nothing must be published")
	}
}

func TestGroundTruth_DeprecatedVersionStillAccepted(t *testing.T) {
	env, _ := newLabelEnv(t)
	env.repo.mu.Lock()
	env.repo.rows[tenantA+"/"+versionA].Status = statusDeprecated
	env.repo.mu.Unlock()
	if rec := doLabelRequest(t, env.server, rawKeyTenantA, validLabelBody(modelA, versionA)); rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestGroundTruth_AuthAndPublishFailures(t *testing.T) {
	env, labels := newLabelEnv(t)
	if rec := doLabelRequest(t, env.server, "", validLabelBody(modelA, versionA)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no key: status = %d", rec.Code)
	}
	labels.err = errBoom
	logs := captureLogs(t)
	if rec := doLabelRequest(t, env.server, rawKeyTenantA, validLabelBody(modelA, versionA)); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("publish failure: status = %d", rec.Code)
	}
	if strings.Contains(logs.String(), "decline") {
		t.Fatal("label values must never be logged")
	}
	env.handlers.labels = nil
	if rec := doLabelRequest(t, env.server, rawKeyTenantA, validLabelBody(modelA, versionA)); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("no publisher: status = %d", rec.Code)
	}
}
