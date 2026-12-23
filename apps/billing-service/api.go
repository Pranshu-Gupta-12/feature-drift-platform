package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"time"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// billingResource is the policy resource of usage and invoices: owner and
// billing admin manage it, admin reads it (EDD §23, policy.yaml).
const billingResource = "billing/invoice"

// UsageSummary is the contract's UsageSummary.
type UsageSummary struct {
	TenantID            string     `json:"tenant_id"`
	Period              string     `json:"period"`
	PredictionsIngested int64      `json:"predictions_ingested"`
	StorageBytes        int64      `json:"storage_bytes"`
	StorageMeasuredAt   *time.Time `json:"storage_measured_at"`
}

type usageRepository interface {
	Usage(ctx context.Context, tenantID, period string) (*UsageSummary, error)
}

type authorizer interface {
	Authorize(role, resource, action string) bool
}

type apiHandlers struct {
	repo  usageRepository
	authz authorizer
	now   func() time.Time
	logf  func(format string, args ...any)
}

func newAPIHandlers(repo usageRepository, authz authorizer) *apiHandlers {
	return &apiHandlers{repo: repo, authz: authz, now: time.Now, logf: log.Printf}
}

func newAPIServer(h *apiHandlers, auth authmiddleware.Authenticator) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/usage", h.Usage)
	return authmiddleware.Middleware(auth)(mux)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// Usage: GET /v1/usage → 200 UsageSummary for the current UTC month.
func (h *apiHandlers) Usage(w http.ResponseWriter, r *http.Request) {
	p, ok := authmiddleware.FromContext(r.Context())
	if !ok || p == nil || p.TenantID == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if p.AuthMethod != "oidc" || !h.authz.Authorize(p.Role, billingResource, "read") {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	u, err := h.repo.Usage(r.Context(), p.TenantID, periodOf(h.now()))
	if err != nil {
		h.logf("billing-service: api usage: %s", errorClass(err))
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, u)
}
