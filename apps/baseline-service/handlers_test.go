package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// ---- RBAC: the approved matrix against the REAL policy.yaml ----

func TestRBAC_Matrix(t *testing.T) {
	cases := []struct {
		role               string
		canCreate, canRead bool
	}{
		{"owner", true, true},
		{"admin", true, true},
		{"ml_engineer", true, true},
		{"viewer", false, true},
		{"billing_admin", false, false},
		{"", false, false},          // missing role
		{"superuser", false, false}, // unknown role
	}
	for _, c := range cases {
		t.Run("role="+c.role, func(t *testing.T) {
			repo := newFakeRepo()
			srv := newTestServer(repo, human(tenantA, c.role))
			rec := do(t, srv, http.MethodPost, createPath(modelA, versionA), staticBody(pointerA))
			if c.canCreate && rec.Code != http.StatusCreated {
				t.Fatalf("create: %d %s", rec.Code, rec.Body)
			}
			if !c.canCreate && (rec.Code != http.StatusForbidden || repo.calls != 0) {
				t.Fatalf("create should be 403 before any DB access: %d, repo calls %d", rec.Code, repo.calls)
			}

			// Seed a baseline directly so read can be checked for every role.
			repo.baselines[tenantA]["c0000000-0000-4000-8000-0000000000ff"] = &Baseline{ID: "c0000000-0000-4000-8000-0000000000ff", ModelVersionID: versionA, Type: "static"}
			before := repo.calls
			rec = do(t, srv, http.MethodGet, getPath(modelA, versionA, "c0000000-0000-4000-8000-0000000000ff"), nil)
			if c.canRead && rec.Code != http.StatusOK {
				t.Fatalf("read: %d %s", rec.Code, rec.Body)
			}
			if !c.canRead && (rec.Code != http.StatusForbidden || repo.calls != before) {
				t.Fatalf("read should be 403 before any DB access: %d", rec.Code)
			}
		})
	}
}

// API-key principals carry no Role, so RBAC denies them (Task 11 rule).
func TestRBAC_APIKeyPrincipalDenied(t *testing.T) {
	repo := newFakeRepo()
	srv := newTestServer(repo, &authmiddleware.Principal{TenantID: tenantA, Subject: "key-1", Scopes: []string{"ingest"}, AuthMethod: "api_key"})
	if rec := do(t, srv, http.MethodPost, createPath(modelA, versionA), staticBody(pointerA)); rec.Code != http.StatusForbidden {
		t.Fatalf("create: %d", rec.Code)
	}
	if rec := do(t, srv, http.MethodGet, getPath(modelA, versionA, missing), nil); rec.Code != http.StatusForbidden {
		t.Fatalf("read: %d", rec.Code)
	}
	if repo.calls != 0 {
		t.Fatal("API-key principal reached the database")
	}
}

func TestAuth_Unauthenticated401(t *testing.T) {
	repo := newFakeRepo()
	srv := newTestServer(repo, nil)
	for _, rec := range []interface{ Result() *http.Response }{
		do(t, srv, http.MethodPost, createPath(modelA, versionA), staticBody(pointerA)),
		do(t, srv, http.MethodGet, getPath(modelA, versionA, missing), nil),
	} {
		if rec.Result().StatusCode != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Result().StatusCode)
		}
	}
	if repo.calls != 0 {
		t.Fatal("unauthenticated request reached the database")
	}
}

// ---- Create ----

func TestCreate_StaticSucceeds_ComputedStatsOmitted_TenantFromPrincipal(t *testing.T) {
	repo := newFakeRepo()
	srv := newTestServer(repo, human(tenantA, "ml_engineer"))
	// Spoof attempts via header and query must be ignored.
	rec := do(t, srv, http.MethodPost, createPath(modelA, versionA)+"?tenant_id="+tenantB, staticBody(pointerA), "X-Tenant-Id", tenantB)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d %s", rec.Code, rec.Body)
	}
	if repo.lastTenant != tenantA {
		t.Fatalf("repository saw tenant %q, want Principal's %q", repo.lastTenant, tenantA)
	}
	var raw map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &raw)
	if _, present := raw["computed_stats"]; present {
		t.Fatalf("computed_stats must be omitted when NULL: %s", rec.Body)
	}
	if _, present := raw["tenant_id"]; present {
		t.Fatal("tenant_id is not part of the Baseline contract")
	}
	if raw["type"] != "static" || raw["reference_pointer"] != pointerA || raw["model_version_id"] != versionA || raw["id"] == "" {
		t.Fatalf("body = %s", rec.Body)
	}
}

func TestCreate_RollingIs501_NothingStored(t *testing.T) {
	for _, body := range []interface{}{
		map[string]interface{}{"type": "rolling", "rolling_window_config": map[string]interface{}{"window": "7d"}},
		map[string]interface{}{"type": "rolling"},
		map[string]interface{}{"type": "rolling", "reference_pointer": "not-even-valid"},
	} {
		repo := newFakeRepo()
		rec := do(t, newTestServer(repo, human(tenantA, "admin")), http.MethodPost, createPath(modelA, versionA), body)
		if rec.Code != http.StatusNotImplemented {
			t.Fatalf("status = %d %s, want 501", rec.Code, rec.Body)
		}
		if repo.calls != 0 {
			t.Fatal("rolling request reached the database")
		}
		if !strings.Contains(rec.Body.String(), "not implemented") {
			t.Fatalf("body = %s", rec.Body)
		}
	}
}

func TestCreate_ValidationErrors(t *testing.T) {
	cases := []struct {
		name  string
		path  string
		body  interface{}
		field string
		msg   string
	}{
		{"bad model uuid", createPath("nope", versionA), staticBody(pointerA), "id", "valid UUID"},
		{"bad version uuid", createPath(modelA, "123"), staticBody(pointerA), "version_id", "valid UUID"},
		{"malformed json", createPath(modelA, versionA), `{"type": "static",`, "body", "valid JSON"},
		{"empty body", createPath(modelA, versionA), "", "body", "required"},
		{"array body", createPath(modelA, versionA), `[1]`, "body", "JSON object"},
		{"two objects", createPath(modelA, versionA), `{"type":"static","reference_pointer":"` + pointerA + `"}{}`, "body", "single JSON object"},
		{"missing type", createPath(modelA, versionA), map[string]interface{}{"reference_pointer": pointerA}, "type", "required"},
		{"null type", createPath(modelA, versionA), map[string]interface{}{"type": nil, "reference_pointer": pointerA}, "type", "required"},
		{"bad type", createPath(modelA, versionA), map[string]interface{}{"type": "dynamic", "reference_pointer": pointerA}, "type", "static"},
		{"type wrong json type", createPath(modelA, versionA), map[string]interface{}{"type": 5}, "type", "wrong JSON type"},
		{"missing pointer", createPath(modelA, versionA), map[string]interface{}{"type": "static"}, "reference_pointer", "required"},
		{"invalid pointer", createPath(modelA, versionA), staticBody("https://evil.example/x"), "reference_pointer", "s3://"},
		{"traversal pointer", createPath(modelA, versionA), staticBody("s3://tenant-a-datasets/../other/x"), "reference_pointer", ".."},
		{"credentials pointer", createPath(modelA, versionA), staticBody("s3://AKIA:secret@tenant-a-datasets/x"), "reference_pointer", "credentials"},
		{"rolling config on static", createPath(modelA, versionA), map[string]interface{}{"type": "static", "reference_pointer": pointerA, "rolling_window_config": map[string]int{"days": 7}}, "rolling_window_config", "only valid"},
		{"client computed_stats", createPath(modelA, versionA), map[string]interface{}{"type": "static", "reference_pointer": pointerA, "computed_stats": map[string]int{"psi": 1}}, "computed_stats", "managed by the server"},
		{"client tenant_id", createPath(modelA, versionA), map[string]interface{}{"type": "static", "reference_pointer": pointerA, "tenant_id": tenantB}, "tenant_id", "managed by the server"},
		{"client id", createPath(modelA, versionA), map[string]interface{}{"type": "static", "reference_pointer": pointerA, "id": missing}, "id", "managed by the server"},
		{"unknown field", createPath(modelA, versionA), map[string]interface{}{"type": "static", "reference_pointer": pointerA, "colour": "blue"}, "colour", "unknown field"},
		{"null rolling config on static", createPath(modelA, versionA), `{"type":"static","reference_pointer":"` + pointerA + `","rolling_window_config":null}`, "rolling_window_config", "only valid"},
		{"empty rolling config on static", createPath(modelA, versionA), `{"type":"static","reference_pointer":"` + pointerA + `","rolling_window_config":{}}`, "rolling_window_config", "only valid"},
		{"oversized body", createPath(modelA, versionA), `{"type":"static","reference_pointer":"` + pointerA + `","rolling_window_config":{"x":"` + strings.Repeat("a", 70000) + `"}}`, "body", "byte limit"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := newFakeRepo()
			rec := do(t, newTestServer(repo, human(tenantA, "owner")), http.MethodPost, c.path, c.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d %s, want 400", rec.Code, rec.Body)
			}
			if errs := fieldErrors(t, rec); !hasField(errs, c.field, c.msg) {
				t.Fatalf("want error on %q containing %q, got %+v", c.field, c.msg, errs)
			}
			if repo.calls != 0 {
				t.Fatal("invalid request reached the database")
			}
		})
	}
}

func TestCreate_NotFoundCasesAreIdentical(t *testing.T) {
	srv := newTestServer(newFakeRepo(), human(tenantA, "owner"))
	nonexistent := do(t, srv, http.MethodPost, createPath(modelA, missing), staticBody(pointerA))
	crossTenant := do(t, srv, http.MethodPost, createPath(modelB, versionB), staticBody(pointerA))
	wrongModel := do(t, srv, http.MethodPost, createPath(modelB, versionA), staticBody(pointerA))
	for name, rec := range map[string]interface {
		Result() *http.Response
	}{"nonexistent": nonexistent, "cross-tenant": crossTenant, "wrong-model": wrongModel} {
		if rec.Result().StatusCode != http.StatusNotFound {
			t.Fatalf("%s: status = %d", name, rec.Result().StatusCode)
		}
	}
	if nonexistent.Body.String() != crossTenant.Body.String() || crossTenant.Body.String() != wrongModel.Body.String() {
		t.Fatalf("404 bodies differ: %q / %q / %q", nonexistent.Body, crossTenant.Body, wrongModel.Body)
	}
}

func TestCreate_InternalErrorDoesNotLeak(t *testing.T) {
	repo := newFakeRepo()
	repo.err = errors.New(`ERROR: relation "baselines" ... password=hunter2`)
	rec := do(t, newTestServer(repo, human(tenantA, "owner")), http.MethodPost, createPath(modelA, versionA), staticBody(pointerA))
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "hunter2") || strings.Contains(rec.Body.String(), "relation") {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body)
	}
}

// ---- Get ----

func TestGet_SucceedsAndHonoursHierarchy(t *testing.T) {
	repo := newFakeRepo()
	srv := newTestServer(repo, human(tenantA, "viewer"))
	stats := json.RawMessage(`{"age":{"bins":[1,2]}}`)
	p := pointerA
	repo.baselines[tenantA]["c0000000-0000-4000-8000-000000000001"] = &Baseline{ID: "c0000000-0000-4000-8000-000000000001", ModelVersionID: versionA, Type: "static", ReferencePointer: &p}
	repo.baselines[tenantA]["c0000000-0000-4000-8000-000000000002"] = &Baseline{ID: "c0000000-0000-4000-8000-000000000002", ModelVersionID: versionA, Type: "static", ComputedStats: stats}
	repo.baselines[tenantB]["c0000000-0000-4000-8000-0000000000b9"] = &Baseline{ID: "c0000000-0000-4000-8000-0000000000b9", ModelVersionID: versionB, Type: "static"}

	rec := do(t, srv, http.MethodGet, getPath(modelA, versionA, "c0000000-0000-4000-8000-000000000001"), nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "computed_stats") || !strings.Contains(rec.Body.String(), pointerA) {
		t.Fatalf("get: %d %s", rec.Code, rec.Body)
	}
	// Stats, when a later component has stored them, are returned as-is.
	rec = do(t, srv, http.MethodGet, getPath(modelA, versionA, "c0000000-0000-4000-8000-000000000002"), nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"computed_stats":{"age"`) {
		t.Fatalf("get with stats: %d %s", rec.Code, rec.Body)
	}

	var bodies []string
	for _, path := range []string{
		getPath(modelA, versionA, missing),                                // nonexistent baseline
		getPath(modelB, versionB, "c0000000-0000-4000-8000-0000000000b9"), // other tenant's baseline
		getPath(modelB, versionA, "c0000000-0000-4000-8000-000000000001"), // wrong model
		getPath(modelA, missing, "c0000000-0000-4000-8000-000000000001"),  // wrong version
	} {
		rec := do(t, srv, http.MethodGet, path, nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s: %d", path, rec.Code)
		}
		bodies = append(bodies, rec.Body.String())
	}
	for _, b := range bodies[1:] {
		if b != bodies[0] {
			t.Fatalf("404 bodies differ: %v", bodies)
		}
	}
	if rec := do(t, srv, http.MethodGet, getPath(modelA, versionA, "not-a-uuid"), nil); rec.Code != http.StatusBadRequest || !hasField(fieldErrors(t, rec), "baseline_id", "UUID") {
		t.Fatalf("bad baseline uuid: %d %s", rec.Code, rec.Body)
	}
}

// Routes other than the baseline operations (create, get, and Task 32's
// list) do not exist here. The name predates Task 32's third operation and
// is kept because the Task 14 checklist names this test.
func TestOnlyTwoOperations(t *testing.T) {
	srv := newTestServer(newFakeRepo(), human(tenantA, "owner"))
	for _, c := range []struct{ m, p string }{
		{http.MethodPut, createPath(modelA, versionA)},          // no replace
		{http.MethodDelete, getPath(modelA, versionA, missing)}, // no delete
		{http.MethodPatch, getPath(modelA, versionA, missing)},  // no update
		{http.MethodPost, "/v1/models/" + modelA + "/versions/" + versionA + "/reprocess"},
	} {
		if rec := do(t, srv, c.m, c.p, nil); rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s: %d", c.m, c.p, rec.Code)
		}
	}
}
