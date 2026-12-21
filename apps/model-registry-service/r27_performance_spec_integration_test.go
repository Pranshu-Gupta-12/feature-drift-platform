package main

// Task 27 (ADR-0017): performance_spec on the real database (migration
// 0028): stored normalized on create, set and cleared by PATCH under the
// row lock, validated against the stored prediction_schema, and audited as
// model_version.performance_spec_updated. Skips without PostgreSQL.

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

func TestIntegration_PerformanceSpec_StoredPatchedAudited(t *testing.T) {
	requireTestPool(t) // skips without PostgreSQL; the repository uses the service login
	owner := adminPool(t)
	h := newHandlers(newPgxRepository(servicePool(t)), rbacpolicy.MustLoad())
	tenant := uuid.NewString()
	seedTenant(t, context.Background(), tenant)
	srv := newServer(h, &stubAuthenticator{principal: &authmiddleware.Principal{TenantID: tenant, Subject: "spec-sub", Role: "owner", AuthMethod: "oidc"}})

	rec := doJSON(t, srv, "POST", "/v1/models", map[string]string{"name": uniqueName("spec")})
	if rec.Code != 201 {
		t.Fatalf("create model: %d %s", rec.Code, rec.Body.String())
	}
	var m Model
	mustUnmarshal(t, rec.Body.Bytes(), &m)
	vrec := doJSON(t, srv, "POST", "/v1/models/"+m.ID+"/versions", map[string]interface{}{
		"version_label":     "v1",
		"feature_schema":    map[string]string{"age": "number"},
		"prediction_schema": map[string]string{"is_fraud": "boolean", "fraud_score": "number", "segment": "string"},
		"performance_spec": map[string]interface{}{"targets": []interface{}{
			map[string]interface{}{"label": "is_fraud", "task": "binary", "score": "fraud_score"}}},
	})
	if vrec.Code != 201 || !strings.Contains(vrec.Body.String(), `"threshold":0.5`) {
		t.Fatalf("create version: %d %s", vrec.Code, vrec.Body.String())
	}
	var v ModelVersion
	mustUnmarshal(t, vrec.Body.Bytes(), &v)
	var stored string
	if err := owner.QueryRow(context.Background(), `SELECT performance_spec::text FROM model_versions WHERE id = $1`, v.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stored, `"positive": true`) {
		t.Fatalf("stored spec = %s", stored)
	}

	path := "/v1/models/" + m.ID + "/versions/" + v.ID
	if r := doJSON(t, srv, "PATCH", path, map[string]interface{}{"performance_spec": map[string]interface{}{
		"targets": []interface{}{map[string]interface{}{"label": "segment", "task": "multiclass"}}}}); r.Code != 200 {
		t.Fatalf("set: %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(t, srv, "PATCH", path, map[string]interface{}{"performance_spec": map[string]interface{}{
		"targets": []interface{}{map[string]interface{}{"label": "nope", "task": "binary"}}}}); r.Code != 400 {
		t.Fatalf("invalid: %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(t, srv, "PATCH", path, map[string]interface{}{"performance_spec": nil}); r.Code != 200 {
		t.Fatalf("clear: %d %s", r.Code, r.Body.String())
	}
	var isNull bool
	if err := owner.QueryRow(context.Background(), `SELECT performance_spec IS NULL FROM model_versions WHERE id = $1`, v.ID).Scan(&isNull); err != nil || !isNull {
		t.Fatalf("cleared: null=%v err=%v", isNull, err)
	}
	// a non-object can never be stored, whoever writes it
	if _, err := owner.Exec(context.Background(), `UPDATE model_versions SET performance_spec = '[1]' WHERE id = $1`, v.ID); err == nil {
		t.Fatal("a non-object performance_spec was stored")
	}

	rows := outboxRows(t, owner, tenant)
	var specRows []string
	for _, o := range rows {
		if o.Action == "model_version.performance_spec_updated" {
			specRows = append(specRows, string(o.Payload))
		}
	}
	if len(specRows) != 2 {
		t.Fatalf("spec audit rows = %d, want 2 (the invalid PATCH writes none)", len(specRows))
	}
	if !strings.Contains(specRows[0], `"before":{"performance_spec":{`) || !strings.Contains(specRows[1], `"after":{"performance_spec":null}`) {
		t.Fatalf("audit payloads = %v", specRows)
	}
}
