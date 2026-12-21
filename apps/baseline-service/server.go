package main

import (
	"net/http"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// newServer registers exactly the three openapi.yaml baseline operations
// (EDD §24's two plus Task 32's list) behind the shared auth-middleware
// (OIDC in production).
func newServer(h *handlers, auth authmiddleware.Authenticator) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/models/{id}/versions/{version_id}/baselines", h.CreateBaseline)
	mux.HandleFunc("GET /v1/models/{id}/versions/{version_id}/baselines", h.ListBaselines)
	mux.HandleFunc("GET /v1/models/{id}/versions/{version_id}/baselines/{baseline_id}", h.GetBaseline)
	return authmiddleware.Middleware(auth)(mux)
}
