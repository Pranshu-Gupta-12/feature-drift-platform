package main

// Task 37 (ADR-0027) on the real database (migration 0037), as the two real
// logins. Skips without a database.
//
// Environment (tasks0-18/run-acceptance.sh module_env): POSTGRES_SERVICE_USER
// = fddp_usage, TEST_METER_POSTGRES_USER = fddp_usage_meter, their passwords;
// POSTGRES_ADMIN_USER / _PASSWORD for the owner (fixtures); TEST_ASSERTION_KEY.

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

func init() {
	// Task 25 pattern: with the run's key, BeginTx mints the assertion the
	// gateway would send (test code only; a service never holds the key).
	if err := authmiddleware.EnableTestAssertionMinting(os.Getenv("TEST_ASSERTION_KEY")); err != nil {
		panic("TEST_ASSERTION_KEY: " + err.Error())
	}
}

type itEnv struct {
	owner *pgxpool.Pool
	meter *pgxMeterFuncs
	usage *pgxUsageRepo
	part  int32 // this test's own Kafka partition number
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func newIT(t *testing.T) *itEnv {
	t.Helper()
	if os.Getenv("POSTGRES_SERVICE_USER") == "" {
		t.Skip("skipping: POSTGRES_SERVICE_USER (fddp_usage) not set")
	}
	pool := func(user, password string) *pgxpool.Pool {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		p, err := newPool(ctx, dbConfig{Host: envOr("POSTGRES_HOST", "localhost"), Port: envOr("POSTGRES_PORT", "5432"),
			Database: envOr("POSTGRES_DB", "fddp"), SSLMode: "disable", User: user, Password: password})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return p
	}
	e := &itEnv{
		owner: pool(envOr("POSTGRES_ADMIN_USER", "fddp_dev"), envOr("POSTGRES_ADMIN_PASSWORD", "fddp_dev_local_only")),
		meter: &pgxMeterFuncs{pool: pool(os.Getenv("TEST_METER_POSTGRES_USER"), os.Getenv("TEST_METER_POSTGRES_PASSWORD"))},
		usage: &pgxUsageRepo{pool: pool(os.Getenv("POSTGRES_SERVICE_USER"), os.Getenv("POSTGRES_SERVICE_PASSWORD"))},
		part:  1_000_000 + int32(time.Now().UnixNano()%1_000_000_000),
	}
	t.Cleanup(func() {
		_, _ = e.owner.Exec(context.Background(), `DELETE FROM usage_meter_offsets WHERE kafka_partition = $1`, e.part)
	})
	return e
}

func (e *itEnv) tenant(t *testing.T) string {
	t.Helper()
	var id string
	if err := e.owner.QueryRow(context.Background(),
		`INSERT INTO tenants (name, tier, region) VALUES ('usage-it', 'starter', 'us-east-1') RETURNING id::text`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = e.owner.Exec(context.Background(), `DELETE FROM usage_counters WHERE tenant_id = $1::uuid`, id)
		_, _ = e.owner.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1::uuid`, id)
	})
	return id
}

func (e *itEnv) read(t *testing.T, tenant, period string) *UsageSummary {
	t.Helper()
	u, err := e.usage.Usage(context.Background(), tenant, period)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestIT_CountsAndOffsetMoveTogether(t *testing.T) {
	e := newIT(t)
	ctx := context.Background()
	a, b := e.tenant(t), e.tenant(t)
	month := periodOf(time.Now())
	gone := "00000000-0000-4000-8000-00000000dead"

	unknown, ok, err := e.meter.Record(ctx, e.part, 0, 10, []tenantCount{{a, month, 4}, {b, month, 1}, {a, "2020-01", 2}, {gone, month, 3}})
	if err != nil || !ok || unknown != 3 {
		t.Fatalf("first batch: unknown %d, recorded %t, %v", unknown, ok, err)
	}
	// The same batch again changes nothing.
	if _, ok, err = e.meter.Record(ctx, e.part, 0, 10, []tenantCount{{a, month, 4}}); err != nil || ok {
		t.Fatalf("repeated batch: recorded %t, %v", ok, err)
	}
	// Invalid counts change nothing, the offset included.
	for _, bad := range [][]tenantCount{{{a, "2026-13", 1}}, {{a, month, 0}}, {{a, month, 11}}} {
		if _, _, err := e.meter.Record(ctx, e.part, 10, 20, bad); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	if n, err := e.meter.Offset(ctx, e.part); err != nil || n != 10 {
		t.Fatalf("offset %d, %v", n, err)
	}
	if _, ok, err = e.meter.Record(ctx, e.part, 10, 12, nil); err != nil || !ok {
		t.Fatalf("empty batch: %t, %v", ok, err)
	}
	if u := e.read(t, a, month); u.PredictionsIngested != 4 || u.StorageBytes != 0 || u.StorageMeasuredAt != nil {
		t.Fatalf("tenant a: %+v", u)
	}
	if u := e.read(t, b, month); u.PredictionsIngested != 1 {
		t.Fatalf("tenant b: %+v", u)
	}
	if u := e.read(t, a, "2019-01"); u.PredictionsIngested != 0 {
		t.Fatalf("a month without usage: %+v", u)
	}
}

func TestIT_ConcurrentMetersCountOnce(t *testing.T) {
	e := newIT(t)
	a := e.tenant(t)
	month := periodOf(time.Now())
	var wg sync.WaitGroup
	recorded := make([]bool, 8)
	for i := range recorded {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, ok, err := e.meter.Record(context.Background(), e.part, 0, 5, []tenantCount{{a, month, 5}})
			if err != nil {
				t.Error(err)
			}
			recorded[i] = ok
		}()
	}
	wg.Wait()
	n := 0
	for _, ok := range recorded {
		if ok {
			n++
		}
	}
	if u := e.read(t, a, month); n != 1 || u.PredictionsIngested != 5 {
		t.Fatalf("%d batches recorded, %d predictions", n, u.PredictionsIngested)
	}
}

func TestIT_Storage(t *testing.T) {
	e := newIT(t)
	ctx := context.Background()
	a, b := e.tenant(t), e.tenant(t)
	month := periodOf(time.Now())
	tenants, err := e.meter.Tenants(ctx)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, id := range tenants {
		seen[id] = true
	}
	if !seen[a] || !seen[b] {
		t.Fatal("a tenant is missing from the measurement list")
	}
	// Before this month's first measurement the last one is still shown.
	if _, err := e.owner.Exec(ctx, `INSERT INTO usage_counters (tenant_id, period, storage_bytes, storage_measured_at)
		VALUES ($1::uuid, '2020-01', 900, now() - interval '1 day')`, a); err != nil {
		t.Fatal(err)
	}
	if u := e.read(t, a, month); u.StorageBytes != 900 || u.StorageMeasuredAt == nil {
		t.Fatalf("earlier measurement: %+v", u)
	}
	for _, size := range []int64{1000, 250} { // it may shrink: retention deletes old data
		if err := e.meter.RecordStorage(ctx, a, size); err != nil {
			t.Fatal(err)
		}
		if u := e.read(t, a, month); u.StorageBytes != size || time.Since(*u.StorageMeasuredAt) > time.Minute {
			t.Fatalf("storage: %+v", u)
		}
	}
	if err := e.meter.RecordStorage(ctx, a, -1); err == nil {
		t.Fatal("a negative size was accepted")
	}
	if u := e.read(t, b, month); u.StorageBytes != 0 || u.StorageMeasuredAt != nil {
		t.Fatalf("tenant b: %+v", u)
	}
}

func TestIT_LoginsCanDoNothingElse(t *testing.T) {
	e := newIT(t)
	ctx := context.Background()
	a := e.tenant(t)
	if err := e.meter.RecordStorage(ctx, a, 1); err != nil {
		t.Fatal(err)
	}
	// Without the gateway's verified tenant the API login sees no row.
	var n int
	if err := e.usage.pool.QueryRow(ctx, `SELECT count(*) FROM usage_counters`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rows without a tenant: %d, %v", n, err)
	}
	for _, sql := range []string{`UPDATE usage_counters SET storage_bytes = 0`, `SELECT usage_storage_record(gen_random_uuid(), 1)`, `SELECT 1 FROM usage_meter_offsets`} {
		if _, err := e.usage.pool.Exec(ctx, sql); err == nil {
			t.Errorf("fddp_usage may run: %s", sql)
		}
	}
	for _, sql := range []string{`SELECT 1 FROM usage_counters`, `SELECT 1 FROM usage_meter_offsets`, `SELECT 1 FROM tenants`} {
		if _, err := e.meter.pool.Exec(ctx, sql); err == nil {
			t.Errorf("fddp_usage_meter may run: %s", sql)
		}
	}
}
