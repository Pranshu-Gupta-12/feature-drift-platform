package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Database tests use REAL PostgreSQL. They SKIP when no database is
// reachable, so `go test ./...` passes without the local dev stack.
//
//   - Baseline store: the OLTP database (migrations 0001–0015) as fddp_app
//     via POSTGRES_* (defaults localhost:5432 fddp_app/fddp).
//   - Metrics writer: the metrics database with
//     packages/db-schema/timeseries/0001 applied, as fddp_metrics_app via
//     TIMESCALE_* (defaults localhost:5433 fddp_metrics_app/fddp_metrics).
//     Migration 0002 (the hypertable) needs the TimescaleDB extension; the
//     writer's SQL is identical on a plain table and a hypertable.

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func testDBConfig(prefix, port, user, db string) dbConfig {
	p, _ := strconv.Atoi(envOr(prefix+"_PORT", port))
	return dbConfig{
		Host:     envOr(prefix+"_HOST", "localhost"),
		Port:     p,
		User:     envOr(prefix+"_USER", user),
		Password: os.Getenv(prefix + "_PASSWORD"),
		DB:       envOr(prefix+"_DB", db),
	}
}

func testPool(t *testing.T, d dbConfig, probe string) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, d.connString())
	if err == nil {
		err = pool.Ping(ctx)
	}
	if err != nil {
		t.Skipf("skipping: no database reachable (%s): %v", d.describe(), err)
	}
	if probe != "" {
		if _, err := pool.Exec(ctx, probe); err != nil {
			pool.Close()
			t.Skipf("skipping: database %s not migrated: %v", d.describe(), err)
		}
	}
	t.Cleanup(pool.Close)
	return pool
}

func oltpPool(t *testing.T) *pgxpool.Pool {
	return testPool(t, testDBConfig("POSTGRES", "5432", "fddp_app", "fddp"), "SELECT 1 FROM baselines LIMIT 0")
}

// metricsPool connects as the writer login (fddp_metrics_app). Since Task 22
// (timeseries 0004) it has no privilege on drift_metrics, only EXECUTE on
// the stream functions, so the probe checks that the upsert function exists
// (calling one without a tenant is correctly refused).
func metricsPool(t *testing.T) *pgxpool.Pool {
	return testPool(t, testDBConfig("TIMESCALE", "5433", "fddp_metrics_app", "fddp_metrics"),
		"SELECT has_function_privilege('public.metrics_stream_upsert(uuid,uuid,text,text,timestamptz,timestamptz,double precision,bigint)', 'EXECUTE')")
}

// metricsOwnerPool connects as the TSDB owner (TIMESCALE_OWNER_*), for
// reading stored rows and for table-level fixtures and constraint tests.
func metricsOwnerPool(t *testing.T) *pgxpool.Pool {
	return testPool(t, testDBConfig("TIMESCALE_OWNER", "5433", "fddp_dev", "fddp_metrics"), "SELECT 1 FROM drift_metrics LIMIT 0")
}

func newUUID(t testing.TB) string {
	t.Helper()
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// tenantTx runs fn under SET LOCAL app.tenant_id (the RLS path).
func tenantTx(t testing.TB, pool *pgxpool.Pool, tenant string, fn func(context.Context, pgx.Tx) error) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL app.tenant_id = '"+tenant+"'"); err != nil {
		return err
	}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

type seededVersion struct{ tenant, model, version string }

// seedVersion creates a tenant, model and model version as fddp_app.
func seedVersion(t testing.TB, pool *pgxpool.Pool) seededVersion {
	t.Helper()
	s := seededVersion{tenant: newUUID(t)}
	err := tenantTx(t, pool, s.tenant, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO tenants (id, name, tier, region) VALUES ($1::uuid, $2, 'standard', 'us-east-1')`, s.tenant, "sw-it-"+s.tenant); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO models (tenant_id, name) VALUES ($1::uuid, 'churn') RETURNING id::text`, s.tenant).Scan(&s.model); err != nil {
			return err
		}
		return tx.QueryRow(ctx,
			`INSERT INTO model_versions (model_id, tenant_id, version_label, feature_schema, status)
			 VALUES ($1::uuid, $2::uuid, 'v1', '{"age":"number"}'::jsonb, 'active') RETURNING id::text`,
			s.model, s.tenant).Scan(&s.version)
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	return s
}

// insertBaseline inserts a baseline row; stats nil stores NULL.
func insertBaseline(t testing.TB, pool *pgxpool.Pool, s seededVersion, id string, stats *string, createdAt time.Time) {
	t.Helper()
	err := tenantTx(t, pool, s.tenant, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`INSERT INTO baselines (id, model_version_id, tenant_id, type, reference_pointer, computed_stats, created_at)
			 VALUES ($1::uuid, $2::uuid, $3::uuid, 'static', 's3://ref', $4::jsonb, $5)`,
			id, s.version, s.tenant, stats, createdAt)
		return err
	})
	if err != nil {
		t.Fatalf("insert baseline: %v", err)
	}
}
