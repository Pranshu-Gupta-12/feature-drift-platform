package main

// Task 22 (database hardening H-1, ADR-0012; timeseries migration 0004):
// the writer login reaches drift_metrics only through the stream functions.
// TimescaleDB chunks copy the hypertable's grants but not its RLS, so the
// checks cover every chunk, including one created after the migration.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func denied(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42501"
}

// T22: no chunk (old or new) gives the writer any privilege.
func TestTask22_WriterHasNoChunkPrivilege(t *testing.T) {
	pool, owner := metricsPool(t), metricsOwnerPool(t)
	ctx := context.Background()
	var writer string
	if err := pool.QueryRow(ctx, `SELECT current_user`).Scan(&writer); err != nil {
		t.Fatal(err)
	}
	// A window far in the future forces a chunk created after migration 0004.
	m := &metricsWriter{pool: pool, timeout: 10 * time.Second}
	tenant, version := newUUID(t), newUUID(t)
	future := time.Date(2031, 3, 1, 10, 0, 0, 0, time.UTC)
	if out, err := m.WriteWindow(ctx, tenant, version, future, []metricRow{{"age", "psi", 0.2, 3}}); err != nil || out != writePersisted {
		t.Fatalf("write through the function: %v %v", out, err)
	}
	var chunks, withPriv int
	err := owner.QueryRow(ctx, `
		SELECT count(*), count(*) FILTER (WHERE has_table_privilege($1, c, 'SELECT')
		                                     OR has_table_privilege($1, c, 'INSERT')
		                                     OR has_table_privilege($1, c, 'UPDATE')
		                                     OR has_table_privilege($1, c, 'DELETE'))
		  FROM show_chunks('drift_metrics') AS c`, writer).Scan(&chunks, &withPriv)
	if err != nil || chunks == 0 || withPriv != 0 {
		t.Fatalf("chunks=%d with a writer privilege=%d (%v); want >0 and 0", chunks, withPriv, err)
	}
}

// T22: a direct read or write of a chunk by the writer is refused.
func TestTask22_DirectChunkAccessRefused(t *testing.T) {
	pool, owner := metricsPool(t), metricsOwnerPool(t)
	ctx := context.Background()
	m := &metricsWriter{pool: pool, timeout: 10 * time.Second}
	tenant, version := newUUID(t), newUUID(t)
	if _, err := m.WriteWindow(ctx, tenant, version, t0, []metricRow{{"age", "psi", 0.4, 2}}); err != nil {
		t.Fatal(err)
	}
	var chunk string
	if err := owner.QueryRow(ctx, `SELECT c::text FROM show_chunks('drift_metrics') AS c LIMIT 1`).Scan(&chunk); err != nil {
		t.Fatal(err)
	}
	err := tenantTx(t, pool, tenant, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO `+chunk+` VALUES ($1::uuid,$2::uuid,'x','psi',$3,$4,0.1,1,'stream')`,
			newUUID(t), version, t0, t0.Add(WindowLength))
		return err
	})
	if !denied(err) {
		t.Fatalf("direct chunk insert: err = %v, want 42501", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+chunk).Scan(&n); !denied(err) {
		t.Fatalf("direct chunk read: %d rows, err = %v, want 42501", n, err)
	}
}

// T22: the functions refuse a missing tenant and a tenant other than the
// transaction's.
func TestTask22_FunctionsRequireTheTransactionTenant(t *testing.T) {
	pool := metricsPool(t)
	ctx := context.Background()
	tenant, other, version := newUUID(t), newUUID(t), newUUID(t)
	if _, err := pool.Exec(ctx, existsQuery, tenant, version, t0); !denied(err) {
		t.Fatalf("exists without a tenant: err = %v, want 42501", err)
	}
	if _, err := pool.Exec(ctx, readWindowQuery, tenant, version, t0); !denied(err) {
		t.Fatalf("read without a tenant: err = %v, want 42501", err)
	}
	for name, q := range map[string]string{"exists": existsQuery, "rows": readWindowQuery} {
		err := tenantTx(t, pool, tenant, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, q, other, version, t0)
			return err
		})
		if !denied(err) {
			t.Fatalf("%s for another tenant: err = %v, want 42501", name, err)
		}
	}
}

// T22: the cost of a batched window write through the upsert function.
// Records the time for one 200-row window (logged for the review) and fails
// only on an extreme value.
func TestTask22_BatchedWriteTiming(t *testing.T) {
	pool := metricsPool(t)
	m := &metricsWriter{pool: pool, timeout: 30 * time.Second}
	tenant, version := newUUID(t), newUUID(t)
	rows := make([]metricRow, 0, 200)
	for i := 0; i < 50; i++ {
		for _, mt := range []string{"psi", "ks", "chi_squared", "js_divergence"} {
			rows = append(rows, metricRow{FeatureName: "f" + itoa(i), MetricType: mt, Value: 0.01 * float64(i), SampleCount: 100})
		}
	}
	start := time.Now()
	if out, err := m.WriteWindow(context.Background(), tenant, version, t0.Add(-24*time.Hour), rows); err != nil || out != writePersisted {
		t.Fatalf("write: %v %v", out, err)
	}
	d := time.Since(start)
	t.Logf("T22 timing: one window of %d rows through metrics_stream_upsert in %v", len(rows), d)
	if d > 10*time.Second {
		t.Fatalf("window write took %v", d)
	}
}
