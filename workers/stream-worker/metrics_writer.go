package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// storedMetricTypes are the only metric types the stream worker writes
// (EDD §15.3). p-values are never stored.
var storedMetricTypes = map[string]bool{"psi": true, "ks": true, "chi_squared": true, "js_divergence": true}

// metricRow is one drift_metrics row of a window.
type metricRow struct {
	FeatureName string
	MetricType  string
	Value       float64
	SampleCount int64
}

// rowsFromReport maps a drift report to rows: one per (feature, detector)
// result with status "ok". insufficient_data results produce no row;
// sample_count is the feature's usable window count.
func rowsFromReport(r bridgeReport) []metricRow {
	var rows []metricRow
	for _, f := range r.Features {
		for _, d := range f.DetectorResults {
			if d.Status != "ok" || d.Value == nil || !storedMetricTypes[d.MetricType] {
				continue
			}
			rows = append(rows, metricRow{FeatureName: f.Name, MetricType: d.MetricType, Value: *d.Value, SampleCount: f.WindowCount})
		}
	}
	return rows
}

// errInvalidMetricRow is a row the worker refuses to write. It cannot
// happen with the frozen engine (results are finite, counts >= 0).
var errInvalidMetricRow = errors.New("invalid metric row")

func validateRows(rows []metricRow) error {
	for _, r := range rows {
		if r.FeatureName == "" || !storedMetricTypes[r.MetricType] || math.IsNaN(r.Value) || math.IsInf(r.Value, 0) || r.SampleCount < 0 {
			return errInvalidMetricRow
		}
	}
	return nil
}

// windowLockKey is the deterministic 64-bit advisory-lock key of one
// logical window (tenant, model version, window start).
func windowLockKey(tenantID, modelVersionID string, start time.Time) int64 {
	sum := sha256.Sum256([]byte("fddp:stream-window:v1|" + tenantID + "|" + modelVersionID + "|" + start.UTC().Format(time.RFC3339)))
	return int64(binary.BigEndian.Uint64(sum[:8]))
}

// writeOutcome is the result of a window write.
type writeOutcome uint8

const (
	writePersisted        writeOutcome = iota + 1
	writeAlreadyPersisted              // R2: an earlier flush of this window committed
)

// metricsWriter writes drift_metrics in the TSDB as fddp_metrics_app.
type metricsWriter struct {
	pool    *pgxpool.Pool
	timeout time.Duration

	// afterLock, when set (tests only), runs inside the transaction right
	// after the advisory lock is taken.
	afterLock func()
}

// Task 22 (ADR-0012, timeseries migration 0004): fddp_metrics_app has no
// privilege on drift_metrics or its chunks, only EXECUTE on these
// SECURITY DEFINER functions. Each refuses a tenant other than the
// transaction's app.tenant_id. Same parameters and results as the direct
// statements they replace.
const existsQuery = `SELECT public.metrics_stream_window_exists($1::uuid, $2::uuid, $3)`

const upsertQuery = `SELECT public.metrics_stream_upsert($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8)`

func (m *metricsWriter) tenantTx(ctx context.Context, tenantID string, opts pgx.TxOptions, fn func(pgx.Tx) error) error {
	if !isUUID(tenantID) {
		return errInvalidTenant
	}
	tx, err := m.pool.BeginTx(ctx, opts)
	if err != nil {
		return fmt.Errorf("metrics writer: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL app.tenant_id = '%s'", tenantID)); err != nil {
		return fmt.Errorf("metrics writer: set app.tenant_id: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("metrics writer: commit: %w", err)
	}
	return nil
}

// Exists is the R2 pre-check, run before the baseline lookup and bridge
// call so an already-persisted window is not recomputed. The check inside
// WriteWindow remains the authoritative one.
func (m *metricsWriter) Exists(ctx context.Context, tenantID, modelVersionID string, start time.Time) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, m.timeout)
	defer cancel()
	var exists bool
	err := m.tenantTx(ctx, tenantID, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, existsQuery, tenantID, modelVersionID, start.UTC()).Scan(&exists); err != nil {
			return fmt.Errorf("metrics writer: exists: %w", err)
		}
		return nil
	})
	return exists, err
}

// WriteWindow persists all rows of one window in ONE transaction:
//
//	BEGIN; SET LOCAL app.tenant_id; pg_advisory_xact_lock(window key);
//	R2 check (any stream row for the window → ALREADY_PERSISTED, write nothing);
//	upsert every row; COMMIT.
//
// Either every row commits or none does. The advisory lock serializes
// concurrent flushes of the same logical window (e.g. an old and a new
// partition owner during a rebalance).
func (m *metricsWriter) WriteWindow(ctx context.Context, tenantID, modelVersionID string, start time.Time, rows []metricRow) (writeOutcome, error) {
	if len(rows) == 0 {
		return 0, errors.New("metrics writer: no rows")
	}
	if err := validateRows(rows); err != nil {
		return 0, err
	}
	start = start.UTC()
	end := start.Add(WindowLength)
	ctx, cancel := context.WithTimeout(ctx, m.timeout)
	defer cancel()

	var outcome writeOutcome
	err := m.tenantTx(ctx, tenantID, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", windowLockKey(tenantID, modelVersionID, start)); err != nil {
			return fmt.Errorf("metrics writer: advisory lock: %w", err)
		}
		if m.afterLock != nil {
			m.afterLock()
		}
		var exists bool
		if err := tx.QueryRow(ctx, existsQuery, tenantID, modelVersionID, start).Scan(&exists); err != nil {
			return fmt.Errorf("metrics writer: exists: %w", err)
		}
		if exists {
			outcome = writeAlreadyPersisted
			return nil
		}
		batch := &pgx.Batch{}
		for _, r := range rows {
			batch.Queue(upsertQuery, tenantID, modelVersionID, r.FeatureName, r.MetricType, start, end, r.Value, r.SampleCount)
		}
		if err := tx.SendBatch(ctx, batch).Close(); err != nil {
			return fmt.Errorf("metrics writer: upsert: %w", err)
		}
		outcome = writePersisted
		return nil
	})
	if err != nil {
		return 0, err
	}
	return outcome, nil
}

const readWindowQuery = `
SELECT feature_name, metric_type, value, sample_count, window_end
  FROM public.metrics_stream_window_rows($1::uuid, $2::uuid, $3)`

// errInconsistentWindow: the stored rows of one window disagree on
// window_end. Cannot happen with WriteWindow (one transaction, one end).
var errInconsistentWindow = errors.New("metrics writer: stored rows of one window disagree on window_end")

// ReadWindow returns the stored stream rows of one window and its
// window_end, in a read-only tenant transaction (Task 19 read-back: an
// already-persisted window is published from what is stored, never
// recomputed).
func (m *metricsWriter) ReadWindow(ctx context.Context, tenantID, modelVersionID string, start time.Time) ([]metricRow, time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, m.timeout)
	defer cancel()
	var rows []metricRow
	var end time.Time
	err := m.tenantTx(ctx, tenantID, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		rs, err := tx.Query(ctx, readWindowQuery, tenantID, modelVersionID, start.UTC())
		if err != nil {
			return fmt.Errorf("metrics writer: read window: %w", err)
		}
		defer rs.Close()
		for rs.Next() {
			var r metricRow
			var e time.Time
			if err := rs.Scan(&r.FeatureName, &r.MetricType, &r.Value, &r.SampleCount, &e); err != nil {
				return fmt.Errorf("metrics writer: read window: %w", err)
			}
			if !end.IsZero() && !e.Equal(end) {
				return errInconsistentWindow
			}
			end = e
			rows = append(rows, r)
		}
		if err := rs.Err(); err != nil {
			return fmt.Errorf("metrics writer: read window: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, time.Time{}, err
	}
	return rows, end.UTC(), nil
}
