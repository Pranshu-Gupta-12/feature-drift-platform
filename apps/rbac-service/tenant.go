package main

// Task 35 (ADR-0025; owner decision K1, K2-K6 from earlier decisions):
// workspace settings (GET/PATCH /v1/tenant, owner only) and API keys
// (POST /v1/api-keys, POST /v1/api-keys/{id}/rotate, DELETE /v1/api-keys/{id};
// the existing api_key resource). A key is shown once, stored only as its
// SHA-256 (authmiddleware.HashKey); a rotation keeps the old key working
// for the rotation window (K1: 24 hours by default); a revocation stops it
// now. Never logged or audited: a key, its hash or any part of it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

const (
	defaultRotationWindow = 24 * time.Hour
	minRotationWindow     = time.Minute
	maxRotationWindow     = 7 * 24 * time.Hour
	maxTenantName         = 200
	maxRetentionDays      = 36500
)

// knownScopes are the scopes the services check today: the ingestion
// service ("ingest") and the query service ("query:read").
var knownScopes = map[string]bool{"ingest": true, "query:read": true}

var (
	ErrTenantNotFound = errors.New("tenant not found")
	ErrKeyNotFound    = errors.New("API key not found")
	ErrKeyNotActive   = errors.New("the API key is revoked or already being rotated")
)

// Tenant is the contract's Tenant (with retention_policy, Task 35).
type Tenant struct {
	ID              string          `json:"id"`
	Name            string          `json:"name"`
	Tier            string          `json:"tier"`
	Region          string          `json:"region"`
	RetentionPolicy json.RawMessage `json:"retention_policy"`
}

// TenantChange holds the fields an update sets (nil: unchanged).
type TenantChange struct {
	Name            *string
	RetentionPolicy json.RawMessage
}

// ApiKeyCreated is the contract's ApiKeyCreated: the plaintext key, once.
type ApiKeyCreated struct {
	ID                string     `json:"id"`
	Key               string     `json:"key"`
	Scopes            []string   `json:"scopes"`
	RevokesPreviousAt *time.Time `json:"revokes_previous_at,omitempty"`
}

// newKey is what the repository stores for a new key: never the key itself.
type newKey struct {
	Hash   string
	Scopes []string
}

type tenantRepository interface {
	GetTenant(ctx context.Context, p *authmiddleware.Principal) (*Tenant, error)
	UpdateTenant(ctx context.Context, p *authmiddleware.Principal, c TenantChange) (*Tenant, error)
	CreateApiKey(ctx context.Context, p *authmiddleware.Principal, k newKey) (string, error)
	// RotateApiKey creates k with the old key's scopes (k.Scopes is ignored)
	// and sets the old key's revoked_at to now + window; it returns the new
	// key's id, its scopes and the old key's revoked_at.
	RotateApiKey(ctx context.Context, p *authmiddleware.Principal, oldID string, k newKey, window time.Duration) (string, []string, time.Time, error)
	RevokeApiKey(ctx context.Context, p *authmiddleware.Principal, id string) error
	// ListApiKeys returns up to limit keys after the cursor, newest first,
	// and the cursor of the next page (nil: none).
	ListApiKeys(ctx context.Context, p *authmiddleware.Principal, limit int, after listCursor) ([]ApiKey, *listCursor, error)
}

func rotationWindowFromEnv() (time.Duration, error) {
	v := os.Getenv("API_KEY_ROTATION_WINDOW")
	if v == "" {
		return defaultRotationWindow, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < minRotationWindow || d > maxRotationWindow {
		return 0, fmt.Errorf("API_KEY_ROTATION_WINDOW must be a duration from %s to %s", minRotationWindow, maxRotationWindow)
	}
	return d, nil
}

// normalizeScopes checks a non-empty list of known scopes without
// duplicates and returns it sorted.
func normalizeScopes(in []string) ([]string, bool) {
	if len(in) == 0 || len(in) > len(knownScopes) {
		return nil, false
	}
	seen := map[string]bool{}
	for _, s := range in {
		if !knownScopes[s] || seen[s] {
			return nil, false
		}
		seen[s] = true
	}
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out, true
}

// validRetention accepts {} (keep forever) or exactly
// {"version": 1, "raw_archive_days": N}, N an integer 1-36500 (the 0022
// format the archival worker enforces); it returns the canonical form.
func validRetention(raw json.RawMessage) (json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]json.Number
	if err := dec.Decode(&m); err != nil || m == nil || dec.More() {
		return nil, false
	}
	if len(m) == 0 {
		return json.RawMessage(`{}`), true
	}
	if len(m) != 2 || m["version"] != "1" {
		return nil, false
	}
	days, err := m["raw_archive_days"].Int64()
	if err != nil || days < 1 || days > maxRetentionDays || strings.ContainsAny(string(m["raw_archive_days"]), ".eE") {
		return nil, false
	}
	return json.RawMessage(fmt.Sprintf(`{"version":1,"raw_archive_days":%d}`, days)), true
}

// GetTenant: GET /v1/tenant → 200 Tenant (owner only).
func (h *handlers) GetTenant(w http.ResponseWriter, r *http.Request) {
	p, ok := h.beginOn(w, r, tenantResource, actionRead)
	if !ok {
		return
	}
	t, err := h.repo.GetTenant(r.Context(), p)
	if err != nil {
		h.fail(w, "get tenant", err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

type tenantUpdateRequest struct {
	Name            *string         `json:"name"`
	RetentionPolicy json.RawMessage `json:"retention_policy"`
}

// UpdateTenant: PATCH /v1/tenant → 200 Tenant (owner only). name and/or
// retention_policy; tier, region and status are not changeable.
func (h *handlers) UpdateTenant(w http.ResponseWriter, r *http.Request) {
	p, ok := h.beginOn(w, r, tenantResource, actionUpdate)
	if !ok {
		return
	}
	var in tenantUpdateRequest
	if !decodeStrict(w, r, &in) {
		return
	}
	var c TenantChange
	var errs []fieldError
	if in.Name != nil {
		n := strings.TrimSpace(*in.Name)
		if n == "" || utf8.RuneCountInString(n) > maxTenantName || !utf8.ValidString(n) || strings.ContainsAny(n, "\x00\r\n") {
			errs = append(errs, fieldError{Field: "name", Message: "must be 1-200 characters on one line"})
		}
		c.Name = &n
	}
	if len(in.RetentionPolicy) > 0 {
		rp, ok := validRetention(in.RetentionPolicy)
		if !ok {
			errs = append(errs, fieldError{Field: "retention_policy", Message: `must be {} or {"version": 1, "raw_archive_days": 1-36500}`})
		}
		c.RetentionPolicy = rp
	}
	if in.Name == nil && len(in.RetentionPolicy) == 0 && len(errs) == 0 {
		errs = append(errs, fieldError{Field: "body", Message: "name or retention_policy is required"})
	}
	if len(errs) > 0 {
		writeValidationError(w, errs...)
		return
	}
	t, err := h.repo.UpdateTenant(r.Context(), p, c)
	if err != nil {
		h.fail(w, "update tenant", err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

type apiKeyCreateRequest struct {
	Scopes []string `json:"scopes"`
}

func generateKey() (string, newKey, error) {
	raw, err := authmiddleware.GenerateKey()
	if err != nil {
		return "", newKey{}, err
	}
	return raw, newKey{Hash: authmiddleware.HashKey(raw)}, nil
}

// CreateApiKey: POST /v1/api-keys → 201 ApiKeyCreated (the key, once).
func (h *handlers) CreateApiKey(w http.ResponseWriter, r *http.Request) {
	p, ok := h.beginOn(w, r, apiKeyResource, actionCreate)
	if !ok {
		return
	}
	var in apiKeyCreateRequest
	if !decodeStrict(w, r, &in) {
		return
	}
	scopes, ok := normalizeScopes(in.Scopes)
	if !ok {
		writeValidationError(w, fieldError{Field: "scopes", Message: "must be a non-empty list of ingest and/or query:read, without duplicates"})
		return
	}
	raw, k, err := generateKey()
	if err != nil {
		h.fail(w, "create API key", err)
		return
	}
	k.Scopes = scopes
	id, err := h.repo.CreateApiKey(r.Context(), p, k)
	if err != nil {
		h.fail(w, "create API key", err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, ApiKeyCreated{ID: id, Key: raw, Scopes: scopes})
}

// RotateApiKey: POST /v1/api-keys/{id}/rotate → 201 ApiKeyCreated for the
// new key, with revokes_previous_at = when the old key stops working.
func (h *handlers) RotateApiKey(w http.ResponseWriter, r *http.Request) {
	p, ok := h.beginOn(w, r, apiKeyResource, actionUpdate)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !isValidUUID(id) {
		writeValidationError(w, fieldError{Field: "id", Message: "must be a UUID"})
		return
	}
	raw, k, err := generateKey()
	if err != nil {
		h.fail(w, "rotate API key", err)
		return
	}
	newID, scopes, until, err := h.repo.RotateApiKey(r.Context(), p, id, k, h.rotationWindow)
	if err != nil {
		h.fail(w, "rotate API key", err)
		return
	}
	until = until.UTC()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, ApiKeyCreated{ID: newID, Key: raw, Scopes: scopes, RevokesPreviousAt: &until})
}

// DeleteApiKey: DELETE /v1/api-keys/{id} → 204; a key already revoked is
// 204 too; a key in its rotation window is revoked at once.
func (h *handlers) DeleteApiKey(w http.ResponseWriter, r *http.Request) {
	p, ok := h.beginOn(w, r, apiKeyResource, actionDelete)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !isValidUUID(id) {
		writeValidationError(w, fieldError{Field: "id", Message: "must be a UUID"})
		return
	}
	if err := h.repo.RevokeApiKey(r.Context(), p, id); err != nil {
		h.fail(w, "revoke API key", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
