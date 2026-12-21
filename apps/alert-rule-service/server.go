package main

import (
	"net/http"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// newServer registers exactly the four openapi.yaml alert-rule operations
// and Task 33's two alert operations behind the shared, unchanged
// auth-middleware (OIDC in production).
func newServer(h *handlers, auth authmiddleware.Authenticator) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/models/{id}/versions/{version_id}/alert-rules", h.CreateAlertRule)
	mux.HandleFunc("GET /v1/models/{id}/versions/{version_id}/alert-rules", h.ListAlertRules)
	mux.HandleFunc("PATCH /v1/models/{id}/versions/{version_id}/alert-rules/{rule_id}", h.UpdateAlertRule)
	mux.HandleFunc("DELETE /v1/models/{id}/versions/{version_id}/alert-rules/{rule_id}", h.DeleteAlertRule)
	mux.HandleFunc("GET /v1/alerts", h.ListAlerts)
	mux.HandleFunc("PATCH /v1/alerts/{id}", h.UpdateAlert)
	return authmiddleware.Middleware(auth)(mux)
}
