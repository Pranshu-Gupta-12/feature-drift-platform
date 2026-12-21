package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// stubAuthenticator is a TEST-ONLY authmiddleware.Authenticator,
// mirroring the exact pattern packages/auth-middleware/middleware_test.go
// already establishes (stubAuthenticator there) — it exists so this
// package's tests can drive Middleware without a real OIDC provider.
type stubAuthenticator struct {
	principal *authmiddleware.Principal
	err       error
}

func (s *stubAuthenticator) Authenticate(r *http.Request) (*authmiddleware.Principal, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.principal, nil
}

// newTestServer builds a full server (auth middleware + RBAC + fake
// repository) for a given principal, with fullAccessAuthorizer's
// grants covering every (role, resource, action) tuple this test file
// exercises for that principal's role, unless a narrower authorizer is
// passed explicitly via withAuthorizer.
type testServerOpt func(*testServerConfig)

type testServerConfig struct {
	authz *fakeAuthorizer
	repo  *fakeRepository
}

func withAuthorizer(a *fakeAuthorizer) testServerOpt {
	return func(c *testServerConfig) { c.authz = a }
}

func withRepository(r *fakeRepository) testServerOpt {
	return func(c *testServerConfig) { c.repo = r }
}

// fullRBACForRole returns an authorizer granting exactly what
// policy.yaml grants a given role on model/model_version — used so
// endpoint-behavior tests (as opposed to RBAC-specific tests) aren't
// coupled to RBAC denial paths.
func fullRBACForRole(role string, actions ...string) *fakeAuthorizer {
	a := newFakeAuthorizer()
	for _, action := range actions {
		a.permit(role, modelVersionResource, action)
	}
	return a
}

func newTestServer(principal *authmiddleware.Principal, opts ...testServerOpt) http.Handler {
	cfg := &testServerConfig{
		authz: fullRBACForRole(principal.Role, actionCreate, actionRead, actionUpdate),
		repo:  newFakeRepository(),
	}
	for _, opt := range opts {
		opt(cfg)
	}
	h := newHandlers(cfg.repo, cfg.authz)
	auth := &stubAuthenticator{principal: principal}
	return newServer(h, auth)
}

func ownerPrincipal(tenantID string) *authmiddleware.Principal {
	return &authmiddleware.Principal{TenantID: tenantID, Subject: "user-1", Role: "owner", AuthMethod: "stub"}
}

const testTenantA = "11111111-1111-1111-1111-111111111111"
const testTenantB = "22222222-2222-2222-2222-222222222222"

func doJSON(t *testing.T, srv http.Handler, method, path string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

// ---- Authentication ----

func TestUnauthenticatedRequest_Returns401(t *testing.T) {
	repo := newFakeRepository()
	authz := fullRBACForRole("owner", actionRead)
	h := newHandlers(repo, authz)
	auth := &stubAuthenticator{err: errors.New("bad credential")}
	srv := newServer(h, auth)

	rec := doJSON(t, srv, http.MethodGet, "/v1/models", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("got status %d, want 401", rec.Code)
	}
}

// ---- POST /v1/models ----

func TestCreateModel_Success(t *testing.T) {
	principal := ownerPrincipal(testTenantA)
	srv := newTestServer(principal)

	rec := doJSON(t, srv, http.MethodPost, "/v1/models", map[string]string{
		"name":        "fraud-model",
		"description": "detects fraud",
		"owner_team":  "risk",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("got status %d, want 201, body=%s", rec.Code, rec.Body.String())
	}
	var got Model
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.Name != "fraud-model" || got.TenantID != testTenantA {
		t.Errorf("unexpected model: %+v", got)
	}
	if got.ID == "" {
		t.Error("expected a generated id")
	}
}

func TestCreateModel_MissingName_Returns400ValidationError(t *testing.T) {
	principal := ownerPrincipal(testTenantA)
	srv := newTestServer(principal)

	rec := doJSON(t, srv, http.MethodPost, "/v1/models", map[string]string{"description": "no name"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("got status %d, want 400, body=%s", rec.Code, rec.Body.String())
	}
	var body validationErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(body.Errors) != 1 || body.Errors[0].Field != "name" {
		t.Errorf("unexpected validation errors: %+v", body.Errors)
	}
}

func TestCreateModel_DuplicateName_Returns409(t *testing.T) {
	principal := ownerPrincipal(testTenantA)
	srv := newTestServer(principal)

	body := map[string]string{"name": "dup-model"}
	first := doJSON(t, srv, http.MethodPost, "/v1/models", body)
	if first.Code != http.StatusCreated {
		t.Fatalf("first create: got %d, want 201", first.Code)
	}
	second := doJSON(t, srv, http.MethodPost, "/v1/models", body)
	if second.Code != http.StatusConflict {
		t.Fatalf("second create: got %d, want 409", second.Code)
	}
}

// ---- GET /v1/models ----

func TestListModels_ReturnsOnlyCallersModels(t *testing.T) {
	repo := newFakeRepository()
	repo.CreateModel(context.Background(), testTenantA, "model-a", "", "")
	repo.CreateModel(context.Background(), testTenantB, "model-b", "", "")

	principal := ownerPrincipal(testTenantA)
	srv := newTestServer(principal, withRepository(repo))

	rec := doJSON(t, srv, http.MethodGet, "/v1/models", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var got []Model
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(got) != 1 || got[0].Name != "model-a" {
		t.Errorf("unexpected models list: %+v", got)
	}
}

// ---- GET /v1/models/{id} ----

func TestGetModel_NotFound_Returns404(t *testing.T) {
	principal := ownerPrincipal(testTenantA)
	srv := newTestServer(principal)

	rec := doJSON(t, srv, http.MethodGet, "/v1/models/"+testTenantB, nil) // valid UUID shape, no such row
	if rec.Code != http.StatusNotFound {
		t.Fatalf("got status %d, want 404, body=%s", rec.Code, rec.Body.String())
	}
}

func TestGetModel_MalformedID_Returns400(t *testing.T) {
	principal := ownerPrincipal(testTenantA)
	srv := newTestServer(principal)

	rec := doJSON(t, srv, http.MethodGet, "/v1/models/not-a-uuid", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("got status %d, want 400, body=%s", rec.Code, rec.Body.String())
	}
}

func TestGetModel_Success(t *testing.T) {
	repo := newFakeRepository()
	created, _ := repo.CreateModel(context.Background(), testTenantA, "model-a", "desc", "team")
	principal := ownerPrincipal(testTenantA)
	srv := newTestServer(principal, withRepository(repo))

	rec := doJSON(t, srv, http.MethodGet, "/v1/models/"+created.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var got Model
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.ID != created.ID {
		t.Errorf("got id %q, want %q", got.ID, created.ID)
	}
}

// ---- POST /v1/models/{id}/versions ----

func TestCreateModelVersion_Success(t *testing.T) {
	repo := newFakeRepository()
	model, _ := repo.CreateModel(context.Background(), testTenantA, "model-a", "", "")
	principal := ownerPrincipal(testTenantA)
	srv := newTestServer(principal, withRepository(repo))

	rec := doJSON(t, srv, http.MethodPost, "/v1/models/"+model.ID+"/versions", map[string]interface{}{
		"version_label":  "v1",
		"feature_schema": map[string]string{"age": "number"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("got status %d, want 201, body=%s", rec.Code, rec.Body.String())
	}
	var got ModelVersion
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.Status != StatusActive {
		t.Errorf("got status %q, want %q", got.Status, StatusActive)
	}
	if got.ModelID != model.ID {
		t.Errorf("got model_id %q, want %q", got.ModelID, model.ID)
	}
}

func TestCreateModelVersion_MissingFeatureSchema_Returns400(t *testing.T) {
	repo := newFakeRepository()
	model, _ := repo.CreateModel(context.Background(), testTenantA, "model-a", "", "")
	principal := ownerPrincipal(testTenantA)
	srv := newTestServer(principal, withRepository(repo))

	rec := doJSON(t, srv, http.MethodPost, "/v1/models/"+model.ID+"/versions", map[string]interface{}{
		"version_label": "v1",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("got status %d, want 400, body=%s", rec.Code, rec.Body.String())
	}
}

func TestCreateModelVersion_ParentModelNotFound_Returns404(t *testing.T) {
	principal := ownerPrincipal(testTenantA)
	srv := newTestServer(principal)

	rec := doJSON(t, srv, http.MethodPost, "/v1/models/"+testTenantB+"/versions", map[string]interface{}{
		"version_label":  "v1",
		"feature_schema": map[string]string{"age": "number"},
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("got status %d, want 404, body=%s", rec.Code, rec.Body.String())
	}
}

// ---- PATCH /v1/models/{id}/versions/{version_id} ----

func TestUpdateModelVersion_StatusUpdate_Success(t *testing.T) {
	repo := newFakeRepository()
	model, _ := repo.CreateModel(context.Background(), testTenantA, "model-a", "", "")
	version, _ := repo.CreateModelVersion(context.Background(), testTenantA, model.ID, "v1", json.RawMessage(`{"a":"number"}`), nil, nil)
	principal := ownerPrincipal(testTenantA)
	srv := newTestServer(principal, withRepository(repo))

	rec := doJSON(t, srv, http.MethodPatch, "/v1/models/"+model.ID+"/versions/"+version.ID, map[string]string{
		"status": "deprecated",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var got ModelVersion
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.Status != StatusDeprecated {
		t.Errorf("got status %q, want %q", got.Status, StatusDeprecated)
	}
}

func TestUpdateModelVersion_InvalidStatus_Returns400(t *testing.T) {
	repo := newFakeRepository()
	model, _ := repo.CreateModel(context.Background(), testTenantA, "model-a", "", "")
	version, _ := repo.CreateModelVersion(context.Background(), testTenantA, model.ID, "v1", json.RawMessage(`{"a":"number"}`), nil, nil)
	principal := ownerPrincipal(testTenantA)
	srv := newTestServer(principal, withRepository(repo))

	rec := doJSON(t, srv, http.MethodPatch, "/v1/models/"+model.ID+"/versions/"+version.ID, map[string]string{
		"status": "not-a-real-status",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("got status %d, want 400, body=%s", rec.Code, rec.Body.String())
	}
}

func TestUpdateModelVersion_MissingStatus_Returns400(t *testing.T) {
	repo := newFakeRepository()
	model, _ := repo.CreateModel(context.Background(), testTenantA, "model-a", "", "")
	version, _ := repo.CreateModelVersion(context.Background(), testTenantA, model.ID, "v1", json.RawMessage(`{"a":"number"}`), nil, nil)
	principal := ownerPrincipal(testTenantA)
	srv := newTestServer(principal, withRepository(repo))

	rec := doJSON(t, srv, http.MethodPatch, "/v1/models/"+model.ID+"/versions/"+version.ID, map[string]string{})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("got status %d, want 400, body=%s", rec.Code, rec.Body.String())
	}
}

func TestUpdateModelVersion_NotFound_Returns404(t *testing.T) {
	repo := newFakeRepository()
	model, _ := repo.CreateModel(context.Background(), testTenantA, "model-a", "", "")
	principal := ownerPrincipal(testTenantA)
	srv := newTestServer(principal, withRepository(repo))

	rec := doJSON(t, srv, http.MethodPatch, "/v1/models/"+model.ID+"/versions/"+testTenantB, map[string]string{
		"status": "deprecated",
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("got status %d, want 404, body=%s", rec.Code, rec.Body.String())
	}
}

// ---- RBAC: all 5 roles ----

func TestRBAC_AllFiveRoles_PerEndpointDecision(t *testing.T) {
	roles := []string{"owner", "admin", "ml_engineer", "viewer", "billing_admin"}
	// Matches packages/rbac-policy/policy.yaml's grants for
	// "model/model_version" exactly (see also
	// packages/rbac-policy/policy_test.go, which tests policy.yaml
	// itself — this test checks that handlers.go actually calls
	// through to whatever the authorizer decides, for every role).
	canWrite := map[string]bool{"owner": true, "admin": true, "ml_engineer": true, "viewer": false, "billing_admin": false}
	canRead := map[string]bool{"owner": true, "admin": true, "ml_engineer": true, "viewer": true, "billing_admin": false}

	for _, role := range roles {
		t.Run(role, func(t *testing.T) {
			authz := newFakeAuthorizer()
			if canRead[role] {
				authz.permit(role, modelVersionResource, actionRead)
			}
			if canWrite[role] {
				authz.permit(role, modelVersionResource, actionCreate)
				authz.permit(role, modelVersionResource, actionUpdate)
			}
			principal := &authmiddleware.Principal{TenantID: testTenantA, Subject: "user", Role: role, AuthMethod: "stub"}
			srv := newTestServer(principal, withAuthorizer(authz))

			createRec := doJSON(t, srv, http.MethodPost, "/v1/models", map[string]string{"name": "m-" + role})
			if canWrite[role] && createRec.Code != http.StatusCreated {
				t.Errorf("create: role %s should be allowed, got %d", role, createRec.Code)
			}
			if !canWrite[role] && createRec.Code != http.StatusForbidden {
				t.Errorf("create: role %s should be forbidden, got %d", role, createRec.Code)
			}

			listRec := doJSON(t, srv, http.MethodGet, "/v1/models", nil)
			if canRead[role] && listRec.Code != http.StatusOK {
				t.Errorf("list: role %s should be allowed, got %d", role, listRec.Code)
			}
			if !canRead[role] && listRec.Code != http.StatusForbidden {
				t.Errorf("list: role %s should be forbidden, got %d", role, listRec.Code)
			}
		})
	}
}

func TestRBAC_Viewer_ReadOnlyAccess(t *testing.T) {
	repo := newFakeRepository()
	model, _ := repo.CreateModel(context.Background(), testTenantA, "model-a", "", "")

	authz := newFakeAuthorizer()
	authz.permit("viewer", modelVersionResource, actionRead)
	// deliberately NOT permitting create/update — viewer is read-only.

	principal := &authmiddleware.Principal{TenantID: testTenantA, Subject: "user", Role: "viewer", AuthMethod: "stub"}
	srv := newTestServer(principal, withAuthorizer(authz), withRepository(repo))

	getRec := doJSON(t, srv, http.MethodGet, "/v1/models/"+model.ID, nil)
	if getRec.Code != http.StatusOK {
		t.Errorf("viewer GET: got %d, want 200", getRec.Code)
	}

	createRec := doJSON(t, srv, http.MethodPost, "/v1/models", map[string]string{"name": "should-fail"})
	if createRec.Code != http.StatusForbidden {
		t.Errorf("viewer POST /v1/models: got %d, want 403", createRec.Code)
	}

	versionRec := doJSON(t, srv, http.MethodPost, "/v1/models/"+model.ID+"/versions", map[string]interface{}{
		"version_label":  "v1",
		"feature_schema": map[string]string{"a": "number"},
	})
	if versionRec.Code != http.StatusForbidden {
		t.Errorf("viewer POST versions: got %d, want 403", versionRec.Code)
	}
}

func TestRBAC_BillingAdmin_DeniedEverything(t *testing.T) {
	// billing_admin has NO grant on model/model_version in
	// policy.yaml, so a fakeAuthorizer with zero permits for it is
	// the accurate simulation.
	authz := newFakeAuthorizer()
	principal := &authmiddleware.Principal{TenantID: testTenantA, Subject: "user", Role: "billing_admin", AuthMethod: "stub"}
	srv := newTestServer(principal, withAuthorizer(authz))

	endpoints := []struct {
		method string
		path   string
		body   interface{}
	}{
		{http.MethodPost, "/v1/models", map[string]string{"name": "x"}},
		{http.MethodGet, "/v1/models", nil},
		{http.MethodGet, "/v1/models/" + testTenantB, nil},
	}
	for _, ep := range endpoints {
		rec := doJSON(t, srv, ep.method, ep.path, ep.body)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s %s: got %d, want 403", ep.method, ep.path, rec.Code)
		}
	}
}
