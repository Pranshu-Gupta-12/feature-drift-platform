package main

import (
	"errors"
	"net/http"

	"github.com/feature-drift-platform/packages/audit"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// sensitiveContentError is the 400 returned when the audit capability
// refuses tenant-supplied text that looks like a credential (r7: this was
// a 500 "internal error" although the request was at fault).
var sensitiveContentError = fieldError{Field: "body", Message: "request contains credential-like text (for example \"password: ...\" or a bearer token); remove it and retry"}

// writeSensitiveIfAuditRefused writes that 400 and reports true when err
// is the audit capability's credential-like-content refusal.
func writeSensitiveIfAuditRefused(w http.ResponseWriter, err error) bool {
	if errors.Is(err, audit.ErrSensitiveContent) {
		writeValidationError(w, sensitiveContentError)
		return true
	}
	return false
}

// handlers holds the dependencies every endpoint needs: the
// persistence seam (Repository) and the RBAC decision seam
// (authorizer). Both are interfaces so tests can substitute fakes —
// see handlers_test.go.
type handlers struct {
	repo Repository
	rbac authorizer
	// limits: the reprocess job limits (Task 28, owner decision F5).
	limits reprocessLimits
	// repairLimits: Task 43.
	repairLimits repairLimits
}

func newHandlers(repo Repository, rbac authorizer) *handlers {
	return &handlers{repo: repo, rbac: rbac, limits: defaultReprocessLimits(), repairLimits: defaultRepairLimits()}
}

// principalOrUnauthorized retrieves the authenticated Principal from
// the request context. Middleware (packages/auth-middleware/middleware.go)
// guarantees one is always present for any request that reaches a
// handler wrapped by it — this is a defensive check for the case
// where a handler is invoked outside that path (e.g. directly in a
// test), matching FromContext's own documented contract.
func principalOrUnauthorized(w http.ResponseWriter, r *http.Request) (*authmiddleware.Principal, bool) {
	principal, ok := authmiddleware.FromContext(r.Context())
	if !ok || principal == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return nil, false
	}
	return principal, true
}

// authorize is the single RBAC gate every handler below calls before
// touching the repository. tenant scoping (RLS) and role scoping
// (RBAC) are deliberately two separate checks in two separate places
// — this function performs only the RBAC half; withTenantTx
// (repository_pgx.go) performs the RLS half. Neither substitutes for
// the other (packages/rbac-policy/README.md, "RBAC and RLS are
// independent enforcement layers").
func (h *handlers) authorize(w http.ResponseWriter, principal *authmiddleware.Principal, action string) bool {
	if !h.rbac.Authorize(principal.Role, modelVersionResource, action) {
		writeError(w, http.StatusForbidden, "forbidden")
		return false
	}
	return true
}

// CreateModel handles POST /v1/models.
func (h *handlers) CreateModel(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalOrUnauthorized(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, principal, actionCreate) {
		return
	}

	var req modelCreateRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeValidationError(w, fieldError{Field: "body", Message: "request body must be valid JSON"})
		return
	}
	if errs := req.validate(); len(errs) > 0 {
		writeValidationError(w, errs...)
		return
	}

	// tenantID comes EXCLUSIVELY from the authenticated principal —
	// req carries no tenant_id field at all (modelCreateRequest has
	// none), so there is no client-supplied value that could even be
	// read here by mistake. This is the tenant-spoofing mitigation
	// EDD §28 and packages/auth-middleware/principal.go both require.
	model, err := h.repo.CreateModel(r.Context(), principal.TenantID, req.Name, req.Description, req.OwnerTeam)
	if err != nil {
		if errors.Is(err, ErrConflict) {
			writeError(w, http.StatusConflict, "a model with this name already exists")
			return
		}
		if writeSensitiveIfAuditRefused(w, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusCreated, model)
}

// ListModels handles GET /v1/models.
func (h *handlers) ListModels(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalOrUnauthorized(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, principal, actionRead) {
		return
	}

	models, err := h.repo.ListModels(r.Context(), principal.TenantID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, models)
}

// GetModel handles GET /v1/models/{id}.
func (h *handlers) GetModel(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalOrUnauthorized(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, principal, actionRead) {
		return
	}

	id := r.PathValue("id")
	if !isValidUUID(id) {
		writeValidationError(w, fieldError{Field: "id", Message: "id must be a valid UUID"})
		return
	}

	model, err := h.repo.GetModel(r.Context(), principal.TenantID, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, "model not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, model)
}

// CreateModelVersion handles POST /v1/models/{id}/versions.
func (h *handlers) CreateModelVersion(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalOrUnauthorized(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, principal, actionCreate) {
		return
	}

	modelID := r.PathValue("id")
	if !isValidUUID(modelID) {
		writeValidationError(w, fieldError{Field: "id", Message: "id must be a valid UUID"})
		return
	}

	var req modelVersionCreateRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeValidationError(w, fieldError{Field: "body", Message: "request body must be valid JSON"})
		return
	}
	if errs := req.validate(); len(errs) > 0 {
		writeValidationError(w, errs...)
		return
	}

	version, err := h.repo.CreateModelVersion(r.Context(), principal.TenantID, modelID, req.VersionLabel, req.FeatureSchema, req.PredictionSchema, req.PerformanceSpec)
	if err != nil {
		if errors.Is(err, ErrParentNotFound) {
			writeError(w, http.StatusNotFound, "model not found")
			return
		}
		if errors.Is(err, ErrConflict) {
			writeError(w, http.StatusConflict, "a version with this label already exists for this model")
			return
		}
		if writeSensitiveIfAuditRefused(w, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusCreated, version)
}

// ListModelVersions handles GET /v1/models/{id}/versions (Task 39E).
func (h *handlers) ListModelVersions(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalOrUnauthorized(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, principal, actionRead) {
		return
	}

	modelID := r.PathValue("id")
	if !isValidUUID(modelID) {
		writeValidationError(w, fieldError{Field: "id", Message: "id must be a valid UUID"})
		return
	}

	versions, err := h.repo.ListModelVersions(r.Context(), principal.TenantID, modelID)
	if err != nil {
		if errors.Is(err, ErrParentNotFound) {
			writeError(w, http.StatusNotFound, "model not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, versions)
}

// UpdateModelVersion handles PATCH /v1/models/{id}/versions/{version_id}.
func (h *handlers) UpdateModelVersion(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalOrUnauthorized(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, principal, actionUpdate) {
		return
	}

	modelID := r.PathValue("id")
	versionID := r.PathValue("version_id")
	if !isValidUUID(modelID) {
		writeValidationError(w, fieldError{Field: "id", Message: "id must be a valid UUID"})
		return
	}
	if !isValidUUID(versionID) {
		writeValidationError(w, fieldError{Field: "version_id", Message: "version_id must be a valid UUID"})
		return
	}

	var req modelVersionUpdateRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeValidationError(w, fieldError{Field: "body", Message: "request body must be valid JSON"})
		return
	}
	if errs := req.validate(); len(errs) > 0 {
		writeValidationError(w, errs...)
		return
	}

	var version *ModelVersion
	var err error
	if req.hasSpec() {
		version, err = h.repo.SetModelVersionPerformanceSpec(r.Context(), principal.TenantID, modelID, versionID, req.PerformanceSpec)
	} else {
		version, err = h.repo.UpdateModelVersionStatus(r.Context(), principal.TenantID, modelID, versionID, req.Status)
	}
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, "model version not found")
			return
		}
		var invalid *specInvalidError
		if errors.As(err, &invalid) {
			writeValidationError(w, invalid.errs...)
			return
		}
		if writeSensitiveIfAuditRefused(w, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, version)
}
