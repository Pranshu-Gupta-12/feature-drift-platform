package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// Task 45 (ADR-0037): GET /v1/users (owner) and GET /v1/api-keys (owner,
// admin, ML engineer: the policy's read action), newest first, for the
// dashboard's Settings page. Read-only; the paging is the baseline
// service's (Task 32). A key's hash and a user's sign-in subject are never
// read into an answer.

const (
	listDefaultLimit = 20
	listMaxLimit     = 100
)

const (
	keyActive   = "active"
	keyRotating = "rotating" // replaced; still accepted until revoked_at
	keyRevoked  = "revoked"
)

// ApiKey is the contract's ApiKey: never the key or its hash.
type ApiKey struct {
	ID        string     `json:"id"`
	Scopes    []string   `json:"scopes"`
	Status    string     `json:"status"`
	CreatedAt time.Time  `json:"created_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

type userList struct {
	Users      []User `json:"users"`
	NextCursor string `json:"next_cursor,omitempty"`
}

type apiKeyList struct {
	Keys       []ApiKey `json:"api_keys"`
	NextCursor string   `json:"next_cursor,omitempty"`
}

// listCursor is the position after the last row of a page: (created_at, id)
// in the newest-first order.
type listCursor struct {
	CreatedAt time.Time
	ID        string
}

func (c *listCursor) encode() string {
	if c == nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(c.CreatedAt.UnixNano(), 10) + "." + c.ID))
}

func decodeListCursor(s string) (listCursor, bool) {
	if s == "" {
		return listCursor{}, true
	}
	if len(s) > 128 {
		return listCursor{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return listCursor{}, false
	}
	ns, id, ok := strings.Cut(string(raw), ".")
	n, err := strconv.ParseInt(ns, 10, 64)
	if !ok || err != nil || n <= 0 || !isValidUUID(id) {
		return listCursor{}, false
	}
	return listCursor{CreatedAt: time.Unix(0, n).UTC(), ID: id}, true
}

// listPage reads limit and cursor, or writes the 400.
func listPage(w http.ResponseWriter, r *http.Request) (int, listCursor, bool) {
	q := r.URL.Query()
	limit := listDefaultLimit
	if len(q["limit"]) > 0 {
		n, err := strconv.Atoi(q.Get("limit"))
		if err != nil || n < 1 || n > listMaxLimit || len(q["limit"]) > 1 {
			writeValidationError(w, fieldError{Field: "limit", Message: "must be an integer 1-100, at most once"})
			return 0, listCursor{}, false
		}
		limit = n
	}
	after, ok := decodeListCursor(q.Get("cursor"))
	if !ok || len(q["cursor"]) > 1 {
		writeValidationError(w, fieldError{Field: "cursor", Message: "is not valid"})
		return 0, listCursor{}, false
	}
	return limit, after, true
}

// readPage runs a query of the tenant's rows after the cursor ($1 tenant,
// $2 and $3 the cursor, $4 the row limit) and returns at most limit rows.
func readPage[E any](ctx context.Context, r *pgxRepository, tenantID, query string, limit int, after listCursor, scan func(pgx.Rows) (E, listCursor, error)) ([]E, *listCursor, error) {
	items := make([]E, 0, limit)
	var next *listCursor
	err := r.withTenantTx(ctx, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, tenantID, after.ID, after.CreatedAt, limit+1)
		if err != nil {
			return fmt.Errorf("rbac-service: list: %w", err)
		}
		defer rows.Close()
		var last listCursor
		for rows.Next() {
			item, at, err := scan(rows)
			if err != nil {
				return fmt.Errorf("rbac-service: list: %w", err)
			}
			if len(items) == limit {
				next = &last
				continue // the one extra row: there is another page
			}
			items = append(items, item)
			last = at
		}
		return rows.Err()
	})
	return items, next, err
}

const afterCursor = ` WHERE tenant_id = $1::uuid AND ($2 = '' OR (created_at, id) < ($3::timestamptz, nullif($2, '')::uuid))
	ORDER BY created_at DESC, id DESC LIMIT $4`

func (r *pgxRepository) ListUsers(ctx context.Context, p *authmiddleware.Principal, limit int, after listCursor) ([]User, *listCursor, error) {
	return readPage(ctx, r, p.TenantID, `SELECT id::text, email, role, sso_subject, created_at FROM users`+afterCursor, limit, after,
		func(rows pgx.Rows) (User, listCursor, error) {
			u := User{TenantID: p.TenantID}
			var subject *string
			var at time.Time
			err := rows.Scan(&u.ID, &u.Email, &u.Role, &subject, &at)
			u.Status = status(subject)
			return u, listCursor{CreatedAt: at, ID: u.ID}, err
		})
}

func (r *pgxRepository) ListApiKeys(ctx context.Context, p *authmiddleware.Principal, limit int, after listCursor) ([]ApiKey, *listCursor, error) {
	return readPage(ctx, r, p.TenantID, `SELECT id::text, scopes, created_at, revoked_at,
		CASE WHEN revoked_at IS NULL THEN '`+keyActive+`' WHEN revoked_at > now() THEN '`+keyRotating+`' ELSE '`+keyRevoked+`' END
		FROM api_keys`+afterCursor, limit, after,
		func(rows pgx.Rows) (ApiKey, listCursor, error) {
			var k ApiKey
			err := rows.Scan(&k.ID, &k.Scopes, &k.CreatedAt, &k.RevokedAt, &k.Status)
			at := listCursor{CreatedAt: k.CreatedAt, ID: k.ID}
			k.CreatedAt = k.CreatedAt.UTC()
			if k.RevokedAt != nil {
				utc := k.RevokedAt.UTC()
				k.RevokedAt = &utc
			}
			return k, at, err
		})
}

// ListUsers: GET /v1/users → 200 UserList (owner only).
func (h *handlers) ListUsers(w http.ResponseWriter, r *http.Request) {
	p, ok := h.begin(w, r, actionRead)
	if !ok {
		return
	}
	limit, after, ok := listPage(w, r)
	if !ok {
		return
	}
	users, next, err := h.repo.ListUsers(r.Context(), p, limit, after)
	if err != nil {
		h.fail(w, "list users", err)
		return
	}
	writeJSON(w, http.StatusOK, userList{Users: users, NextCursor: next.encode()})
}

// ListApiKeys: GET /v1/api-keys → 200 ApiKeyList (owner, admin, ML engineer).
func (h *handlers) ListApiKeys(w http.ResponseWriter, r *http.Request) {
	p, ok := h.beginOn(w, r, apiKeyResource, actionRead)
	if !ok {
		return
	}
	limit, after, ok := listPage(w, r)
	if !ok {
		return
	}
	keys, next, err := h.repo.ListApiKeys(r.Context(), p, limit, after)
	if err != nil {
		h.fail(w, "list API keys", err)
		return
	}
	writeJSON(w, http.StatusOK, apiKeyList{Keys: keys, NextCursor: next.encode()})
}
