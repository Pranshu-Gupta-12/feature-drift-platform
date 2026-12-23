package main

// Task 28 (ADR-0018; owner decisions F1, F3, F5, F6, 2026-12-19): reprocess
// jobs. The registry validates and records a job (reprocess_jobs, migration
// 0029); the batch worker's backfill pool picks pending jobs up and computes
// them. Nothing here starts a computation.

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// currentDetectorVersion is the drift engine's version
// (packages/drift-engine/pyproject.toml); detector_version may only name it
// (owner decision F1). A test keeps the two equal.
const currentDetectorVersion = "0.1.0"

// Reprocess job statuses (migration 0029's CHECK).
const (
	jobPending   = "pending"
	jobRunning   = "running"
	jobCompleted = "completed"
	jobFailed    = "failed"
	jobCancelled = "cancelled"
)

// reprocessLimits are the owner-decided defaults (F5), configurable.
type reprocessLimits struct {
	MaxDays    int // days per job
	MaxWaiting int // pending jobs per tenant
}

func defaultReprocessLimits() reprocessLimits {
	return reprocessLimits{MaxDays: 92, MaxWaiting: 3}
}

// reprocessLimitsFromEnv reads REPROCESS_MAX_DAYS (1-366) and
// REPROCESS_MAX_WAITING (1-100); an invalid value is a startup error.
func reprocessLimitsFromEnv() (reprocessLimits, error) {
	l := defaultReprocessLimits()
	var err error
	if l.MaxDays, err = envInt("REPROCESS_MAX_DAYS", l.MaxDays, 1, 366); err != nil {
		return l, err
	}
	if l.MaxWaiting, err = envInt("REPROCESS_MAX_WAITING", l.MaxWaiting, 1, 100); err != nil {
		return l, err
	}
	return l, nil
}

func envInt(key string, def, lo, hi int) (int, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("%s must be an integer %d-%d", key, lo, hi)
	}
	return n, nil
}

// jobError is a failed job's reason: a code and the failed day, never
// tenant data.
type jobError struct {
	Code string `json:"code"`
	Day  string `json:"day,omitempty"`
}

// ReprocessJob mirrors openapi.yaml's ReprocessJob.
type ReprocessJob struct {
	ID              string     `json:"id"`
	ModelVersionID  string     `json:"model_version_id"`
	BaselineID      string     `json:"baseline_id"`
	From            string     `json:"from"`
	To              string     `json:"to"`
	DetectorVersion string     `json:"detector_version,omitempty"`
	Status          string     `json:"status"`
	CancelRequested bool       `json:"cancel_requested"`
	DaysTotal       int        `json:"days_total"`
	DaysDone        int        `json:"days_done"`
	CreatedAt       time.Time  `json:"created_at"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	FinishedAt      *time.Time `json:"finished_at,omitempty"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	Error           *jobError  `json:"error,omitempty"`
}

// ReprocessJobList mirrors openapi.yaml's ReprocessJobList.
type ReprocessJobList struct {
	Jobs       []ReprocessJob `json:"jobs"`
	NextCursor string         `json:"next_cursor,omitempty"`
}

// reprocessRequest is the body of POST …/reprocess.
type reprocessRequest struct {
	BaselineID      *string `json:"baseline_id"`
	From            *string `json:"from"`
	To              *string `json:"to"`
	DetectorVersion *string `json:"detector_version"`
}

// reprocessInput is a validated request.
type reprocessInput struct {
	BaselineID      string
	From, To        string // YYYY-MM-DD
	DetectorVersion string // "" when absent
	Days            int
	MaxWaiting      int
}

const dayLayout = "2006-01-02"

// validate checks the body against owner decision F1 and the day limit
// (F5); today is the current UTC date.
func (r reprocessRequest) validate(limits reprocessLimits, today time.Time) (reprocessInput, []fieldError) {
	var in reprocessInput
	var errs []fieldError
	if r.BaselineID == nil || !isValidUUID(*r.BaselineID) {
		errs = append(errs, fieldError{Field: "baseline_id", Message: "baseline_id is required and must be a valid UUID"})
	} else {
		in.BaselineID = strings.ToLower(*r.BaselineID)
	}
	from, fromOK := parseDay(r.From)
	if !fromOK {
		errs = append(errs, fieldError{Field: "from", Message: "from is required and must be a date (YYYY-MM-DD)"})
	}
	to, toOK := parseDay(r.To)
	if !toOK {
		errs = append(errs, fieldError{Field: "to", Message: "to is required and must be a date (YYYY-MM-DD)"})
	}
	if fromOK && toOK {
		switch {
		case to.Before(from):
			errs = append(errs, fieldError{Field: "to", Message: "to must not be before from"})
		case to.After(today):
			errs = append(errs, fieldError{Field: "to", Message: "to must not be in the future (UTC)"})
		default:
			in.Days = int(to.Sub(from).Hours()/24) + 1
			if in.Days > limits.MaxDays {
				errs = append(errs, fieldError{Field: "to", Message: fmt.Sprintf("a job covers at most %d days", limits.MaxDays)})
			}
		}
		in.From, in.To = from.Format(dayLayout), to.Format(dayLayout)
	}
	if r.DetectorVersion != nil {
		if *r.DetectorVersion != currentDetectorVersion {
			errs = append(errs, fieldError{Field: "detector_version", Message: "detector_version must be the current drift-engine version (" + currentDetectorVersion + ") or absent"})
		} else {
			in.DetectorVersion = *r.DetectorVersion
		}
	}
	in.MaxWaiting = limits.MaxWaiting
	return in, errs
}

func parseDay(s *string) (time.Time, bool) {
	if s == nil || len(*s) != len(dayLayout) {
		return time.Time{}, false
	}
	d, err := time.Parse(dayLayout, *s)
	if err != nil {
		return time.Time{}, false
	}
	return d, true
}

func utcToday(now time.Time) time.Time {
	y, m, d := now.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// jobCursor is the position after the last job of a page: (created_at, id)
// in the newest-first order.
type jobCursor struct {
	CreatedAt time.Time
	ID        string
}

func (c jobCursor) encode() string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(c.CreatedAt.UnixNano(), 10) + "." + c.ID))
}

func decodeJobCursor(s string) (*jobCursor, bool) {
	if s == "" {
		return nil, true
	}
	if len(s) > 128 {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, false
	}
	ns, id, ok := strings.Cut(string(raw), ".")
	if !ok || !isValidUUID(id) {
		return nil, false
	}
	n, err := strconv.ParseInt(ns, 10, 64)
	if err != nil || n <= 0 {
		return nil, false
	}
	return &jobCursor{CreatedAt: time.Unix(0, n).UTC(), ID: id}, true
}

// Repository errors of the reprocess paths.
var (
	errBaselineNotFound = errors.New("model-registry-service: baseline not found")
	errBaselineNotReady = errors.New("model-registry-service: baseline statistics not ready")
	errBaselineRolling  = errors.New("model-registry-service: a rolling baseline cannot be used by a reprocess job")
	errTooManyWaiting   = errors.New("model-registry-service: too many waiting reprocess jobs")
	errArchiveDeleted   = errors.New("model-registry-service: days no longer in the raw archive")
	errJobFinished      = errors.New("model-registry-service: reprocess job already finished")
)

// TriggerReprocess handles POST /v1/models/{id}/versions/{version_id}/reprocess.
func (h *handlers) TriggerReprocess(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalOrUnauthorized(w, r)
	if !ok || !h.authorize(w, principal, actionUpdate) {
		return
	}
	modelID, versionID, ok := versionPath(w, r)
	if !ok {
		return
	}
	var req reprocessRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeValidationError(w, fieldError{Field: "body", Message: "request body must be valid JSON"})
		return
	}
	in, errs := req.validate(h.limits, utcToday(time.Now()))
	if len(errs) > 0 {
		writeValidationError(w, errs...)
		return
	}
	job, err := h.repo.CreateReprocessJob(r.Context(), principal.TenantID, modelID, versionID, in)
	if err != nil {
		switch {
		case errors.Is(err, ErrNotFound):
			writeError(w, http.StatusNotFound, "model version not found")
		case errors.Is(err, errBaselineNotFound):
			writeError(w, http.StatusNotFound, "baseline not found")
		case errors.Is(err, errBaselineNotReady):
			writeError(w, http.StatusConflict, "the baseline's statistics are not ready")
		case errors.Is(err, errBaselineRolling):
			writeError(w, http.StatusConflict, "a reprocess job needs a static baseline: a rolling baseline changes every night")
		case errors.Is(err, errTooManyWaiting):
			writeError(w, http.StatusTooManyRequests, fmt.Sprintf("at most %d reprocess jobs may wait per tenant", h.limits.MaxWaiting))
		case errors.Is(err, errArchiveDeleted):
			writeValidationError(w, fieldError{Field: "from", Message: "from is older than the tenant's raw-archive retention"})
		default:
			if !writeSensitiveIfAuditRefused(w, err) {
				writeError(w, http.StatusInternalServerError, "internal error")
			}
		}
		return
	}
	writeJSON(w, http.StatusAccepted, job)
}

// ListReprocessJobs handles GET /v1/models/{id}/versions/{version_id}/reprocess-jobs.
func (h *handlers) ListReprocessJobs(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalOrUnauthorized(w, r)
	if !ok || !h.authorize(w, principal, actionRead) {
		return
	}
	modelID, versionID, ok := versionPath(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit := 20
	if v := q.Get("limit"); v != "" || len(q["limit"]) > 0 {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 || len(q["limit"]) > 1 {
			writeValidationError(w, fieldError{Field: "limit", Message: "limit must be an integer 1-100, at most once"})
			return
		}
		limit = n
	}
	cursor, ok := decodeJobCursor(q.Get("cursor"))
	if !ok || len(q["cursor"]) > 1 {
		writeValidationError(w, fieldError{Field: "cursor", Message: "cursor is not valid"})
		return
	}
	jobs, next, err := h.repo.ListReprocessJobs(r.Context(), principal.TenantID, modelID, versionID, limit, cursor)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, "model version not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	out := ReprocessJobList{Jobs: jobs}
	if out.Jobs == nil {
		out.Jobs = []ReprocessJob{}
	}
	if next != nil {
		out.NextCursor = next.encode()
	}
	writeJSON(w, http.StatusOK, out)
}

// GetReprocessJob handles GET /v1/reprocess-jobs/{id}.
func (h *handlers) GetReprocessJob(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalOrUnauthorized(w, r)
	if !ok || !h.authorize(w, principal, actionRead) {
		return
	}
	id := r.PathValue("id")
	if !isValidUUID(id) {
		writeValidationError(w, fieldError{Field: "id", Message: "id must be a valid UUID"})
		return
	}
	job, err := h.repo.GetReprocessJob(r.Context(), principal.TenantID, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, "reprocess job not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, job)
}

// CancelReprocessJob handles POST /v1/reprocess-jobs/{id}/cancel.
func (h *handlers) CancelReprocessJob(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalOrUnauthorized(w, r)
	if !ok || !h.authorize(w, principal, actionUpdate) {
		return
	}
	id := r.PathValue("id")
	if !isValidUUID(id) {
		writeValidationError(w, fieldError{Field: "id", Message: "id must be a valid UUID"})
		return
	}
	job, err := h.repo.CancelReprocessJob(r.Context(), principal.TenantID, id)
	if err != nil {
		switch {
		case errors.Is(err, ErrNotFound):
			writeError(w, http.StatusNotFound, "reprocess job not found")
		case errors.Is(err, errJobFinished):
			writeError(w, http.StatusConflict, "the reprocess job has already finished")
		default:
			if !writeSensitiveIfAuditRefused(w, err) {
				writeError(w, http.StatusInternalServerError, "internal error")
			}
		}
		return
	}
	writeJSON(w, http.StatusAccepted, job)
}

// versionPath reads and checks {id} and {version_id}.
func versionPath(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	modelID, versionID := r.PathValue("id"), r.PathValue("version_id")
	if !isValidUUID(modelID) {
		writeValidationError(w, fieldError{Field: "id", Message: "id must be a valid UUID"})
		return "", "", false
	}
	if !isValidUUID(versionID) {
		writeValidationError(w, fieldError{Field: "version_id", Message: "version_id must be a valid UUID"})
		return "", "", false
	}
	return modelID, versionID, true
}
