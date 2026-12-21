package main

import (
	"errors"
	"log"
	"net/http"

	"github.com/feature-drift-platform/packages/audit"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// Fixed bodies. Each not-found body is identical for every cause
// (nonexistent, other tenant, wrong parent) within its operation family,
// so responses never reveal cross-tenant existence.
const (
	msgVersionNotFound = "model version not found"
	msgRuleNotFound    = "alert rule not found"
	msgReferenced      = "alert rule is referenced by alerts; disable it instead"
	msgInternal        = "internal error"
)

type handlers struct {
	repo Repository
	rbac authorizer
	logf func(format string, args ...any)
}

func newHandlers(repo Repository, rbac authorizer) *handlers {
	return &handlers{repo: repo, rbac: rbac, logf: log.Printf}
}

func principalOrUnauthorized(w http.ResponseWriter, r *http.Request) (*authmiddleware.Principal, bool) {
	principal, ok := authmiddleware.FromContext(r.Context())
	if !ok || principal == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return nil, false
	}
	return principal, true
}

// begin runs the steps every handler shares, in the mandatory order:
// principal → RBAC (before any validation or database access) → path
// UUIDs. It returns the path values in the order of names.
func (h *handlers) begin(w http.ResponseWriter, r *http.Request, action string, names ...string) (*authmiddleware.Principal, []string, bool) {
	principal, ok := principalOrUnauthorized(w, r)
	if !ok {
		return nil, nil, false
	}
	if !h.rbac.Authorize(principal.Role, alertRuleResource, action) {
		writeError(w, http.StatusForbidden, "forbidden")
		return nil, nil, false
	}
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
		return nil, nil, false
	}
	return principal, vals, true
}

// tenantOK is the last check before the repository: a tenant claim that
// is not a UUID can never be used in SET LOCAL, so it is a server-side
// configuration fault (500), detected before any SQL or audit call.
func (h *handlers) tenantOK(w http.ResponseWriter, p *authmiddleware.Principal, op string) bool {
	if !isValidUUID(p.TenantID) {
		h.logf("alert-rule-service: %s rejected: malformed tenant claim", op)
		writeError(w, http.StatusInternalServerError, msgInternal)
		return false
	}
	return true
}

// fail maps repository errors to responses. The log line carries only the
// operation and an error class (safeError): never values, bodies, tokens
// or feature names.
func (h *handlers) fail(w http.ResponseWriter, op string, err error, notFound string) {
	var sve *SchemaValidationError
	switch {
	case errors.As(err, &sve):
		writeValidationError(w, sve.Field)
	case errors.Is(err, ErrVersionNotFound):
		writeError(w, http.StatusNotFound, msgVersionNotFound)
	case errors.Is(err, ErrRuleNotFound):
		writeError(w, http.StatusNotFound, notFound)
	case errors.Is(err, ErrReferenced):
		writeError(w, http.StatusConflict, msgReferenced)
	case errors.Is(err, audit.ErrSensitiveContent):
		// r7: credential-like tenant text is the request's fault (400), not a 500.
		writeValidationError(w, fieldError{Field: "body", Message: "request contains credential-like text (for example \"password: ...\" or a bearer token); remove it and retry"})
	default:
		h.logf("alert-rule-service: %s failed: %s", op, safeError(err))
		writeError(w, http.StatusInternalServerError, msgInternal)
	}
}

// CreateAlertRule handles POST /v1/models/{id}/versions/{version_id}/alert-rules.
func (h *handlers) CreateAlertRule(w http.ResponseWriter, r *http.Request) {
	p, ids, ok := h.begin(w, r, actionCreate, "id", "version_id")
	if !ok {
		return
	}
	raw, fe := readBody(w, r)
	if fe != nil {
		writeValidationError(w, *fe)
		return
	}
	in, errs := validateCreate(raw)
	if len(errs) > 0 {
		writeValidationError(w, errs...)
		return
	}
	if !h.tenantOK(w, p, "create") {
		return
	}
	rule, err := h.repo.CreateRule(r.Context(), p, ids[0], ids[1], in)
	if err != nil {
		h.fail(w, "create", err, msgVersionNotFound)
		return
	}
	writeJSON(w, http.StatusCreated, rule)
}

// ListAlertRules handles GET /v1/models/{id}/versions/{version_id}/alert-rules.
func (h *handlers) ListAlertRules(w http.ResponseWriter, r *http.Request) {
	p, ids, ok := h.begin(w, r, actionRead, "id", "version_id")
	if !ok {
		return
	}
	limit, offset, fe := parseListParams(r.URL.Query())
	if fe != nil {
		writeValidationError(w, *fe)
		return
	}
	if !h.tenantOK(w, p, "list") {
		return
	}
	rules, err := h.repo.ListRules(r.Context(), p.TenantID, ids[0], ids[1], limit, offset)
	if err != nil {
		h.fail(w, "list", err, msgVersionNotFound)
		return
	}
	writeJSON(w, http.StatusOK, rules)
}

// UpdateAlertRule handles PATCH /v1/models/{id}/versions/{version_id}/alert-rules/{rule_id}.
func (h *handlers) UpdateAlertRule(w http.ResponseWriter, r *http.Request) {
	p, ids, ok := h.begin(w, r, actionUpdate, "id", "version_id", "rule_id")
	if !ok {
		return
	}
	raw, fe := readBody(w, r)
	if fe != nil {
		writeValidationError(w, *fe)
		return
	}
	patch, errs := validateUpdate(raw)
	if len(errs) > 0 {
		writeValidationError(w, errs...)
		return
	}
	if !h.tenantOK(w, p, "update") {
		return
	}
	rule, err := h.repo.UpdateRule(r.Context(), p, ids[0], ids[1], ids[2], patch)
	if err != nil {
		h.fail(w, "update", err, msgRuleNotFound)
		return
	}
	writeJSON(w, http.StatusOK, rule)
}

// DeleteAlertRule handles DELETE /v1/models/{id}/versions/{version_id}/alert-rules/{rule_id}.
func (h *handlers) DeleteAlertRule(w http.ResponseWriter, r *http.Request) {
	p, ids, ok := h.begin(w, r, actionDelete, "id", "version_id", "rule_id")
	if !ok {
		return
	}
	if !h.tenantOK(w, p, "delete") {
		return
	}
	if err := h.repo.DeleteRule(r.Context(), p, ids[0], ids[1], ids[2]); err != nil {
		h.fail(w, "delete", err, msgRuleNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
