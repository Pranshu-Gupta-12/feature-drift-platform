package main

import (
	"context"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

// Task 44 (ADR-0036): GET /v1/notification-channels, the tenant's channels
// in use (not disabled), newest first, for the dashboard's Alerts page.
// Read-only and redacted like every other answer of this API; the paging is
// the baseline service's (Task 32).

const (
	actionRead = "read"

	listDefaultLimit = 20
	listMaxLimit     = 100
)

// channelCursor is the position after the last channel of a page:
// (created_at, id) in the newest-first order.
type channelCursor struct {
	CreatedAt time.Time
	ID        string
}

func (c channelCursor) encode() string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(c.CreatedAt.UnixNano(), 10) + "." + c.ID))
}

func decodeChannelCursor(s string) (*channelCursor, bool) {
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
	if !ok || !delivery.IsUUID(id) {
		return nil, false
	}
	n, err := strconv.ParseInt(ns, 10, 64)
	if err != nil || n <= 0 {
		return nil, false
	}
	return &channelCursor{CreatedAt: time.Unix(0, n).UTC(), ID: id}, true
}

type channelList struct {
	Channels   []channelView `json:"channels"`
	NextCursor string        `json:"next_cursor,omitempty"`
}

// List reads up to limit enabled channels after the cursor. The rows are
// the tenant's own: RLS under the principal's assertion, as in Load.
func (r *repository) List(ctx context.Context, p *authmiddleware.Principal, limit int, after *channelCursor) ([]*channel, *channelCursor, error) {
	if after == nil {
		after = &channelCursor{}
	}
	var items []*channel
	err := withTenantTx(ctx, r.pool, r.timeout, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+channelColumns+` FROM notification_channels
			WHERE disabled_at IS NULL AND ($1 = '' OR (created_at, id) < ($2::timestamptz, nullif($1, '')::uuid))
			ORDER BY created_at DESC, id DESC LIMIT $3`, after.ID, after.CreatedAt, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			c, err := scanChannel(rows)
			if err != nil {
				return err
			}
			items = append(items, c)
		}
		return rows.Err()
	})
	if err != nil || len(items) <= limit {
		return items, nil, err
	}
	last := items[limit-1]
	return items[:limit], &channelCursor{CreatedAt: last.CreatedAt, ID: last.ID}, nil
}

// List handles GET /v1/notification-channels.
func (h *handlers) List(w http.ResponseWriter, r *http.Request) {
	p, _, ok := h.begin(w, r, actionRead, false)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit := listDefaultLimit
	if len(q["limit"]) > 0 {
		n, err := strconv.Atoi(q.Get("limit"))
		if err != nil || n < 1 || n > listMaxLimit || len(q["limit"]) > 1 {
			writeValidation(w, fieldError{Field: "limit", Message: "limit must be an integer 1-100, at most once"})
			return
		}
		limit = n
	}
	cursor, ok := decodeChannelCursor(q.Get("cursor"))
	if !ok || len(q["cursor"]) > 1 {
		writeValidation(w, fieldError{Field: "cursor", Message: "cursor is not valid"})
		return
	}
	items, next, err := h.repo.List(r.Context(), p, limit, cursor)
	if err != nil {
		h.fail(w, "list", err)
		return
	}
	out := channelList{Channels: make([]channelView, 0, len(items))}
	for _, c := range items {
		out.Channels = append(out.Channels, c.view())
	}
	if next != nil {
		out.NextCursor = next.encode()
	}
	writeJSON(w, http.StatusOK, out)
}
