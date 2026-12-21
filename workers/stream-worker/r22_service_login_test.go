package main

// Task 22 (database hardening H-1, migration 0024, ADR-0012): the baseline
// store under test logs in as the worker's own OLTP login,
// POSTGRES_SERVICE_USER (default fddp_stream) / POSTGRES_SERVICE_PASSWORD.
// The tests' own fixtures keep the POSTGRES_USER pool (the legacy fddp_app
// login in the acceptance harness). A login failure fails the test.

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func serviceOLTPPool(t testing.TB) *pgxpool.Pool {
	t.Helper()
	d := testDBConfig("POSTGRES", "5432", "fddp_app", "fddp")
	d.User, d.Password = envOr("POSTGRES_SERVICE_USER", "fddp_stream"), os.Getenv("POSTGRES_SERVICE_PASSWORD")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p, err := pgxpool.New(ctx, d.connString())
	if err == nil {
		err = p.Ping(ctx)
	}
	if err != nil {
		t.Fatalf("service login %s: %v", d.User, err)
	}
	t.Cleanup(p.Close)
	return p
}

// T22, Task 30 (0031): the OLTP login is the narrow one: no table privilege,
// only stream_latest_baseline.
func TestTask22_ServiceLoginIsNarrow(t *testing.T) {
	if os.Getenv("POSTGRES_SERVICE_USER") == "" {
		t.Skip("skipping: POSTGRES_SERVICE_USER not set")
	}
	var user string
	var baselines, baselinesWrite, models, latest bool
	err := serviceOLTPPool(t).QueryRow(context.Background(), `SELECT current_user, has_table_privilege('baselines', 'SELECT'),
		has_table_privilege('baselines', 'INSERT'), has_table_privilege('models', 'SELECT'),
		has_function_privilege('stream_latest_baseline(uuid, uuid)', 'EXECUTE')`).Scan(&user, &baselines, &baselinesWrite, &models, &latest)
	if err != nil || user != "fddp_stream" || baselines || baselinesWrite || models || !latest {
		t.Fatalf("login %q baselines SELECT %v INSERT %v, models SELECT %v, stream_latest_baseline %v (%v); want fddp_stream with only stream_latest_baseline",
			user, baselines, baselinesWrite, models, latest, err)
	}
}
