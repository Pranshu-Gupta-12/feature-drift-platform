package main

// Task 36 (ADR-0026; owner decisions D1 split, D2 status + download; D3-D7
// from earlier decisions): the audit-log API, owner only (policy resource
// audit_log), OIDC only, behind the shared auth middleware and the
// active-tenant guard, as fddp_audit_reader in the tenant transaction:
//
//	GET  /v1/audit-log                               the tenant's entries, newest first
//	POST /v1/export/audit-log                        request an export (202)
//	GET  /v1/export/audit-log/{job_id}               its status
//	GET  /v1/export/audit-log/{job_id}/download      the file (JSON Lines)

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

const (
	auditLogResource   = "audit_log"
	defaultPageSize    = 50
	maxPageSize        = 200
	maxPage            = 10000
	maxExportRange     = 366 * 24 * time.Hour
	defaultExportRange = 365 * 24 * time.Hour
	maxFilterBytes     = 255
	maxExportBody      = 4 << 10
)

var (
	errExportNotFound  = errors.New("export not found")
	apiUUIDPattern     = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	apiActionPattern   = regexp.MustCompile(`^[a-z_]+\.[a-z_]+$`)
	apiResourcePattern = regexp.MustCompile(`^[a-z_]{1,64}$`)
)

// AuditLogEntry is the contract's AuditLogEntry (enriched, Task 36).
type AuditLogEntry struct {
	ID            string    `json:"id"`
	EventID       *string   `json:"event_id"`
	EventRef      string    `json:"event_ref"`
	Summary       string    `json:"summary"`
	Action        *string   `json:"action"`
	ResourceType  *string   `json:"resource_type"`
	ResourceID    *string   `json:"resource_id"`
	ActorID       *string   `json:"actor_id"`
	ActorSubject  *string   `json:"actor_subject"`
	ActorType     *string   `json:"actor_type"`
	PayloadSHA256 *string   `json:"payload_sha256"`
	OccurredAt    *string   `json:"occurred_at"`
	CreatedAt     time.Time `json:"created_at"`
}

// Filter is the list's and an export's selection (all optional).
type Filter struct {
	Action       *string    `json:"action,omitempty"`
	ResourceType *string    `json:"resource_type,omitempty"`
	ResourceID   *string    `json:"resource_id,omitempty"`
	From         *time.Time `json:"from,omitempty"`
	To           *time.Time `json:"to,omitempty"`
}

// ExportJob is the contract's ExportJob (enriched, Task 36).
type ExportJob struct {
	JobID      string     `json:"job_id"`
	Status     string     `json:"status"`
	RowCount   *int       `json:"row_count"`
	CreatedAt  time.Time  `json:"created_at"`
	FinishedAt *time.Time `json:"finished_at"`
	ExpiresAt  *time.Time `json:"expires_at"`
	Error      *string    `json:"error"`
	objectKey  string
}

type auditRepository interface {
	List(ctx context.Context, p *authmiddleware.Principal, f Filter, page, size int) ([]AuditLogEntry, error)
	CreateExport(ctx context.Context, p *authmiddleware.Principal, f Filter) (*ExportJob, error)
	GetExport(ctx context.Context, p *authmiddleware.Principal, id string) (*ExportJob, error)
}

type authorizer interface {
	Authorize(role, resource, action string) bool
}

type apiHandlers struct {
	repo  auditRepository
	authz authorizer
	files fileStore
	now   func() time.Time
	logf  func(format string, args ...any)
}

func newAPIHandlers(repo auditRepository, authz authorizer, files fileStore) *apiHandlers {
	return &apiHandlers{repo: repo, authz: authz, files: files, now: time.Now, logf: log.Printf}
}

func newAPIServer(h *apiHandlers, auth authmiddleware.Authenticator) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/audit-log", h.List)
	mux.HandleFunc("POST /v1/export/audit-log", h.Export)
	mux.HandleFunc("GET /v1/export/audit-log/{job_id}", h.ExportStatus)
	mux.HandleFunc("GET /v1/export/audit-log/{job_id}/download", h.Download)
	return authmiddleware.Middleware(auth)(mux)
}

type fieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeAPIError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func writeValidation(w http.ResponseWriter, errs ...fieldError) {
	writeJSON(w, http.StatusBadRequest, map[string][]fieldError{"errors": errs})
}

func (h *apiHandlers) begin(w http.ResponseWriter, r *http.Request, action string) (*authmiddleware.Principal, bool) {
	p, ok := authmiddleware.FromContext(r.Context())
	if !ok || p == nil || p.TenantID == "" {
		writeAPIError(w, http.StatusUnauthorized, "unauthorized")
		return nil, false
	}
	if p.AuthMethod != "oidc" || !h.authz.Authorize(p.Role, auditLogResource, action) {
		writeAPIError(w, http.StatusForbidden, "forbidden")
		return nil, false
	}
	return p, true
}

func cleanText(s string) bool {
	return s != "" && len(s) <= maxFilterBytes && utf8.ValidString(s) && !strings.ContainsAny(s, "\x00\r\n")
}

// parseFilter validates the selection; get reads one value by name.
func parseFilter(get func(string) (string, bool)) (Filter, []fieldError) {
	var f Filter
	var errs []fieldError
	if v, ok := get("action"); ok {
		if !apiActionPattern.MatchString(v) || len(v) > 128 {
			errs = append(errs, fieldError{"action", "must be an audit action such as alert_rule.updated"})
		}
		f.Action = &v
	}
	if v, ok := get("resource_type"); ok {
		if !apiResourcePattern.MatchString(v) {
			errs = append(errs, fieldError{"resource_type", "must be lower-case letters and underscores"})
		}
		f.ResourceType = &v
	}
	if v, ok := get("resource_id"); ok {
		if !cleanText(v) {
			errs = append(errs, fieldError{"resource_id", "must be 1-255 bytes on one line"})
		}
		f.ResourceID = &v
	}
	for _, k := range []struct {
		name string
		dst  **time.Time
	}{{"from", &f.From}, {"to", &f.To}} {
		if v, ok := get(k.name); ok {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				errs = append(errs, fieldError{k.name, "must be an RFC 3339 time"})
				continue
			}
			t = t.UTC()
			*k.dst = &t
		}
	}
	if f.From != nil && f.To != nil && !f.From.Before(*f.To) {
		errs = append(errs, fieldError{"to", "must be after from"})
	}
	return f, errs
}

func queryGetter(r *http.Request) func(string) (string, bool) {
	q := r.URL.Query()
	return func(k string) (string, bool) {
		if !q.Has(k) {
			return "", false
		}
		return q.Get(k), true
	}
}

func intParam(r *http.Request, name string, def, lo, hi int) (int, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		return 0, false
	}
	return n, true
}

// List: GET /v1/audit-log → 200 AuditLogEntry[] (newest first).
func (h *apiHandlers) List(w http.ResponseWriter, r *http.Request) {
	p, ok := h.begin(w, r, "read")
	if !ok {
		return
	}
	known := map[string]bool{"page": true, "page_size": true, "action": true, "resource_type": true, "resource_id": true, "from": true, "to": true}
	for k := range r.URL.Query() {
		if !known[k] {
			writeValidation(w, fieldError{k, "unknown parameter"})
			return
		}
	}
	f, errs := parseFilter(queryGetter(r))
	page, okPage := intParam(r, "page", 1, 1, maxPage)
	size, okSize := intParam(r, "page_size", defaultPageSize, 1, maxPageSize)
	if !okPage {
		errs = append(errs, fieldError{"page", "must be an integer from 1 to 10000"})
	}
	if !okSize {
		errs = append(errs, fieldError{"page_size", "must be an integer from 1 to 200"})
	}
	if len(errs) > 0 {
		writeValidation(w, errs...)
		return
	}
	out, err := h.repo.List(r.Context(), p, f, page, size)
	if err != nil {
		h.fail(w, "list", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// Export: POST /v1/export/audit-log → 202 ExportJob. The body (optional)
// holds the filters; from defaults to 365 days ago, to to now; at most
// 366 days.
func (h *apiHandlers) Export(w http.ResponseWriter, r *http.Request) {
	p, ok := h.begin(w, r, "create")
	if !ok {
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxExportBody))
	if err != nil {
		writeValidation(w, fieldError{"body", "request body too large or unreadable"})
		return
	}
	body := map[string]string{}
	if len(bytes.TrimSpace(raw)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		if err := dec.Decode(&body); err != nil || dec.More() {
			writeValidation(w, fieldError{"body", "must be a JSON object of strings (action, resource_type, resource_id, from, to)"})
			return
		}
	}
	for k := range body {
		switch k {
		case "action", "resource_type", "resource_id", "from", "to":
		default:
			writeValidation(w, fieldError{k, "unknown field"})
			return
		}
	}
	f, errs := parseFilter(func(k string) (string, bool) { v, ok := body[k]; return v, ok })
	now := h.now().UTC() // not rounded: entries of the same second belong to the export
	if f.To == nil {
		f.To = &now
	}
	if f.From == nil {
		from := f.To.Add(-defaultExportRange)
		f.From = &from
	}
	if len(errs) == 0 && (!f.From.Before(*f.To) || f.To.Sub(*f.From) > maxExportRange) {
		errs = append(errs, fieldError{"from", "the range must be positive and at most 366 days"})
	}
	if len(errs) > 0 {
		writeValidation(w, errs...)
		return
	}
	job, err := h.repo.CreateExport(r.Context(), p, f)
	if err != nil {
		h.fail(w, "export", err)
		return
	}
	writeJSON(w, http.StatusAccepted, job)
}

func (h *apiHandlers) job(w http.ResponseWriter, r *http.Request) (*ExportJob, bool) {
	p, ok := h.begin(w, r, "read")
	if !ok {
		return nil, false
	}
	id := r.PathValue("job_id")
	if !apiUUIDPattern.MatchString(id) {
		writeValidation(w, fieldError{"job_id", "must be a UUID"})
		return nil, false
	}
	j, err := h.repo.GetExport(r.Context(), p, id)
	if err != nil {
		h.fail(w, "export status", err)
		return nil, false
	}
	return j, true
}

// ExportStatus: GET /v1/export/audit-log/{job_id} → 200 ExportJob.
func (h *apiHandlers) ExportStatus(w http.ResponseWriter, r *http.Request) {
	if j, ok := h.job(w, r); ok {
		writeJSON(w, http.StatusOK, j)
	}
}

// Download: GET /v1/export/audit-log/{job_id}/download → 200 JSON Lines;
// 409 not finished (or failed), 410 expired.
func (h *apiHandlers) Download(w http.ResponseWriter, r *http.Request) {
	j, ok := h.job(w, r)
	if !ok {
		return
	}
	switch {
	case j.Status == "expired" || (j.ExpiresAt != nil && !h.now().Before(*j.ExpiresAt)):
		writeAPIError(w, http.StatusGone, "the export has expired")
		return
	case j.Status != "completed" || j.objectKey == "":
		writeAPIError(w, http.StatusConflict, "the export is not completed")
		return
	}
	body, size, found, err := h.files.Open(r.Context(), j.objectKey)
	if err != nil {
		h.fail(w, "download", err)
		return
	}
	if !found {
		writeAPIError(w, http.StatusGone, "the export has expired")
		return
	}
	defer body.Close()
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Content-Disposition", `attachment; filename="audit-log-`+j.JobID+`.jsonl"`)
	w.Header().Set("Cache-Control", "no-store")
	if size > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, body)
}

func (h *apiHandlers) fail(w http.ResponseWriter, op string, err error) {
	if errors.Is(err, errExportNotFound) {
		writeAPIError(w, http.StatusNotFound, "export not found")
		return
	}
	h.logf("audit-service: api %s: %s", op, errorClass(err))
	writeAPIError(w, http.StatusInternalServerError, "internal error")
}
