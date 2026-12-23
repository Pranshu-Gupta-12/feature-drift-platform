package main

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

// pgxExportRepository stores the jobs as fddp_query (migration 0041), in the
// tenant transaction of ADR-0015.
type pgxExportRepository struct {
	pool  *pgxpool.Pool
	audit audit.Writer
}

func newPgxExportRepository(pool *pgxpool.Pool) *pgxExportRepository {
	return &pgxExportRepository{pool: pool, audit: audit.NewRecorder()}
}

const exportColumns = `id::text, status, row_count, created_at, finished_at, expires_at, error_code, coalesce(object_key, '')`

func scanExport(row pgx.Row) (*exportJob, error) {
	var j exportJob
	if err := row.Scan(&j.JobID, &j.Status, &j.RowCount, &j.CreatedAt, &j.FinishedAt, &j.ExpiresAt, &j.Error, &j.objectKey); err != nil {
		return nil, err
	}
	j.CreatedAt = j.CreatedAt.UTC()
	for _, t := range []*time.Time{j.FinishedAt, j.ExpiresAt} {
		if t != nil {
			*t = t.UTC()
		}
	}
	return &j, nil
}

// exportAudit is the payload of drift_export.created (packages/audit
// allowlist): identifiers and the range, no feature name.
type exportAudit struct {
	ID             string `json:"id"`
	ModelVersionID string `json:"model_version_id"`
	Resolution     string `json:"resolution"`
	From           string `json:"from"`
	To             string `json:"to"`
}

func (r *pgxExportRepository) Create(ctx context.Context, p *authmiddleware.Principal, q exportRequest) (*exportJob, error) {
	var out *exportJob
	err := withTenantTx(ctx, r.pool, p.TenantID, pgx.ReadWrite, func(ctx context.Context, tx pgx.Tx) error {
		// One request of a tenant at a time, so the limit cannot be passed.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('drift_exports:' || $1::text, 0))`, p.TenantID); err != nil {
			return fmt.Errorf("lock: %w", err)
		}
		var exists bool
		var open int
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM model_versions WHERE id = $1::uuid),
			(SELECT count(*) FROM drift_exports WHERE status IN ('pending', 'running'))`, q.VersionID).Scan(&exists, &open); err != nil {
			return fmt.Errorf("check version: %w", err)
		}
		if !exists {
			return errVersionNotFound
		}
		if open >= maxOpenExports {
			return errTooManyExports
		}
		j, err := scanExport(tx.QueryRow(ctx, `INSERT INTO drift_exports
			(tenant_id, model_version_id, requested_by, resolution, from_day, to_day, feature_names, metric_types)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5::date, $6::date, $7::text[], $8::text[]) RETURNING `+exportColumns,
			p.TenantID, q.VersionID, p.Subject, q.Resolution, q.From, q.To, q.Features, q.Metrics))
		if err != nil {
			return fmt.Errorf("insert export: %w", err)
		}
		after, err := json.Marshal(exportAudit{ID: j.JobID, ModelVersionID: q.VersionID, Resolution: q.Resolution,
			From: q.From.Format(dayFormat), To: q.To.Format(dayFormat)})
		if err != nil {
			return err
		}
		if _, err := r.audit.Record(ctx, tx, audit.Principal{TenantID: p.TenantID, Subject: p.Subject, AuthMethod: p.AuthMethod},
			audit.Event{Action: "drift_export.created", ResourceType: "drift_export", ResourceID: j.JobID,
				Summary: "Drift results export requested", After: after}); err != nil {
			return fmt.Errorf("audit: %w", err)
		}
		out = j
		return nil
	})
	return out, err
}

func (r *pgxExportRepository) Get(ctx context.Context, tenantID, jobID string) (*exportJob, error) {
	var out *exportJob
	err := withTenantTx(ctx, r.pool, tenantID, pgx.ReadOnly, func(ctx context.Context, tx pgx.Tx) error {
		j, err := scanExport(tx.QueryRow(ctx, `SELECT `+exportColumns+` FROM drift_exports WHERE id = $1::uuid AND tenant_id = $2::uuid`, jobID, tenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			return errExportNotFound
		}
		out = j
		return err
	})
	return out, err
}

// exportTask is a claimed job.
type exportTask struct {
	ID, TenantID, VersionID, Resolution string
	From, To                            time.Time // UTC days, both included
	Features, Metrics                   []string
	Attempt                             int
}

// exportQueue is the worker's view of the jobs (0041's definer functions).
type exportQueue interface {
	Claim(ctx context.Context, lease time.Duration) (*exportTask, error) // nil: nothing to do
	Finish(ctx context.Context, t *exportTask, rows int, key string) (bool, error)
	Fail(ctx context.Context, t *exportTask, code string) error
	Expired(ctx context.Context, limit int) ([][2]string, error) // job id, object key
	MarkExpired(ctx context.Context, jobID string) error
}

// resultReader reads a task's rows in file order (timeseries/0010).
type resultReader interface {
	Read(ctx context.Context, t *exportTask, fn func(metricRow) error) error
}

type pgxExportQueue struct{ pool *pgxpool.Pool }

func (q *pgxExportQueue) Claim(ctx context.Context, lease time.Duration) (*exportTask, error) {
	var t exportTask
	err := q.pool.QueryRow(ctx, `SELECT id::text, tenant_id::text, model_version_id::text, resolution, from_day, to_day,
		feature_names, metric_types, attempt FROM drift_export_claim($1)`, int(lease/time.Second)).
		Scan(&t.ID, &t.TenantID, &t.VersionID, &t.Resolution, &t.From, &t.To, &t.Features, &t.Metrics, &t.Attempt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("claim export: %w", err)
	}
	return &t, nil
}

func (q *pgxExportQueue) Finish(ctx context.Context, t *exportTask, rows int, key string) (bool, error) {
	var ok bool
	err := q.pool.QueryRow(ctx, `SELECT drift_export_finish($1::uuid, $2, $3, $4)`, t.ID, t.Attempt, rows, key).Scan(&ok)
	return ok, err
}

func (q *pgxExportQueue) Fail(ctx context.Context, t *exportTask, code string) error {
	_, err := q.pool.Exec(ctx, `SELECT drift_export_fail($1::uuid, $2, $3)`, t.ID, t.Attempt, code)
	return err
}

func (q *pgxExportQueue) Expired(ctx context.Context, limit int) ([][2]string, error) {
	rows, err := q.pool.Query(ctx, `SELECT id::text, object_key FROM drift_export_expired($1)`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) ([2]string, error) {
		var j [2]string
		return j, r.Scan(&j[0], &j[1])
	})
}

func (q *pgxExportQueue) MarkExpired(ctx context.Context, jobID string) error {
	_, err := q.pool.Exec(ctx, `SELECT drift_export_mark_expired($1::uuid)`, jobID)
	return err
}

// exportPage is how many rows one call returns; a variable for tests.
var exportPage = 5000

type pgxResultReader struct{ pool *pgxpool.Pool }

// Read pages through the results in one repeatable-read transaction, so the
// file is one consistent state however long it takes.
func (r *pgxResultReader) Read(ctx context.Context, t *exportTask, fn func(metricRow) error) error {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, t.TenantID); err != nil {
		return fmt.Errorf("set app.tenant_id: %w", err)
	}
	var afterStart *time.Time
	var afterFeature, afterMetric *string
	for {
		rows, err := tx.Query(ctx, `SELECT window_start, window_end, feature_name, metric_type, value, sample_count
			FROM metrics_export_rows($1::uuid, $2::uuid, $3, $4, $5, $6::text[], $7::text[], $8, $9, $10, $11)`,
			t.TenantID, t.VersionID, t.Resolution, t.From, t.To.AddDate(0, 0, 1), t.Features, t.Metrics,
			afterStart, afterFeature, afterMetric, exportPage)
		if err != nil {
			return fmt.Errorf("read results: %w", err)
		}
		n := 0
		var m metricRow
		for rows.Next() {
			if err := rows.Scan(&m.WindowStart, &m.WindowEnd, &m.FeatureName, &m.MetricType, &m.Value, &m.SampleCount); err != nil {
				rows.Close()
				return fmt.Errorf("scan results: %w", err)
			}
			m.ModelVersionID = t.VersionID
			if err := fn(m); err != nil {
				rows.Close()
				return err
			}
			n++
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("read results: %w", err)
		}
		if n < exportPage {
			return nil
		}
		s, f, k := m.WindowStart, m.FeatureName, m.MetricType
		afterStart, afterFeature, afterMetric = &s, &f, &k
	}
}
