package main

import (
	"net/http"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// newServer wires the Task 12 route (and, Task 27, POST /v1/ground-truth; Task 38, batch upload) behind the shared
// auth-middleware. In production auth is the APIKeyAuthenticator
// (X-Api-Key, openapi.yaml's ApiKeyAuth); there is no OIDC and no RBAC
// check here — predictions are not an RBAC resource in
// packages/rbac-policy.
func newServer(h *handlers, auth authmiddleware.Authenticator) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/predictions", h.IngestPredictions)
	mux.HandleFunc("POST /v1/ground-truth", h.SubmitGroundTruth)
	// Task 38 (ADR-0028): batch upload.
	mux.HandleFunc("POST /v1/predictions/batch-upload/files", h.CreateBatchFile)
	mux.HandleFunc("POST /v1/predictions/batch-upload", h.RegisterBatchUpload)
	mux.HandleFunc("GET /v1/predictions/batch-upload/{batch_job_id}", h.GetBatchUpload)
	return authmiddleware.Middleware(auth)(mux)
}
