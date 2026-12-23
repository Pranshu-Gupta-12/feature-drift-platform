package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// dbOperationTimeout bounds every repository call (one transaction),
// the same convention as the other services.
var dbOperationTimeout = 10 * time.Second

// withReadOnlyTenantTx is the repository's RLS pattern (Tasks 11/14):
// BEGIN READ ONLY, SET LOCAL app.tenant_id (bound to this transaction on
// this pooled connection and discarded at COMMIT/ROLLBACK), run fn,
// COMMIT. SET does not accept bind parameters, so the tenant id is
// interpolated — only after isValidUUID has proven it is hex and hyphens.
func withReadOnlyTenantTx(ctx context.Context, pool *pgxpool.Pool, tenantID string, fn func(context.Context, pgx.Tx) error) error {
	return withTenantTx(ctx, pool, tenantID, pgx.ReadOnly, fn)
}

// withTenantTx is the same transaction with the given access mode; only an
// export request (Task 39C) writes.
func withTenantTx(ctx context.Context, pool *pgxpool.Pool, tenantID string, mode pgx.TxAccessMode, fn func(context.Context, pgx.Tx) error) error {
	if !isValidUUID(tenantID) {
		return fmt.Errorf("query-service: invalid tenant id")
	}
	ctx, cancel := context.WithTimeout(ctx, dbOperationTimeout)
	defer cancel()
	// Task 25 (ADR-0015): with the gateway's assertion for this login, the
	// database verifies it and binds the tenant first (authmiddleware.BeginTx).
	tx, err := authmiddleware.BeginTx(ctx, pool, tenantID, pgx.TxOptions{AccessMode: mode})
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL app.tenant_id = '%s'", tenantID)); err != nil {
		return fmt.Errorf("set app.tenant_id: %w", err)
	}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

type pgxVersionRepository struct{ pool *pgxpool.Pool }

func (r *pgxVersionRepository) VersionExists(ctx context.Context, tenantID, modelID, versionID string) (bool, error) {
	var exists bool
	err := withReadOnlyTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM model_versions WHERE id = $1::uuid AND model_id = $2::uuid)`,
			versionID, modelID).Scan(&exists)
	})
	return exists, err
}

// JobExists (Task 28): fddp_query reads only id, tenant_id and
// model_version_id of reprocess_jobs (migration 0029).
func (r *pgxVersionRepository) JobExists(ctx context.Context, tenantID, versionID, jobID string) (bool, error) {
	var exists bool
	err := withReadOnlyTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM reprocess_jobs WHERE id = $1::uuid AND model_version_id = $2::uuid)`,
			jobID, versionID).Scan(&exists)
	})
	return exists, err
}

type pgxMetricsRepository struct {
	pool *pgxpool.Pool
	// viewReady is set once drift_metrics_reader_v exists (timeseries/0005,
	// Task 25): from then on the reader has no grant on drift_metrics and
	// reads only through that view, which admits the transaction's verified
	// tenant (ADR-0015). Before that migration the table is read as before.
	viewReady atomic.Bool
}

// metricsRelation returns the relation the reader may read.
func (r *pgxMetricsRepository) metricsRelation(ctx context.Context, tx pgx.Tx) (string, error) {
	if !r.viewReady.Load() {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT to_regclass('public.drift_metrics_reader_v') IS NOT NULL`).Scan(&ok); err != nil {
			return "", err
		}
		if !ok {
			return "drift_metrics", nil
		}
		r.viewReady.Store(true)
	}
	return "drift_metrics_reader_v", nil
}

// QueryMetrics builds the query from fixed SQL fragments only; every
// request value is a bind parameter. ORDER BY uses COLLATE "C"
// (deterministic bytewise comparison, independent of the database's
// default collation).
func (r *pgxMetricsRepository) QueryMetrics(ctx context.Context, tenantID, versionID string, from, to time.Time, features, metrics []string, limit int) ([]metricRow, error) {
	var sb strings.Builder
	sb.WriteString(`SELECT model_version_id::text, feature_name, metric_type, computed_by,
       window_start, window_end, value, sample_count
  FROM {metrics}
 WHERE tenant_id = $1::uuid AND model_version_id = $2::uuid
   AND window_start >= $3 AND window_start < $4`)
	args := []any{tenantID, versionID, from, to}
	if len(features) > 0 {
		args = append(args, features)
		sb.WriteString(` AND feature_name = ANY($` + strconv.Itoa(len(args)) + `::text[])`)
	}
	if len(metrics) > 0 {
		args = append(args, metrics)
		sb.WriteString(` AND metric_type = ANY($` + strconv.Itoa(len(args)) + `::text[])`)
	}
	args = append(args, limit)
	sb.WriteString(`
 ORDER BY feature_name COLLATE "C", metric_type COLLATE "C", computed_by COLLATE "C", window_start
 LIMIT $` + strconv.Itoa(len(args)))

	var out []metricRow
	err := withReadOnlyTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		rel, err := r.metricsRelation(ctx, tx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, strings.Replace(sb.String(), "{metrics}", rel, 1), args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m metricRow
			if err := rows.Scan(&m.ModelVersionID, &m.FeatureName, &m.MetricType, &m.ComputedBy,
				&m.WindowStart, &m.WindowEnd, &m.Value, &m.SampleCount); err != nil {
				return err
			}
			out = append(out, m)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// QueryRollups reads the batch rollups of one resolution (1h or 1d; Task 26,
// ADR-0016) through drift_metrics_rollups_reader_v (timeseries/0006), which
// admits only the transaction's verified tenant (Task 25). Same filters,
// order and limit as QueryMetrics; every row is computed_by "batch".
func (r *pgxMetricsRepository) QueryRollups(ctx context.Context, tenantID, versionID, resolution string, from, to time.Time, features, metrics []string, limit int) ([]metricRow, error) {
	var sb strings.Builder
	sb.WriteString(`SELECT model_version_id::text, feature_name, metric_type, 'batch'::text,
       window_start, window_end, value, sample_count
  FROM drift_metrics_rollups_reader_v
 WHERE tenant_id = $1::uuid AND model_version_id = $2::uuid AND resolution = $3
   AND window_start >= $4 AND window_start < $5`)
	args := []any{tenantID, versionID, resolution, from, to}
	if len(features) > 0 {
		args = append(args, features)
		sb.WriteString(` AND feature_name = ANY($` + strconv.Itoa(len(args)) + `::text[])`)
	}
	if len(metrics) > 0 {
		args = append(args, metrics)
		sb.WriteString(` AND metric_type = ANY($` + strconv.Itoa(len(args)) + `::text[])`)
	}
	args = append(args, limit)
	sb.WriteString(`
 ORDER BY feature_name COLLATE "C", metric_type COLLATE "C", window_start
 LIMIT $` + strconv.Itoa(len(args)))

	var out []metricRow
	err := withReadOnlyTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sb.String(), args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m metricRow
			if err := rows.Scan(&m.ModelVersionID, &m.FeatureName, &m.MetricType, &m.ComputedBy,
				&m.WindowStart, &m.WindowEnd, &m.Value, &m.SampleCount); err != nil {
				return err
			}
			out = append(out, m)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// QueryReprocess reads one reprocess job's results (Task 28, ADR-0018)
// through drift_metrics_reprocess_reader_v (timeseries/0008), which admits
// only the transaction's verified tenant (Task 25).
func (r *pgxMetricsRepository) QueryReprocess(ctx context.Context, tenantID, versionID, jobID, resolution string, features, metrics []string, limit int) ([]metricRow, error) {
	var sb strings.Builder
	sb.WriteString(`SELECT model_version_id::text, feature_name, metric_type, 'batch'::text,
       window_start, window_end, value, sample_count
  FROM drift_metrics_reprocess_reader_v
 WHERE tenant_id = $1::uuid AND model_version_id = $2::uuid AND job_id = $3::uuid AND resolution = $4`)
	args := []any{tenantID, versionID, jobID, resolution}
	if len(features) > 0 {
		args = append(args, features)
		sb.WriteString(` AND feature_name = ANY($` + strconv.Itoa(len(args)) + `::text[])`)
	}
	if len(metrics) > 0 {
		args = append(args, metrics)
		sb.WriteString(` AND metric_type = ANY($` + strconv.Itoa(len(args)) + `::text[])`)
	}
	args = append(args, limit)
	sb.WriteString(`
 ORDER BY feature_name COLLATE "C", metric_type COLLATE "C", window_start
 LIMIT $` + strconv.Itoa(len(args)))

	var out []metricRow
	err := withReadOnlyTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sb.String(), args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m metricRow
			if err := rows.Scan(&m.ModelVersionID, &m.FeatureName, &m.MetricType, &m.ComputedBy,
				&m.WindowStart, &m.WindowEnd, &m.Value, &m.SampleCount); err != nil {
				return err
			}
			out = append(out, m)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
