package main

import (
	"log"
	"net/http"
	"time"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

type handlers struct {
	versions VersionRepository
	metrics  MetricsRepository
	rbac     authorizer
	now      func() time.Time
	exports  *exportAPI // Task 39C; nil: the export operations answer 503
}

func newHandlers(versions VersionRepository, metrics MetricsRepository, rbac authorizer) *handlers {
	return &handlers{versions: versions, metrics: metrics, rbac: rbac, now: time.Now}
}

// principalAndAuthorize is steps 1–2 of every request: the principal set
// by the auth middleware (step 1, authentication — the only data access
// before this point is the identity lookup inside the frozen
// authenticators) and the authorization decision (step 2). It writes 401
// or 403 and returns false when the request must stop. No domain data
// has been touched at this point.
func (h *handlers) principalAndAuthorize(w http.ResponseWriter, r *http.Request) (*authmiddleware.Principal, bool) {
	p, ok := authmiddleware.FromContext(r.Context())
	if !ok || p == nil {
		writeError(w, http.StatusUnauthorized, msgUnauthorized)
		return nil, false
	}
	if !mayQuery(h.rbac, p) {
		writeError(w, http.StatusForbidden, msgForbidden)
		return nil, false
	}
	return p, true
}

// Drift handles GET /v1/models/{id}/versions/{version_id}/drift.
//
// Sequence (ADR-0004):
//
//  1. authenticate (middleware)       → 401
//  2. authorize (RBAC / query:read)   → 403
//  3. tenant identity, path UUIDs     → 500 / 400
//  4. raw parameter occurrence counts → 400
//  5. url.ParseQuery of the whole query → 400
//  6. decoded value validation        → 400
//  7. domain access: OLTP version check (404), then TSDB query
//  8. result cap (> 10,000 rows → 400, no data), then 200
func (h *handlers) Drift(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principalAndAuthorize(w, r)
	if !ok {
		return
	}
	// The ONLY tenant source. The OIDC authenticator accepts any
	// non-empty tenant claim; a non-UUID is an internal error, as in the
	// other services.
	tenantID := p.TenantID
	if !isValidUUID(tenantID) {
		log.Printf("query-service: principal has malformed tenant id (auth_method=%s)", p.AuthMethod)
		writeError(w, http.StatusInternalServerError, msgInternal)
		return
	}

	modelID, versionID := r.PathValue("id"), r.PathValue("version_id")
	var pathErrs []fieldError
	if !isValidUUID(modelID) {
		pathErrs = append(pathErrs, fieldError{Field: "id", Message: msgInvalidUUID})
	}
	if !isValidUUID(versionID) {
		pathErrs = append(pathErrs, fieldError{Field: "version_id", Message: msgInvalidUUID})
	}
	if len(pathErrs) > 0 {
		writeValidationError(w, pathErrs...)
		return
	}

	q, errs := parseDriftQuery(r.URL.RawQuery)
	if len(errs) > 0 {
		writeValidationError(w, errs...)
		return
	}

	exists, err := h.versions.VersionExists(r.Context(), tenantID, modelID, versionID)
	if err != nil {
		log.Printf("query-service: version lookup failed: %v", err)
		writeError(w, http.StatusInternalServerError, msgInternal)
		return
	}
	if !exists {
		writeError(w, http.StatusNotFound, msgVersionNotFound)
		return
	}

	// Microsecond precision matches PostgreSQL timestamptz, so the
	// boundaries sent are exactly the boundaries compared.
	to := h.now().UTC().Truncate(time.Microsecond)
	from := to.Add(-q.Window)
	var rows []metricRow
	if q.ReprocessJob != "" {
		// Task 28 (ADR-0018): the job must belong to this version and tenant.
		found, jerr := h.versions.JobExists(r.Context(), tenantID, versionID, q.ReprocessJob)
		if jerr != nil {
			log.Printf("query-service: job lookup failed: %v", jerr)
			writeError(w, http.StatusInternalServerError, msgInternal)
			return
		}
		if !found {
			writeError(w, http.StatusNotFound, msgJobNotFound)
			return
		}
		rows, err = h.metrics.QueryReprocess(r.Context(), tenantID, versionID, q.ReprocessJob, q.Resolution, q.Features, q.Metrics, maxPoints+1)
	} else if q.Resolution == "5m" {
		rows, err = h.metrics.QueryMetrics(r.Context(), tenantID, versionID, from, to, q.Features, q.Metrics, maxPoints+1)
	} else {
		rows, err = h.metrics.QueryRollups(r.Context(), tenantID, versionID, q.Resolution, from, to, q.Features, q.Metrics, maxPoints+1)
	}
	if err != nil {
		log.Printf("query-service: metrics query failed: %v", err)
		writeError(w, http.StatusInternalServerError, msgInternal)
		return
	}
	// The cap is decided on the complete result before anything is
	// built or written: never a partial or truncated success.
	if len(rows) > maxPoints {
		writeValidationError(w, fieldError{Field: paramWindow, Message: msgTooManyPoints})
		return
	}
	writeJSON(w, http.StatusOK, buildSeries(rows))
}

// Distribution handles GET …/features/{feature}/distribution: authenticate
// (middleware), authorize, then 501. It reads no path value, does not
// validate the tenant and touches no repository (ADR-0004: deferred until
// histograms are stored).
func (h *handlers) Distribution(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.principalAndAuthorize(w, r); !ok {
		return
	}
	writeError(w, http.StatusNotImplemented, msgDistributionNYI)
}
