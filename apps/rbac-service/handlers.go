package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"time"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// userResource is the existing resource in packages/rbac-policy/policy.yaml
// (EDD §23 "User/Role Management"). policy.yaml is not modified: only the
// owner may create, read, update and delete.
const userResource = "user/role_management"

// Task 35 (ADR-0025): workspace settings (owner read/update only) and the
// existing api_key resource (owner and admin manage; ML engineer reads).
const (
	tenantResource = "tenant"
	apiKeyResource = "api_key"
)

const (
	actionCreate = "create"
	actionRead   = "read"
	actionUpdate = "update"
	actionDelete = "delete"
)

// authorizer is satisfied by *rbacpolicy.Policy (and by fakes in tests).
type authorizer interface {
	Authorize(role, resource, action string) bool
}

// maxBodyBytes bounds a request body (4 KiB is ample for an e-mail and a role).
const maxBodyBytes int64 = 4 << 10

type handlers struct {
	repo  repository
	authz authorizer
	idp   identityAdmin
	logf  func(format string, args ...any)
	// rotationWindow: how long a rotated key keeps working (Task 35, K1).
	rotationWindow time.Duration
}

func newHandlers(repo repository, authz authorizer, idp identityAdmin) *handlers {
	return &handlers{repo: repo, authz: authz, idp: idp, logf: log.Printf, rotationWindow: defaultRotationWindow}
}

// begin returns the principal when it may perform action on user
// management (owner only), else writes the error.
func (h *handlers) begin(w http.ResponseWriter, r *http.Request, action string) (*authmiddleware.Principal, bool) {
	return h.beginOn(w, r, userResource, action)
}

// beginOn returns the principal when it may perform action on resource,
// else writes the error (401 without a principal; 403 for an API key or a
// role the policy does not grant).
func (h *handlers) beginOn(w http.ResponseWriter, r *http.Request, resource, action string) (*authmiddleware.Principal, bool) {
	p, ok := authmiddleware.FromContext(r.Context())
	if !ok || p == nil || p.TenantID == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return nil, false
	}
	if p.AuthMethod != "oidc" || !h.authz.Authorize(p.Role, resource, action) {
		writeError(w, http.StatusForbidden, "forbidden")
		return nil, false
	}
	return p, true
}

// decodeStrict reads one JSON object with only known fields.
func decodeStrict(w http.ResponseWriter, r *http.Request, dst any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		writeValidationError(w, fieldError{Field: "body", Message: "request body too large or unreadable"})
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil || dec.More() {
		writeValidationError(w, fieldError{Field: "body", Message: "must be a JSON object with only the documented fields"})
		return false
	}
	return true
}

type inviteRequest struct {
	Email *string `json:"email"`
	Role  *string `json:"role"`
}

type roleRequest struct {
	Role *string `json:"role"`
}

func validRole(s *string) bool { return s != nil && roles[*s] }

// InviteUser: POST /v1/users/invite → 201 User (status "invited").
func (h *handlers) InviteUser(w http.ResponseWriter, r *http.Request) {
	p, ok := h.begin(w, r, actionCreate)
	if !ok {
		return
	}
	var in inviteRequest
	if !decodeStrict(w, r, &in) {
		return
	}
	var errs []fieldError
	email := ""
	if in.Email != nil {
		email, _ = normalizeEmail(*in.Email)
	}
	if email == "" {
		errs = append(errs, fieldError{Field: "email", Message: "must be an e-mail address of at most 320 bytes"})
	}
	if !validRole(in.Role) {
		errs = append(errs, fieldError{Field: "role", Message: "must be one of owner, admin, ml_engineer, viewer, billing_admin"})
	}
	if len(errs) > 0 {
		writeValidationError(w, errs...)
		return
	}
	u, err := h.repo.Invite(r.Context(), p, email, *in.Role)
	if err != nil {
		h.fail(w, "invite", err)
		return
	}
	writeJSON(w, http.StatusCreated, u)
}

// UpdateUserRole: PATCH /v1/users/{id}/role → 200 User.
func (h *handlers) UpdateUserRole(w http.ResponseWriter, r *http.Request) {
	p, ok := h.begin(w, r, actionUpdate)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !isValidUUID(id) {
		writeValidationError(w, fieldError{Field: "id", Message: "must be a UUID"})
		return
	}
	var in roleRequest
	if !decodeStrict(w, r, &in) {
		return
	}
	if !validRole(in.Role) {
		writeValidationError(w, fieldError{Field: "role", Message: "must be one of owner, admin, ml_engineer, viewer, billing_admin"})
		return
	}
	role := *in.Role
	u, err := h.repo.UpdateRole(r.Context(), p, id, role, func(ctx context.Context, subject string) error {
		return h.idp.UpdateRoleIfCurrent(ctx, subject, p.TenantID, role)
	})
	if err != nil {
		h.fail(w, "update role", err)
		return
	}
	writeJSON(w, http.StatusOK, u)
}

// DeleteUser: DELETE /v1/users/{id} → 204.
func (h *handlers) DeleteUser(w http.ResponseWriter, r *http.Request) {
	p, ok := h.begin(w, r, actionDelete)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !isValidUUID(id) {
		writeValidationError(w, fieldError{Field: "id", Message: "must be a UUID"})
		return
	}
	err := h.repo.Delete(r.Context(), p, id, func(ctx context.Context, subject string) error {
		return h.idp.RevokeIfCurrent(ctx, subject, p.TenantID)
	})
	if err != nil {
		h.fail(w, "delete", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// signInRequest is what the gateway sends after it verified the ID token.
type signInRequest struct {
	Subject       *string `json:"subject"`
	Email         *string `json:"email"`
	EmailVerified *bool   `json:"email_verified"`
	Name          *string `json:"name"`
}

// SignIn: POST /internal/v1/sign-in (gateway only) → 200 SignInResult,
// 403 {"error":"email_not_verified" | "no_access"}.
func (h *handlers) SignIn(w http.ResponseWriter, r *http.Request) {
	var in signInRequest
	if !decodeStrict(w, r, &in) {
		return
	}
	if in.Subject == nil || !subjectPattern.MatchString(*in.Subject) {
		writeValidationError(w, fieldError{Field: "subject", Message: "must be the ID token's subject"})
		return
	}
	email := ""
	if in.Email != nil {
		email, _ = normalizeEmail(*in.Email)
	}
	if email == "" || in.EmailVerified == nil || !*in.EmailVerified {
		writeError(w, http.StatusForbidden, "email_not_verified")
		return
	}
	name := ""
	if in.Name != nil {
		name = *in.Name
	}
	res, err := h.repo.SignIn(r.Context(), *in.Subject, email, true, workspaceName(name, email))
	switch {
	case errors.Is(err, ErrEmailNotVerified):
		writeError(w, http.StatusForbidden, "email_not_verified")
		return
	case errors.Is(err, ErrNoAccess):
		writeError(w, http.StatusForbidden, "no_access")
		return
	case err != nil:
		h.fail(w, "sign-in", err)
		return
	}
	if err := h.idp.SetMembership(r.Context(), *in.Subject, res.TenantID, res.Role); err != nil {
		h.fail(w, "sign-in", err)
		return
	}
	if res.Created {
		h.logf("rbac-service: sign-in: new workspace created")
	}
	writeJSON(w, http.StatusOK, res)
}

// fail maps repository errors to the contract's statuses; anything else is
// logged without request content and answered 500 (503 when the identity
// provider is unreachable).
func (h *handlers) fail(w http.ResponseWriter, op string, err error) {
	switch {
	case errors.Is(err, ErrUserNotFound):
		writeError(w, http.StatusNotFound, "user not found")
	case errors.Is(err, ErrUserExists):
		writeError(w, http.StatusConflict, "a user with this e-mail already exists in this tenant")
	case errors.Is(err, ErrLastOwner):
		writeError(w, http.StatusConflict, "the last owner cannot be removed or demoted")
	case errors.Is(err, ErrKeyNotFound):
		writeError(w, http.StatusNotFound, "API key not found")
	case errors.Is(err, ErrKeyNotActive):
		writeError(w, http.StatusConflict, "the API key is revoked or already being rotated")
	case errors.Is(err, ErrTenantNotFound):
		writeError(w, http.StatusNotFound, "tenant not found")
	case errors.Is(err, ErrIdentity):
		h.logf("rbac-service: %s: %s", op, safeError(err))
		writeError(w, http.StatusServiceUnavailable, "identity provider unavailable")
	default:
		h.logf("rbac-service: %s: %s", op, safeError(err))
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}
