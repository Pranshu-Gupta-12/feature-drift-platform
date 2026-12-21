package main

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/feature-drift-platform/apps/ingestion-service/gen/eventsv1"
)

func TestFeatureValueConversion(t *testing.T) {
	if v := toProtoFeatureValue(featureValue{kind: kindNumber, num: 1.5}); v.GetNumericValue() != 1.5 {
		t.Errorf("number → numeric: %v", v)
	}
	if v := toProtoFeatureValue(featureValue{kind: kindString, str: "IN"}); v.GetCategoricalValue() != "IN" {
		t.Errorf("string → categorical: %v", v)
	}
	if v := toProtoFeatureValue(featureValue{kind: kindBoolean, b: true}); !v.GetBooleanValue() {
		t.Errorf("boolean → boolean: %v", v)
	}
	if _, ok := toProtoFeatureValue(featureValue{kind: kindBoolean, b: false}).GetKind().(*eventsv1.FeatureValue_BooleanValue); !ok {
		t.Error("false boolean must still set the boolean oneof arm")
	}
	v := toProtoFeatureValue(featureValue{kind: kindNumberArray, arr: []float64{0.1, 0.2}})
	if got := v.GetEmbeddingValue().GetValues(); len(got) != 2 || got[0] != 0.1 || got[1] != 0.2 {
		t.Errorf("number-array → embedding: %v", v)
	}
}

func TestBuildPredictionEvent_AndRoundTrip(t *testing.T) {
	req := decodeOK(t, validBody(modelA, versionA))
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	ev := buildPredictionEvent("evt-1", tenantA, "trace-1", now, req)

	data, err := proto.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	var got eventsv1.PredictionEvent
	if err := proto.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(ev, &got) {
		t.Fatal("round-trip mismatch")
	}
	m := got.GetMetadata()
	if m.GetEventId() != "evt-1" || m.GetTenantId() != tenantA || m.GetTraceId() != "trace-1" || !m.GetOccurredAt().AsTime().Equal(now) {
		t.Fatalf("metadata = %+v", m)
	}
	if got.GetModelId() != modelA || got.GetModelVersionId() != versionA {
		t.Fatal("model ids not set")
	}
	if got.GetFeatures()["age"].GetNumericValue() != 42 ||
		got.GetFeatures()["country"].GetCategoricalValue() != "IN" ||
		!got.GetFeatures()["is_member"].GetBooleanValue() ||
		len(got.GetFeatures()["embedding"].GetEmbeddingValue().GetValues()) != 2 {
		t.Fatalf("features = %v", got.GetFeatures())
	}
	if got.GetPrediction()["score"].GetNumericValue() != 0.87 || got.GetPrediction()["label"].GetCategoricalValue() != "approve" {
		t.Fatalf("prediction = %v", got.GetPrediction())
	}
	gt := got.GetGroundTruth()
	if gt == nil || gt.GetLabels()["label"].GetCategoricalValue() != "approve" || !gt.GetObservedAt().AsTime().Equal(now) {
		t.Fatalf("ground truth = %v", gt)
	}
}

func TestBuildPredictionEvent_NoGroundTruth(t *testing.T) {
	body := validBody(modelA, versionA)
	delete(body["events"].([]interface{})[0].(map[string]interface{}), "ground_truth")
	ev := buildPredictionEvent("e", tenantA, "t", time.Now(), decodeOK(t, body))
	if ev.GroundTruth != nil {
		t.Fatal("ground_truth must be unset when not supplied")
	}
}

func TestPartitionKey(t *testing.T) {
	k1 := string(partitionKey(tenantA, modelA))
	if k1 != string(partitionKey(tenantA, modelA)) {
		t.Fatal("not deterministic")
	}
	if k1 == string(partitionKey(tenantB, modelA)) || k1 == string(partitionKey(tenantA, modelB)) {
		t.Fatal("key must depend on both tenant and model")
	}
	if len(k1) != 64 {
		t.Fatalf("key length = %d, want 64 hex chars", len(k1))
	}
}

func TestEventIDAndTraceID(t *testing.T) {
	a, b := newEventID(), newEventID()
	if !isValidUUID(a) || a == b {
		t.Fatalf("event ids %q %q", a, b)
	}
	r := httptest.NewRequest("POST", "/", nil)
	if id := traceIDFromRequest(r); len(id) != 32 {
		t.Fatalf("generated trace id %q", id)
	}
	r.Header.Set("traceparent", "garbage")
	if id := traceIDFromRequest(r); len(id) != 32 {
		t.Fatalf("invalid traceparent should yield generated id, got %q", id)
	}
}

func TestDecode_UUIDsAreCanonicalLowercase(t *testing.T) {
	req := decodeOK(t, validBody(strings.ToUpper(modelA), strings.ToUpper(versionA)))
	if req.ModelID != modelA || req.ModelVersionID != versionA {
		t.Fatalf("ids not normalized: %q %q", req.ModelID, req.ModelVersionID)
	}
}
