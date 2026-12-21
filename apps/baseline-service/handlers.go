package main

import (
	"errors"
	"log"
	"net/http"

	"github.com/feature-drift-platform/packages/audit"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// Identical bodies for every not-found cause (nonexistent, other tenant,
// wrong parent) so responses never reveal cross-tenant existence.
const (
	msgVersionNotFound  = "model version not found"
	msgBaselineNotFound = "baseline not found"
	msgRollingNYI       = "rolling baselines are not implemented; only type \"static\" is supported"
)

type handlers struct {
	repo Repository
	rbac authorizer
}

func newHandlers(repo Repository, rbac authorizer) *handlers {
	return &handlers{repo: repo, rbac: rbac}
}

// principalOrUnauthorized and authorize follow
// apps/model-registry-service/handlers.go exactly.
func principalOrUnauthorized(w http.ResponseWriter, r *http.Request) (*authmiddleware.Principal, bool) {
	principal, ok := authmiddleware.FromContext(r.Context())
	if !ok || principal == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return nil, false
	}
	return principal, true
}

func (h *handlers) authorize(w http.ResponseWriter, principal *authmiddleware.Principal, action string) bool {
	if !h.rbac.Authorize(principal.Role, baselineResource, action) {
		writeError(w, http.StatusForbidden, "forbidden")
		return false
	}
	return true
}

func validatePathUUIDs(w http.ResponseWriter, r *http.Request, names ...string) ([]string, bool) {
	var errs []fieldError
	vals := make([]string, len(names))
	for i, n := range names {
		vals[i] = r.PathValue(n)
		if !isValidUUID(vals[i]) {
			errs = append(errs, fieldError{Field: n, Message: n + " must be a valid UUID"})
		}
	}
	if len(errs) > 0 {
		writeValidationError(w, errs...)
		return nil, false
	}
	return vals, true
}

// CreateBaseline handles POST /v1/models/{id}/versions/{version_id}/baselines.
// Order: authenticate → RBAC (before any DB access) → path UUIDs →
// bounded body → contract validation (rolling → 501) → one RLS
// transaction (parent check + insert) → 201.
func (h *handlers) CreateBaseline(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalOrUnauthorized(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, principal, actionCreate) {
		return
	}
	ids, ok := validatePathUUIDs(w, r, "id", "version_id")
	if !ok {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	outcome, pointer, errs := decodeCreateRequest(r.Body)
	switch outcome {
	case outcomeInvalid:
		writeValidationError(w, errs...)
		return
	case outcomeRollingNYI:
		writeError(w, http.StatusNotImplemented, msgRollingNYI)
		return
	}
	if err := pointerTenantProblem(pointer, principal.TenantID); err != nil {
		writeValidationError(w, fieldError{Field: "reference_pointer", Message: err.Error()})
		return
	}

	// The tenant is Principal.TenantID — never a path, body, query or
	// header value.
	b, err := h.repo.CreateStaticBaseline(r.Context(), principal.TenantID, ids[0], ids[1], pointer)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, msgVersionNotFound)
		return
	}
	if errors.Is(err, audit.ErrSensitiveContent) {
		// r7: credential-like tenant text is the request's fault (400), not a 500.
		writeValidationError(w, fieldError{Field: "reference_pointer", Message: "request contains credential-like text (for example \"password: ...\" or a bearer token); remove it and retry"})
		return
	}
	if err != nil {
		log.Printf("baseline-service: create baseline failed: %v", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusCreated, b)
}

// GetBaseline handles GET /v1/models/{id}/versions/{version_id}/baselines/{baseline_id}.
func (h *handlers) GetBaseline(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalOrUnauthorized(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, principal, actionRead) {
		return
	}
	ids, ok := validatePathUUIDs(w, r, "id", "version_id", "baseline_id")
	if !ok {
		return
	}
	b, err := h.repo.GetBaseline(r.Context(), principal.TenantID, ids[0], ids[1], ids[2])
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, msgBaselineNotFound)
		return
	}
	if err != nil {
		log.Printf("baseline-service: get baseline failed: %v", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, b)
}
