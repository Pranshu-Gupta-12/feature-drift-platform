package audittest

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// Querier is satisfied by *pgx.Conn, *pgxpool.Pool and pgx.Tx.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// OutboxRow is one audit_outbox row as stored.
type OutboxRow struct {
	Seq           int64
	EventID       string
	TenantID      string
	Action        string
	ResourceType  string
	ResourceID    string
	ActorSubject  string
	ActorType     string
	Summary       string
	Payload       []byte
	PayloadSHA256 string
	TraceID       string
	OccurredAt    time.Time
	PublishedAt   *time.Time
}

const outboxColumns = `seq, event_id::text, tenant_id::text, action, resource_type, resource_id,
	actor_subject, actor_type, summary, payload, payload_sha256, trace_id, occurred_at, published_at`

func scan(r pgx.Row) (OutboxRow, error) {
	var o OutboxRow
	err := r.Scan(&o.Seq, &o.EventID, &o.TenantID, &o.Action, &o.ResourceType, &o.ResourceID,
		&o.ActorSubject, &o.ActorType, &o.Summary, &o.Payload, &o.PayloadSHA256, &o.TraceID,
		&o.OccurredAt, &o.PublishedAt)
	return o, err
}

// ReadOutbox reads one outbox row by event id. q must be a connection that
// can read audit_outbox: the table owner or fddp_audit_relay — never
// fddp_app, which has INSERT only.
func ReadOutbox(ctx context.Context, q Querier, eventID string) (OutboxRow, error) {
	return scan(q.QueryRow(ctx, `SELECT `+outboxColumns+` FROM audit_outbox WHERE event_id = $1::uuid`, eventID))
}

// OutboxForResource returns every outbox row for (tenant, resource type,
// resource id), oldest first. Same connection requirement as ReadOutbox.
func OutboxForResource(ctx context.Context, q Querier, tenantID, resourceType, resourceID string) ([]OutboxRow, error) {
	rows, err := q.Query(ctx, `SELECT `+outboxColumns+` FROM audit_outbox
		WHERE tenant_id = $1::uuid AND resource_type = $2 AND resource_id = $3 ORDER BY seq`,
		tenantID, resourceType, resourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxRow
	for rows.Next() {
		o, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// CountOutboxForTenant counts a tenant's outbox rows.
func CountOutboxForTenant(ctx context.Context, q Querier, tenantID string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT count(*) FROM audit_outbox WHERE tenant_id = $1::uuid`, tenantID).Scan(&n)
	return n, err
}
