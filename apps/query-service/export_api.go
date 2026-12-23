package main

// Task 39C (ADR-0031; owner decision G3 "results only"): downloads of drift
// results as CSV, as a background job (the ADR-0026 pattern):
//
//	POST /v1/export/drift                     request an export (202)
//	GET  /v1/export/drift/{job_id}            its status
//	GET  /v1/export/drift/{job_id}/download   the file
//
// OIDC only, RBAC read on model/model_version: whoever may see the results
// may download them. The request is audited (drift_export.created).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

const (
	csvContentType   = "text/csv; charset=utf-8"
	dayFormat        = "2006-01-02"
	maxExportDays    = 366
	maxExportBody    = 64 << 10 // 50 names of 256 bytes, escaped, fit
	maxOpenExports   = 3        // as for reprocess jobs (Task 28)
	downloadDeadline = 2 * time.Minute

	msgExportsOff        = "drift exports are not enabled"
	msgExportNotFound    = "export not found"
	msgExportNotReady    = "the export is not completed"
	msgExportExpired     = "the export has expired"
	msgTooManyExports    = "this workspace already has 3 exports waiting; try again when one has finished"
	msgExportBody        = "must be one JSON object with model_version_id and optionally resolution, from, to, feature_names and metric_types"
	msgExportResolution  = "must be 1d (default) or 1h"
	msgExportDay         = "must be a UTC day, YYYY-MM-DD"
	msgExportFuture      = "must not be after today (UTC)"
	msgExportRange       = "must not be after to; at most 366 days"
	msgExportFeatures    = "must be 1-50 names, each 1-256 bytes of valid UTF-8 without NUL"
	msgExportMetrics     = "must be a non-empty list of drift, accuracy or regression metric names"
	msgExportConceptOnly = "accuracy and regression metrics are daily values: use resolution 1d"
)

var (
	errExportNotFound  = errors.New("query-service: export not found")
	errVersionNotFound = errors.New("query-service: model version not found")
	errTooManyExports  = errors.New("query-service: too many open exports")
)

// exportRequest is a validated request; From and To are UTC days, both
// included. Nil lists mean everything.
type exportRequest struct {
	VersionID  string
	Resolution string
	From, To   time.Time
	Features   []string
	Metrics    []string
}

// exportJob is the contract's ExportJob.
type exportJob struct {
	JobID      string     `json:"job_id"`
	Status     string     `json:"status"`
	RowCount   *int       `json:"row_count"`
	CreatedAt  time.Time  `json:"created_at"`
	FinishedAt *time.Time `json:"finished_at"`
	ExpiresAt  *time.Time `json:"expires_at"`
	Error      *string    `json:"error"`
	objectKey  string
}

type exportRepository interface {
	// Create stores and audits the job: errVersionNotFound, errTooManyExports.
	Create(ctx context.Context, p *authmiddleware.Principal, r exportRequest) (*exportJob, error)
	// Get returns errExportNotFound for a missing or another tenant's job.
	Get(ctx context.Context, tenantID, jobID string) (*exportJob, error)
}

type exportAPI struct {
	repo  exportRepository
	files fileStore
}

// beginExport authorizes the request; the export operations take human
// credentials only.
func (h *handlers) beginExport(w http.ResponseWriter, r *http.Request) (*authmiddleware.Principal, bool) {
	p, ok := authmiddleware.FromContext(r.Context())
	if !ok || p == nil {
		writeError(w, http.StatusUnauthorized, msgUnauthorized)
		return nil, false
	}
	if p.AuthMethod != authMethodOIDC { // as every OIDC-only operation answers a key
		writeError(w, http.StatusUnauthorized, msgUnauthorized)
		return nil, false
	}
	if !h.rbac.Authorize(p.Role, modelVersionResource, actionRead) {
		writeError(w, http.StatusForbidden, msgForbidden)
		return nil, false
	}
	if !isValidUUID(p.TenantID) {
		log.Printf("query-service: principal has malformed tenant id (auth_method=%s)", p.AuthMethod)
		writeError(w, http.StatusInternalServerError, msgInternal)
		return nil, false
	}
	if h.exports == nil {
		writeError(w, http.StatusServiceUnavailable, msgExportsOff)
		return nil, false
	}
	return p, true
}

// parseExportRequest validates the body; today is the current UTC day.
// Messages are fixed and never echo a submitted value.
func parseExportRequest(raw []byte, today time.Time) (exportRequest, []fieldError) {
	var b struct {
		ModelVersionID *string   `json:"model_version_id"`
		Resolution     *string   `json:"resolution"`
		From           *string   `json:"from"`
		To             *string   `json:"to"`
		FeatureNames   *[]string `json:"feature_names"`
		MetricTypes    *[]string `json:"metric_types"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil {
		return exportRequest{}, []fieldError{{"body", msgExportBody}}
	}
	if _, err := dec.Token(); err != io.EOF {
		return exportRequest{}, []fieldError{{"body", msgExportBody}}
	}
	q := exportRequest{Resolution: "1d"}
	var errs []fieldError
	if b.ModelVersionID == nil || !isValidUUID(*b.ModelVersionID) {
		errs = append(errs, fieldError{"model_version_id", msgInvalidUUID})
	} else {
		q.VersionID = strings.ToLower(*b.ModelVersionID)
	}
	if b.Resolution != nil {
		if q.Resolution = *b.Resolution; q.Resolution != "1d" && q.Resolution != "1h" {
			errs = append(errs, fieldError{"resolution", msgExportResolution})
		}
	}
	day := func(field string, v *string, def time.Time) time.Time {
		if v == nil {
			return def
		}
		d, err := time.Parse(dayFormat, *v)
		if err != nil || d.Year() < 2000 {
			errs = append(errs, fieldError{field, msgExportDay})
			return def
		}
		return d
	}
	dayErrs := len(errs)
	q.To = day("to", b.To, today)
	q.From = day("from", b.From, q.To.AddDate(0, 0, -364))
	if len(errs) == dayErrs {
		if q.To.After(today) {
			errs = append(errs, fieldError{"to", msgExportFuture})
		} else if q.From.After(q.To) || !q.From.AddDate(0, 0, maxExportDays).After(q.To) {
			errs = append(errs, fieldError{"from", msgExportRange})
		}
	}
	if b.FeatureNames != nil {
		f, ok := distinct(*b.FeatureNames, validFeatureName)
		if !ok || len(f) == 0 || len(f) > maxDistinctFeatures {
			errs = append(errs, fieldError{"feature_names", msgExportFeatures})
		}
		q.Features = f
	}
	if b.MetricTypes != nil {
		m, ok := distinct(*b.MetricTypes, func(s string) bool { return allowedMetricTypes[s] || conceptMetricTypes[s] })
		if !ok || len(m) == 0 {
			errs = append(errs, fieldError{"metric_types", msgExportMetrics})
		} else if q.Resolution == "1h" {
			for _, s := range m {
				if conceptMetricTypes[s] {
					errs = append(errs, fieldError{"metric_types", msgExportConceptOnly})
					break
				}
			}
		}
		q.Metrics = m
	}
	if len(errs) > 0 {
		return exportRequest{}, errs
	}
	return q, nil
}

// CreateExport: POST /v1/export/drift → 202 ExportJob.
func (h *handlers) CreateExport(w http.ResponseWriter, r *http.Request) {
	p, ok := h.beginExport(w, r)
	if !ok {
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxExportBody))
	if err != nil {
		writeValidationError(w, fieldError{"body", msgExportBody})
		return
	}
	q, errs := parseExportRequest(raw, h.now().UTC().Truncate(24*time.Hour))
	if len(errs) > 0 {
		writeValidationError(w, errs...)
		return
	}
	j, err := h.exports.repo.Create(r.Context(), p, q)
	switch {
	case errors.Is(err, errVersionNotFound):
		writeError(w, http.StatusNotFound, msgVersionNotFound)
	case errors.Is(err, errTooManyExports):
		writeError(w, http.StatusTooManyRequests, msgTooManyExports)
	case err != nil:
		log.Printf("query-service: create export failed: %v", err)
		writeError(w, http.StatusInternalServerError, msgInternal)
	default:
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusAccepted, j)
	}
}

func (h *handlers) findExport(w http.ResponseWriter, r *http.Request) (*exportJob, bool) {
	p, ok := h.beginExport(w, r)
	if !ok {
		return nil, false
	}
	id := r.PathValue("job_id")
	if !isValidUUID(id) {
		writeValidationError(w, fieldError{"job_id", msgInvalidUUID})
		return nil, false
	}
	j, err := h.exports.repo.Get(r.Context(), p.TenantID, id)
	if errors.Is(err, errExportNotFound) {
		writeError(w, http.StatusNotFound, msgExportNotFound)
		return nil, false
	}
	if err != nil {
		log.Printf("query-service: read export failed: %v", err)
		writeError(w, http.StatusInternalServerError, msgInternal)
		return nil, false
	}
	w.Header().Set("Cache-Control", "no-store")
	return j, true
}

// GetExport: GET /v1/export/drift/{job_id} → 200 ExportJob.
func (h *handlers) GetExport(w http.ResponseWriter, r *http.Request) {
	if j, ok := h.findExport(w, r); ok {
		writeJSON(w, http.StatusOK, j)
	}
}

// DownloadExport: GET /v1/export/drift/{job_id}/download → 200 CSV; 409 not
// completed (or failed), 410 expired.
func (h *handlers) DownloadExport(w http.ResponseWriter, r *http.Request) {
	j, ok := h.findExport(w, r)
	if !ok {
		return
	}
	switch {
	case j.Status == "expired" || (j.ExpiresAt != nil && !h.now().Before(*j.ExpiresAt)):
		writeError(w, http.StatusGone, msgExportExpired)
		return
	case j.Status != "completed" || j.objectKey == "":
		writeError(w, http.StatusConflict, msgExportNotReady)
		return
	}
	body, size, found, err := h.exports.files.Open(r.Context(), j.objectKey)
	if err != nil {
		log.Printf("query-service: open export failed: %v", err)
		writeError(w, http.StatusInternalServerError, msgInternal)
		return
	}
	if !found {
		writeError(w, http.StatusGone, msgExportExpired)
		return
	}
	defer body.Close()
	// A large file may take longer than the server's 30 s write timeout.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(downloadDeadline))
	w.Header().Set("Content-Type", csvContentType)
	w.Header().Set("Content-Disposition", `attachment; filename="drift-`+j.JobID+`.csv"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if size > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, body)
}
