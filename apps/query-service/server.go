package main

import (
	"net/http"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// newServer registers the two EDD §24 Metrics/Query operations and the three
// drift export operations (Task 39C) behind the shared auth middleware. There is deliberately no CORS
// handling: the service is internal and reached through the API Gateway
// (EDD §11, §28); local dashboard development uses the Vite dev proxy
// (ADR-0004). Go 1.22 method patterns also serve HEAD for GET routes.
func newServer(h *handlers, auth authmiddleware.Authenticator) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models/{id}/versions/{version_id}/drift", h.Drift)
	mux.HandleFunc("GET /v1/models/{id}/versions/{version_id}/features/{feature}/distribution", h.Distribution)
	mux.HandleFunc("POST /v1/export/drift", h.CreateExport)
	mux.HandleFunc("GET /v1/export/drift/{job_id}", h.GetExport)
	mux.HandleFunc("GET /v1/export/drift/{job_id}/download", h.DownloadExport)
	return authmiddleware.Middleware(auth)(mux)
}
