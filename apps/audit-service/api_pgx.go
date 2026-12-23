package main

// Task 36 (ADR-0026): the API's reads and the export request as
// fddp_audit_reader (migration 0036), in the tenant transaction: with the
// gateway's assertion the database binds the verified tenant first
// (authmiddleware.BeginTx), then app.tenant_id is set for row-level security.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/feature-drift-platform/packages/audit"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

type pgxAuditRepo struct {
	pool  *pgxpool.Pool
	audit audit.Writer
}

func newPgxAuditRepo(pool *pgxpool.Pool) *pgxAuditRepo {
	return &pgxAuditRepo{pool: pool, audit: audit.NewRecorder()}
}

func (r *pgxAuditRepo) withTenantTx(ctx context.Context, tenantID string, fn func(context.Context, pgx.Tx) error) error {
	if !apiUUIDPattern.MatchString(tenantID) {
		return errors.New("audit-service: tenant id is not a well-formed UUID")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	tx, err := authmiddleware.BeginTx(ctx, r.pool, tenantID, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("audit-service: begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL app.tenant_id = '%s'", tenantID)); err != nil {
		return fmt.Errorf("audit-service: set app.tenant_id: %w", err)
	}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func timeText(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339Nano)
	return &s
}

func (r *pgxAuditRepo) List(ctx context.Context, p *authmiddleware.Principal, f Filter, page, size int) ([]AuditLogEntry, error) {
	out := make([]AuditLogEntry, 0, size)
	err := r.withTenantTx(ctx, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id::text, event_id::text, event_ref, summary, action, resource_type, resource_id,
		       actor_id::text, actor_subject, actor_type, payload_sha256, occurred_at, created_at
		  FROM audit_log_pointers
		 WHERE tenant_id = $1::uuid
		   AND ($2::text IS NULL OR action = $2)
		   AND ($3::text IS NULL OR resource_type = $3)
		   AND ($4::text IS NULL OR resource_id = $4)
		   AND ($5::timestamptz IS NULL OR created_at >= $5)
		   AND ($6::timestamptz IS NULL OR created_at < $6)
		 ORDER BY created_at DESC, id DESC
		 LIMIT $7 OFFSET $8`,
			p.TenantID, f.Action, f.ResourceType, f.ResourceID, f.From, f.To, size, (page-1)*size)
		if err != nil {
			return fmt.Errorf("audit-service: list: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var e AuditLogEntry
			var occurred *time.Time
			if err := rows.Scan(&e.ID, &e.EventID, &e.EventRef, &e.Summary, &e.Action, &e.ResourceType, &e.ResourceID,
				&e.ActorID, &e.ActorSubject, &e.ActorType, &e.PayloadSHA256, &occurred, &e.CreatedAt); err != nil {
				return fmt.Errorf("audit-service: scan: %w", err)
			}
			e.OccurredAt = timeText(occurred)
			e.CreatedAt = e.CreatedAt.UTC()
			out = append(out, e)
		}
		return rows.Err()
	})
	return out, err
}

const exportSelect = `SELECT id::text, status, row_count, created_at, finished_at, expires_at, error_code, coalesce(object_key, '') FROM audit_exports`

func scanExport(row pgx.Row) (*ExportJob, error) {
	var j ExportJob
	if err := row.Scan(&j.JobID, &j.Status, &j.RowCount, &j.CreatedAt, &j.FinishedAt, &j.ExpiresAt, &j.Error, &j.objectKey); err != nil {
		return nil, err
	}
	j.CreatedAt = j.CreatedAt.UTC()
	return &j, nil
}

// exportAudit is the payload of audit_export.created (packages/audit allowlist).
type exportAudit struct {
	ID           string  `json:"id"`
	From         string  `json:"from"`
	To           string  `json:"to"`
	Action       *string `json:"action"`
	ResourceType *string `json:"resource_type"`
	ResourceID   *string `json:"resource_id"`
}

func (r *pgxAuditRepo) CreateExport(ctx context.Context, p *authmiddleware.Principal, f Filter) (*ExportJob, error) {
	filters, err := json.Marshal(f)
	if err != nil {
		return nil, err
	}
	var out *ExportJob
	err = r.withTenantTx(ctx, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		j, err := scanExport(tx.QueryRow(ctx, `INSERT INTO audit_exports (tenant_id, requested_by, filters)
			VALUES ($1::uuid, $2, $3::jsonb)
			RETURNING id::text, status, row_count, created_at, finished_at, expires_at, error_code, coalesce(object_key, '')`,
			p.TenantID, p.Subject, string(filters)))
		if err != nil {
			return fmt.Errorf("audit-service: insert export: %w", err)
		}
		a, err := json.Marshal(exportAudit{ID: j.JobID, From: *timeText(f.From), To: *timeText(f.To),
			Action: f.Action, ResourceType: f.ResourceType, ResourceID: f.ResourceID})
		if err != nil {
			return err
		}
		e := audit.Event{Action: "audit_export.created", ResourceType: "audit_export", ResourceID: j.JobID,
			Summary: "Audit log export requested", After: a}
		if _, err := r.audit.Record(ctx, tx, audit.Principal{TenantID: p.TenantID, Subject: p.Subject, AuthMethod: p.AuthMethod}, e); err != nil {
			return fmt.Errorf("audit-service: audit: %w", err)
		}
		out = j
		return nil
	})
	return out, err
}

func (r *pgxAuditRepo) GetExport(ctx context.Context, p *authmiddleware.Principal, id string) (*ExportJob, error) {
	var out *ExportJob
	err := r.withTenantTx(ctx, p.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		j, err := scanExport(tx.QueryRow(ctx, exportSelect+` WHERE id = $1::uuid AND tenant_id = $2::uuid`, id, p.TenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			return errExportNotFound
		}
		if err != nil {
			return fmt.Errorf("audit-service: read export: %w", err)
		}
		out = j
		return nil
	})
	return out, err
}
