package main

import (
	"net/http"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// newServer builds the complete http.Handler for this service: the 5
// Task 11 routes wired to h, wrapped in authmiddleware.Middleware(auth)
// so every request is authenticated before any handler runs (see
// packages/auth-middleware/middleware.go — there is no code path from
// auth failure to a handler being invoked).
//
// Routing uses the standard library's net/http.ServeMux method+path
// patterns (Go 1.22+, this module's declared go directive) — e.g.
// "POST /v1/models/{id}/versions" — rather than a third-party router,
// per Task 11's "Use: Go net/http" requirement. Path parameters are
// read in handlers.go via r.PathValue("id") / r.PathValue("version_id").
func newServer(h *handlers, auth authmiddleware.Authenticator) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/models", h.CreateModel)
	mux.HandleFunc("GET /v1/models", h.ListModels)
	mux.HandleFunc("GET /v1/models/{id}", h.GetModel)
	mux.HandleFunc("POST /v1/models/{id}/versions", h.CreateModelVersion)
	// Task 39E (ADR-0033): the versions of a model, for the Models page.
	mux.HandleFunc("GET /v1/models/{id}/versions", h.ListModelVersions)
	mux.HandleFunc("PATCH /v1/models/{id}/versions/{version_id}", h.UpdateModelVersion)
	// Task 28 (ADR-0018): reprocess jobs.
	mux.HandleFunc("POST /v1/models/{id}/versions/{version_id}/reprocess", h.TriggerReprocess)
	mux.HandleFunc("GET /v1/models/{id}/versions/{version_id}/reprocess-jobs", h.ListReprocessJobs)
	mux.HandleFunc("GET /v1/reprocess-jobs/{id}", h.GetReprocessJob)
	mux.HandleFunc("POST /v1/reprocess-jobs/{id}/cancel", h.CancelReprocessJob)
	// Task 43 (ADR-0035): model repairs and the workspace's training setting.
	mux.HandleFunc("POST /v1/models/{id}/versions/{version_id}/repairs", h.CreateRepair)
	mux.HandleFunc("GET /v1/models/{id}/versions/{version_id}/repairs", h.ListRepairs)
	mux.HandleFunc("GET /v1/repairs/{id}", h.GetRepair)
	mux.HandleFunc("POST /v1/repairs/{id}/approve", h.ApproveRepair)
	mux.HandleFunc("POST /v1/repairs/{id}/reject", h.RejectRepair)
	mux.HandleFunc("GET /v1/repairs/{id}/model", h.DownloadRepairModel)
	mux.HandleFunc("GET /v1/training-setting", h.GetTrainingSetting)
	mux.HandleFunc("PATCH /v1/training-setting", h.UpdateTrainingSetting)

	return authmiddleware.Middleware(auth)(mux)
}
