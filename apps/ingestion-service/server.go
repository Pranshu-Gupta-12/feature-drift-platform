package main

import (
	"net/http"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// newServer wires the Task 12 route (and, Task 27, POST /v1/ground-truth) behind the shared
// auth-middleware. In production auth is the APIKeyAuthenticator
// (X-Api-Key, openapi.yaml's ApiKeyAuth); there is no OIDC and no RBAC
// check here — predictions are not an RBAC resource in
// packages/rbac-policy.
func newServer(h *handlers, auth authmiddleware.Authenticator) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/predictions", h.IngestPredictions)
	mux.HandleFunc("POST /v1/ground-truth", h.SubmitGroundTruth)
	return authmiddleware.Middleware(auth)(mux)
}
