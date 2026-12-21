package main

import (
	"encoding/base64"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Task 32 (ADR-0022): GET /v1/models/{id}/versions/{version_id}/baselines,
// the baselines of one model version, newest first, for the dashboard's
// reprocess form. Read-only, in the same tenant transaction as GetBaseline;
// human credentials only (enforced by the API Gateway's route, as for the
// reprocess-job operations).

const (
	listDefaultLimit = 20
	listMaxLimit     = 100
)

// baselineCursor is the position after the last baseline of a page:
// (created_at, id) in the newest-first order. Same encoding as the model
// registry's reprocess-job cursor.
type baselineCursor struct {
	CreatedAt time.Time
	ID        string
}

func (c baselineCursor) encode() string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(c.CreatedAt.UnixNano(), 10) + "." + c.ID))
}

func decodeBaselineCursor(s string) (*baselineCursor, bool) {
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
	return &baselineCursor{CreatedAt: time.Unix(0, n).UTC(), ID: id}, true
}

// ListBaselines handles GET /v1/models/{id}/versions/{version_id}/baselines.
func (h *handlers) ListBaselines(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalOrUnauthorized(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, principal, actionRead) {
		return
	}
	ids, ok := validatePathUUIDs(w, r, "id", "version_id")
	if !ok {
		return
	}
	q := r.URL.Query()
	limit := listDefaultLimit
	if len(q["limit"]) > 0 {
		n, err := strconv.Atoi(q.Get("limit"))
		if err != nil || n < 1 || n > listMaxLimit || len(q["limit"]) > 1 {
			writeValidationError(w, fieldError{Field: "limit", Message: "limit must be an integer 1-100, at most once"})
			return
		}
		limit = n
	}
	cursor, ok := decodeBaselineCursor(q.Get("cursor"))
	if !ok || len(q["cursor"]) > 1 {
		writeValidationError(w, fieldError{Field: "cursor", Message: "cursor is not valid"})
		return
	}
	items, next, err := h.repo.ListBaselines(r.Context(), principal.TenantID, ids[0], ids[1], limit, cursor)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, msgVersionNotFound)
		return
	}
	if err != nil {
		log.Printf("baseline-service: list baselines failed: %v", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	out := BaselineList{Baselines: items}
	if out.Baselines == nil {
		out.Baselines = []BaselineSummary{}
	}
	if next != nil {
		out.NextCursor = next.encode()
	}
	writeJSON(w, http.StatusOK, out)
}
