package main

// Task 27 (ADR-0017, owner decision C3): performance_spec on create and
// PATCH.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/feature-drift-platform/packages/audit"
)

const r27PredSchema = `{"is_fraud":"boolean","fraud_score":"number","segment":"string","tier":"string"}`

func r27Server(t *testing.T) (http.Handler, *fakeRepository, string) {
	t.Helper()
	repo := newFakeRepository()
	model, _ := repo.CreateModel(context.Background(), testTenantA, "model-a", "", "")
	return newTestServer(ownerPrincipal(testTenantA), withRepository(repo)), repo, model.ID
}

func createWithSpec(t *testing.T, srv http.Handler, modelID string, predSchema, spec interface{}) (int, ModelVersion, string) {
	t.Helper()
	body := map[string]interface{}{"version_label": "v1", "feature_schema": map[string]string{"a": "number"}}
	if predSchema != nil {
		body["prediction_schema"] = predSchema
	}
	if spec != nil {
		body["performance_spec"] = spec
	}
	rec := doJSON(t, srv, http.MethodPost, "/v1/models/"+modelID+"/versions", body)
	var v ModelVersion
	_ = json.Unmarshal(rec.Body.Bytes(), &v)
	return rec.Code, v, rec.Body.String()
}

func TestPerformanceSpec_CreateNormalizes(t *testing.T) {
	srv, _, modelID := r27Server(t)
	spec := map[string]interface{}{"targets": []interface{}{
		map[string]interface{}{"label": "is_fraud", "task": "binary", "score": "fraud_score"},
		map[string]interface{}{"label": "segment", "task": "multiclass"},
	}}
	code, v, body := createWithSpec(t, srv, modelID, json.RawMessage(r27PredSchema), spec)
	if code != http.StatusCreated {
		t.Fatalf("status = %d body = %s", code, body)
	}
	var got PerformanceSpec
	if err := json.Unmarshal(v.PerformanceSpec, &got); err != nil {
		t.Fatal(err)
	}
	b := got.Targets[0]
	if string(b.Positive) != "true" || b.Threshold == nil || *b.Threshold != 0.5 || b.Score != "fraud_score" {
		t.Fatalf("binary defaults not filled: %+v", b)
	}
	if got.Targets[1].Task != taskMulticlass || got.Targets[1].Threshold != nil {
		t.Fatalf("multiclass target = %+v", got.Targets[1])
	}
}

func TestPerformanceSpec_CreateRejects(t *testing.T) {
	srv, _, modelID := r27Server(t)
	cases := []struct {
		name   string
		pred   interface{}
		spec   string
		substr string
	}{
		{"no prediction schema", nil, `{"targets":[{"label":"is_fraud","task":"binary"}]}`, "requires the version's prediction_schema"},
		{"no targets", json.RawMessage(r27PredSchema), `{"targets":[]}`, "1 to 16"},
		{"unknown field", json.RawMessage(r27PredSchema), `{"targets":[{"label":"is_fraud","task":"binary","weight":2}]}`, "unknown"},
		{"undeclared label", json.RawMessage(r27PredSchema), `{"targets":[{"label":"nope","task":"binary"}]}`, "declared"},
		{"binary on number", json.RawMessage(r27PredSchema), `{"targets":[{"label":"fraud_score","task":"binary"}]}`, "boolean or string"},
		{"string label needs positive", json.RawMessage(r27PredSchema), `{"targets":[{"label":"segment","task":"binary"}]}`, "positive is required"},
		{"positive of wrong type", json.RawMessage(r27PredSchema), `{"targets":[{"label":"is_fraud","task":"binary","positive":"yes"}]}`, "label's type"},
		{"score not a number", json.RawMessage(r27PredSchema), `{"targets":[{"label":"is_fraud","task":"binary","score":"segment"}]}`, "number output"},
		{"threshold out of range", json.RawMessage(r27PredSchema), `{"targets":[{"label":"is_fraud","task":"binary","threshold":1.5}]}`, "between 0 and 1"},
		{"multiclass on boolean", json.RawMessage(r27PredSchema), `{"targets":[{"label":"is_fraud","task":"multiclass"}]}`, "string output"},
		{"multiclass extras", json.RawMessage(r27PredSchema), `{"targets":[{"label":"segment","task":"multiclass","threshold":0.3}]}`, "only label and task"},
		{"duplicate label", json.RawMessage(r27PredSchema), `{"targets":[{"label":"segment","task":"multiclass"},{"label":"segment","task":"multiclass"}]}`, "unique"},
		{"bad task", json.RawMessage(r27PredSchema), `{"targets":[{"label":"segment","task":"regression"}]}`, "binary, multiclass"},
	}
	for _, c := range cases {
		code, _, body := createWithSpec(t, srv, modelID, c.pred, json.RawMessage(c.spec))
		if code != http.StatusBadRequest || !strings.Contains(body, c.substr) {
			t.Errorf("%s: status = %d body = %s", c.name, code, body)
		}
	}
}

func TestPerformanceSpec_PatchSetsAndClears(t *testing.T) {
	srv, repo, modelID := r27Server(t)
	v, _ := repo.CreateModelVersion(context.Background(), testTenantA, modelID, "v1", json.RawMessage(`{"a":"number"}`), json.RawMessage(r27PredSchema), nil)
	path := "/v1/models/" + modelID + "/versions/" + v.ID
	rec := doJSON(t, srv, http.MethodPatch, path, map[string]interface{}{
		"performance_spec": map[string]interface{}{"targets": []interface{}{map[string]interface{}{"label": "tier", "task": "binary", "positive": "gold"}}},
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"positive":"gold"`) {
		t.Fatalf("set: status = %d body = %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, srv, http.MethodPatch, path, map[string]interface{}{"performance_spec": nil})
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "performance_spec") {
		t.Fatalf("clear: status = %d body = %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, srv, http.MethodPatch, path, map[string]interface{}{
		"performance_spec": map[string]interface{}{"targets": []interface{}{map[string]interface{}{"label": "nope", "task": "binary"}}},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid: status = %d body = %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, srv, http.MethodPatch, path, map[string]interface{}{"status": "deprecated", "performance_spec": nil})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "not both") {
		t.Fatalf("both: status = %d body = %s", rec.Code, rec.Body.String())
	}
}

func TestPerformanceSpec_PatchOtherTenantIsNotFound(t *testing.T) {
	repo := newFakeRepository()
	model, _ := repo.CreateModel(context.Background(), testTenantA, "model-a", "", "")
	v, _ := repo.CreateModelVersion(context.Background(), testTenantA, model.ID, "v1", json.RawMessage(`{"a":"number"}`), json.RawMessage(r27PredSchema), nil)
	srv := newTestServer(ownerPrincipal(testTenantB), withRepository(repo))
	rec := doJSON(t, srv, http.MethodPatch, "/v1/models/"+model.ID+"/versions/"+v.ID, map[string]interface{}{"performance_spec": nil})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}
}

// The audit payloads the database repository writes for a version with a
// spec and for a spec change pass packages/audit's real allowlist (run #33:
// the allowlist lacked performance_spec, so create failed with 500 on the
// real database while the fake repository, which writes no audit, passed).
func TestPerformanceSpec_AuditPayloadsAccepted(t *testing.T) {
	norm, errs := normalizePerformanceSpec(json.RawMessage(`{"targets":[{"label":"is_fraud","task":"binary","score":"fraud_score"},{"label":"segment","task":"multiclass"}]}`),
		json.RawMessage(r27PredSchema), "performance_spec")
	if errs != nil {
		t.Fatal(errs)
	}
	p := audit.Principal{TenantID: testTenantA, Subject: "sub", AuthMethod: "oidc"}
	id := "c0c0c0c0-c0c0-4c0c-8c0c-c0c0c0c0c0c0"
	v := ModelVersion{ID: id, ModelID: "d0d0d0d0-d0d0-4d0d-8d0d-d0d0d0d0d0d0", VersionLabel: "v1",
		FeatureSchema: json.RawMessage(`{"a":"number"}`), PredictionSchema: json.RawMessage(r27PredSchema), Status: StatusActive, PerformanceSpec: norm}
	after, err := marshalAudit(newModelVersionAudit(v))
	if err != nil {
		t.Fatal(err)
	}
	if err := audit.ValidateEvent(p, audit.Event{Action: "model_version.created", ResourceType: "model_version", ResourceID: id,
		Summary: "Model version created", After: after}); err != nil {
		t.Fatalf("created with a spec: %v", err)
	}
	for _, c := range []struct{ before, after json.RawMessage }{{nil, norm}, {norm, nil}, {norm, norm}} {
		b, _ := marshalAudit(modelVersionSpecAudit{PerformanceSpec: specOrNull(c.before)})
		a, _ := marshalAudit(modelVersionSpecAudit{PerformanceSpec: specOrNull(c.after)})
		if err := audit.ValidateEvent(p, audit.Event{Action: "model_version.performance_spec_updated", ResourceType: "model_version", ResourceID: id,
			Summary: "Model version performance spec updated", Before: b, After: a}); err != nil {
			t.Fatalf("spec update %s -> %s: %v", b, a, err)
		}
	}
}
