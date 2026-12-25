package main

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// These tests use a real PostgreSQL with the repository's migrations. Rows
// are made in a transaction that is rolled back.

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func connect(t *testing.T, user, password string) *pgx.Conn {
	t.Helper()
	u := url.URL{Scheme: "postgres", User: url.UserPassword(user, password), Host: env("POSTGRES_HOST", "localhost") + ":" + env("POSTGRES_PORT", "5432"),
		Path: "/" + env("POSTGRES_DB", "fddp"), RawQuery: "sslmode=disable"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := pgx.Connect(ctx, u.String())
	if err != nil {
		if os.Getenv("POSTGRES_HOST") == "" { // the acceptance run sets it, and there nothing may be skipped
			t.Skip("skipping: POSTGRES_HOST not set, and no database on this computer")
		}
		t.Fatalf("connect as %s: %v", user, err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func asOwner(t *testing.T) *pgx.Conn {
	return connect(t, env("POSTGRES_ADMIN_USER", "fddp_dev"), env("POSTGRES_ADMIN_PASSWORD", "fddp_dev_local_only"))
}

func asHealth(t *testing.T) *pgx.Conn {
	return connect(t, "fddp_health", env("POSTGRES_HEALTH_PASSWORD", "fddp_health_local_only"))
}

func one[T any](t *testing.T, tx pgx.Tx, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := tx.QueryRow(context.Background(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return v
}

func do(t *testing.T, tx pgx.Tx, sql string, args ...any) {
	t.Helper()
	if _, err := tx.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// begin gives a transaction of the owner that is rolled back, with one
// workspace that has one model version.
func begin(t *testing.T) (tx pgx.Tx, tenant, model, version string) {
	t.Helper()
	tx, err := asOwner(t).Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	tenant = one[string](t, tx, `INSERT INTO tenants (id, name, tier, region) VALUES (gen_random_uuid(), 'Task 42 "probe"', 'standard', 'us-east-1') RETURNING id::text`)
	model = one[string](t, tx, `INSERT INTO models (tenant_id, name) VALUES ($1, 't42') RETURNING id::text`, tenant)
	version = one[string](t, tx, `INSERT INTO model_versions (model_id, tenant_id, version_label, feature_schema, status) VALUES ($1, $2, 'v1', '{"x":"number"}', 'active') RETURNING id::text`, model, tenant)
	return tx, tenant, model, version
}

// Every kind of job counts while nobody has started it, and only then.
func TestTotals_WaitingJobs(t *testing.T) {
	tx, tenant, model, version := begin(t)
	// Tests of other programs leave jobs in this database, some very old. A
	// suspended workspace's jobs do not count; this change is rolled back.
	do(t, tx, `UPDATE tenants SET status = 'suspended' WHERE id <> $1 AND status = 'active'`, tenant)
	const old = `now() - interval '100 days'`
	do(t, tx, `INSERT INTO batch_upload_jobs (tenant_id, model_id, model_version_id, object_key, etag, size_bytes, status, started_at, heartbeat_at, created_at) VALUES ($1, $2, $3, 'k3', 'e', 1, 'running', now(), now(), `+old+`)`, tenant, model, version)
	waits := func(kind string, want bool) {
		t.Helper()
		got, err := readTotals(context.Background(), tx)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Oldest) != len(jobNames) {
			t.Fatalf("%d kinds, want %d: %v", len(got.Oldest), len(jobNames), got.Oldest)
		}
		if is := got.Oldest[kind] > 100*24*time.Hour-time.Minute; is != want {
			t.Errorf("%s: the oldest has waited %v; waits 100 days: %v, want %v", kind, got.Oldest[kind], is, want)
		}
	}
	for _, k := range jobNames {
		waits(k.kind, false)
	}
	do(t, tx, `INSERT INTO baselines (model_version_id, tenant_id, type, reference_pointer, created_at) VALUES ($1, $2, 'static', 's3://x/y', `+old+`)`, version, tenant)
	do(t, tx, `INSERT INTO batch_upload_jobs (tenant_id, model_id, model_version_id, object_key, etag, size_bytes, created_at) VALUES ($1, $2, $3, 'k1', 'e', 1, `+old+`), ($1, $2, $3, 'k2', 'e', 1, now())`, tenant, model, version)
	do(t, tx, `INSERT INTO drift_exports (tenant_id, model_version_id, requested_by, resolution, from_day, to_day, created_at) VALUES ($1, $2, 'u', '1h', current_date, current_date, `+old+`)`, tenant, version)
	do(t, tx, `INSERT INTO repair_jobs (tenant_id, model_id, model_version_id, from_day, to_day, target, created_at) VALUES ($1, $2, $3, current_date, current_date, 'y', `+old+`)`, tenant, model, version)
	do(t, tx, `INSERT INTO audit_exports (tenant_id, requested_by, created_at) VALUES ($1, 'u', `+old+`)`, tenant)
	base := one[string](t, tx, `SELECT id::text FROM baselines WHERE tenant_id = $1`, tenant)
	do(t, tx, `INSERT INTO reprocess_jobs (tenant_id, model_id, model_version_id, baseline_id, from_day, to_day, days_total, created_at) VALUES ($1, $2, $3, $4, current_date - 1, current_date - 1, 1, `+old+`)`, tenant, model, version, base)

	// An alert that nobody has sent on, and its message: only by e-mail.
	rule := one[string](t, tx, `INSERT INTO alert_rules (model_version_id, tenant_id, feature_name, metric_type, threshold, comparison) VALUES ($1, $2, 'x', 'psi', 0.2, 'gt') RETURNING id::text`, version, tenant)
	alert := one[string](t, tx, `INSERT INTO alerts (alert_rule_id, tenant_id, severity, status) VALUES ($1, $2, 'warning', 'new') RETURNING id::text`, rule, tenant)
	channel := one[string](t, tx, `INSERT INTO notification_channels (tenant_id, type, config) VALUES ($1, 'email', '{}') RETURNING id::text`, tenant)
	event := one[string](t, tx, `SELECT gen_random_uuid()::text`)
	do(t, tx, `INSERT INTO alert_event_outbox (event_id, tenant_id, alert_id, kind, payload, created_at) VALUES ($1, $2, $3, 'new', 'x', `+old+`)`, event, tenant, alert)
	message := func(kind, status string) {
		do(t, tx, `INSERT INTO notification_dispatches (id, tenant_id, alert_id, alert_event_id, notification_channel_id, channel_type, alert_snapshot, status, delivered_at, created_at)
			VALUES (gen_random_uuid(), $1, $2, gen_random_uuid(), $3, $4, '{}', $5, CASE WHEN $5 = 'delivered' THEN now() END, `+old+`)`, tenant, alert, channel, kind, status)
	}
	message("email", "delivered")
	message("email", "failed_permanent")
	message("webhook", "pending")
	waits("alert_email", false)
	message("email", "pending")
	for _, k := range jobNames {
		waits(k.kind, true)
	}

	// A suspended workspace's jobs wait on purpose (Task 40).
	do(t, tx, `UPDATE tenants SET status = 'suspended' WHERE id = $1`, tenant)
	for _, k := range jobNames {
		waits(k.kind, false)
	}
}

func TestTotals_WorkspaceNames(t *testing.T) {
	tx, tenant, _, _ := begin(t)
	got, err := readTotals(context.Background(), tx)
	if err != nil {
		t.Fatal(err)
	}
	if got.Workspaces[tenant] != `Task 42 "probe"` {
		t.Errorf("name = %q", got.Workspaces[tenant])
	}
}

// The login itself: the two functions work, and no table can be read.
func TestLogin_ReadsTotalsOnly(t *testing.T) {
	c := asHealth(t)
	if _, err := readTotals(context.Background(), c); err != nil {
		t.Fatalf("read the totals as fddp_health: %v", err)
	}
	for _, table := range []string{"tenants", "users", "alerts", "notification_dispatches", "batch_upload_jobs", "api_keys"} {
		_, err := c.Exec(context.Background(), "SELECT count(*) FROM "+table)
		if err == nil || !strings.Contains(err.Error(), "42501") {
			t.Errorf("%s: %v, want permission denied", table, err)
		}
	}
}
