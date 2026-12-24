package main

// Task 39E (ADR-0033): GET /v1/models/{id}/versions, for the Models page.

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

func addVersion(t *testing.T, srv http.Handler, modelID, label string) ModelVersion {
	t.Helper()
	rec := doJSON(t, srv, "POST", "/v1/models/"+modelID+"/versions", map[string]interface{}{
		"version_label": label, "feature_schema": map[string]string{"age": "number"}, "prediction_schema": map[string]string{"price": "number"},
		"performance_spec": map[string]interface{}{"targets": []interface{}{map[string]string{"label": "price", "task": "regression"}}}})
	if rec.Code != 201 {
		t.Fatalf("create version: %d %s", rec.Code, rec.Body.String())
	}
	var v ModelVersion
	mustUnmarshal(t, rec.Body.Bytes(), &v)
	return v
}

func addModel(t *testing.T, srv http.Handler, name string) string {
	t.Helper()
	rec := doJSON(t, srv, "POST", "/v1/models", map[string]string{"name": name})
	if rec.Code != 201 {
		t.Fatalf("create model: %d %s", rec.Code, rec.Body.String())
	}
	var m Model
	mustUnmarshal(t, rec.Body.Bytes(), &m)
	return m.ID
}

func as(tenant, role string) *authmiddleware.Principal {
	return &authmiddleware.Principal{TenantID: tenant, Subject: "s-" + role, Role: role, AuthMethod: "oidc"}
}

// checkListVersions runs the same checks on the fake and the real database.
func checkListVersions(t *testing.T, serverFor func(tenant, role string) http.Handler, tenant, other string) {
	owner := serverFor(tenant, "owner")
	id, second := addModel(t, owner, uniqueName("list")), addModel(t, owner, uniqueName("list-other"))
	path := "/v1/models/" + id + "/versions"
	if r := doJSON(t, owner, "GET", path, nil); r.Code != 200 || strings.TrimSpace(r.Body.String()) != "[]" {
		t.Fatalf("no versions yet: %d %s", r.Code, r.Body.String())
	}
	b, a := addVersion(t, owner, id, "b"), addVersion(t, owner, id, "a")
	addVersion(t, owner, second, "elsewhere")
	for _, role := range []string{"owner", "admin", "ml_engineer", "viewer"} {
		r := doJSON(t, serverFor(tenant, role), "GET", path, nil)
		var got []ModelVersion
		mustUnmarshal(t, r.Body.Bytes(), &got)
		if r.Code != 200 || len(got) != 2 || got[0].ID != a.ID || got[1].ID != b.ID || got[0].ModelID != id || got[0].Status != StatusActive ||
			!strings.Contains(string(got[0].FeatureSchema), "age") || !strings.Contains(string(got[0].PerformanceSpec), "regression") {
			t.Errorf("%s: %d %s", role, r.Code, r.Body.String())
		}
	}
	if r := doJSON(t, serverFor(tenant, "billing_admin"), "GET", path, nil); r.Code != 403 {
		t.Errorf("billing_admin: %d", r.Code)
	}
	// another workspace's model and a missing one look the same
	if r := doJSON(t, serverFor(other, "owner"), "GET", path, nil); r.Code != 404 || strings.Contains(r.Body.String(), a.ID) {
		t.Errorf("another workspace: %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(t, owner, "GET", "/v1/models/"+uuid.NewString()+"/versions", nil); r.Code != 404 {
		t.Errorf("missing model: %d", r.Code)
	}
	if r := doJSON(t, owner, "GET", "/v1/models/x/versions", nil); r.Code != 400 {
		t.Errorf("not a UUID: %d", r.Code)
	}
}

func TestListModelVersions(t *testing.T) {
	repo := newFakeRepository()
	checkListVersions(t, func(tenant, role string) http.Handler {
		return newServer(newHandlers(repo, rbacpolicy.MustLoad()), &stubAuthenticator{principal: as(tenant, role)})
	}, testTenantA, testTenantB)
}

func TestIntegration_ListModelVersions(t *testing.T) {
	requireTestPool(t) // skips without PostgreSQL; the repository uses the service login
	repo := newPgxRepository(servicePool(t))
	tenant, other := uuid.NewString(), uuid.NewString()
	seedTenant(t, context.Background(), tenant)
	seedTenant(t, context.Background(), other)
	checkListVersions(t, func(tenant, role string) http.Handler {
		return newServer(newHandlers(repo, rbacpolicy.MustLoad()), &stubAuthenticator{principal: as(tenant, role)})
	}, tenant, other)
}
