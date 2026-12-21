package main

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func ptr[T any](v T) *T { return &v }

func TestRowsFromReport_MappingRules(t *testing.T) {
	rep := bridgeReport{Features: []bridgeFeatureResult{
		{Name: "age", FeatureType: "numeric", WindowCount: 9, DetectorResults: []bridgeDetectorResult{
			{MetricType: "psi", Value: ptr(0.25), Status: "ok"},
			{MetricType: "ks", Value: ptr(0.1), Status: "ok", Approximate: true},
		}},
		{Name: "country", FeatureType: "categorical", WindowCount: 4, DetectorResults: []bridgeDetectorResult{
			{MetricType: "chi_squared", Value: ptr(3.5), PValue: ptr(0.04), Status: "ok"},
			{MetricType: "js_divergence", Value: ptr(0.02), Status: "ok"},
		}},
		{Name: "sparse", FeatureType: "numeric", WindowCount: 0, DetectorResults: []bridgeDetectorResult{
			{MetricType: "psi", Status: "insufficient_data"},
			{MetricType: "ks", Status: "insufficient_data", Approximate: true},
		}},
		{Name: "future", FeatureType: "numeric", WindowCount: 3, DetectorResults: []bridgeDetectorResult{
			{MetricType: "wasserstein", Value: ptr(1.0), Status: "ok"}, // not a stored metric type
		}},
	}}
	rows := rowsFromReport(rep)
	want := []metricRow{
		{"age", "psi", 0.25, 9}, {"age", "ks", 0.1, 9},
		{"country", "chi_squared", 3.5, 4}, {"country", "js_divergence", 0.02, 4},
	}
	if len(rows) != len(want) {
		t.Fatalf("rows = %+v", rows)
	}
	for i := range want {
		if rows[i] != want[i] {
			t.Fatalf("row %d = %+v, want %+v (the chi-squared p-value must not become a row)", i, rows[i], want[i])
		}
	}
}

func TestValidateRows(t *testing.T) {
	good := metricRow{"f", "psi", 0.5, 1}
	for _, bad := range []metricRow{
		{"f", "psi", math.NaN(), 1}, {"f", "psi", math.Inf(1), 1}, {"f", "psi", math.Inf(-1), 1},
		{"", "psi", 1, 1}, {"f", "p_value", 1, 1}, {"f", "psi", 1, -1},
	} {
		if err := validateRows([]metricRow{good, bad}); !errors.Is(err, errInvalidMetricRow) {
			t.Errorf("%+v accepted", bad)
		}
	}
	if validateRows([]metricRow{good}) != nil {
		t.Fatal("good row rejected")
	}
}

func TestWindowLockKey(t *testing.T) {
	k := windowLockKey(tenantA, versionA, t0)
	if k != windowLockKey(tenantA, versionA, t0.In(time.FixedZone("x", 3600))) {
		t.Fatal("key depends on time zone")
	}
	for _, other := range []int64{
		windowLockKey(tenantB, versionA, t0), windowLockKey(tenantA, versionB, t0), windowLockKey(tenantA, versionA, t0.Add(WindowLength)),
	} {
		if other == k {
			t.Fatal("distinct windows share a key")
		}
	}
}

// readRows reads a tenant's stored rows as the TSDB owner: since Task 22
// (timeseries 0004) the writer login has no SELECT on drift_metrics.
func readRows(t *testing.T, _ *pgxpool.Pool, tenant, version string) []map[string]any {
	t.Helper()
	var out []map[string]any
	err := tenantTx(t, metricsOwnerPool(t), tenant, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT feature_name, metric_type, window_start, window_end, value, sample_count, computed_by
			FROM drift_metrics WHERE tenant_id = $1::uuid AND model_version_id = $2::uuid
			ORDER BY window_start, feature_name, metric_type`, tenant, version)
		if err != nil {
			return err
		}
		ms, err := pgx.CollectRows(rows, pgx.RowToMap)
		out = ms
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMetricsWriter_SchemaFromMigration0001(t *testing.T) {
	pool := metricsPool(t)
	ctx := context.Background()
	var rls bool
	if err := pool.QueryRow(ctx, `SELECT relrowsecurity FROM pg_class WHERE relname = 'drift_metrics'`).Scan(&rls); err != nil || !rls {
		t.Fatalf("RLS enabled = %v (%v)", rls, err)
	}
	// Task 22 (timeseries 0004): the writer login has no privilege on the
	// table; it writes and reads only through the stream functions.
	var sel, ins, upd, del, fx, fr, fu bool
	err := pool.QueryRow(ctx, `SELECT has_table_privilege('drift_metrics','SELECT'), has_table_privilege('drift_metrics','INSERT'),
		has_table_privilege('drift_metrics','UPDATE'), has_table_privilege('drift_metrics','DELETE'),
		has_function_privilege('public.metrics_stream_window_exists(uuid,uuid,timestamptz)', 'EXECUTE'),
		has_function_privilege('public.metrics_stream_window_rows(uuid,uuid,timestamptz)', 'EXECUTE'),
		has_function_privilege('public.metrics_stream_upsert(uuid,uuid,text,text,timestamptz,timestamptz,double precision,bigint)', 'EXECUTE')`).
		Scan(&sel, &ins, &upd, &del, &fx, &fr, &fu)
	if err != nil || sel || ins || upd || del || !fx || !fr || !fu {
		t.Fatalf("table select=%v insert=%v update=%v delete=%v; execute exists=%v rows=%v upsert=%v (%v); want no table privilege and EXECUTE on the three functions",
			sel, ins, upd, del, fx, fr, fu, err)
	}
	var cols []string
	rows, _ := metricsOwnerPool(t).Query(ctx, `SELECT column_name FROM information_schema.columns WHERE table_name = 'drift_metrics' ORDER BY ordinal_position`)
	cols, err = pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	want := "tenant_id,model_version_id,feature_name,metric_type,window_start,window_end,value,sample_count,computed_by"
	if strings.Join(cols, ",") != want {
		t.Fatalf("columns = %v (no p-value or baseline_id column)", cols)
	}
}

func TestMetricsWriter_WriteR2AndUpsert(t *testing.T) {
	pool := metricsPool(t)
	m := &metricsWriter{pool: pool, timeout: 10 * time.Second}
	ctx := context.Background()
	tenant, version := newUUID(t), newUUID(t)
	rows := []metricRow{{"age", "psi", 0.25, 9}, {"age", "ks", 0.125, 9}, {"country", "js_divergence", 0.5, 3}}

	if ok, err := m.Exists(ctx, tenant, version, t0); err != nil || ok {
		t.Fatalf("exists before write = %v, %v", ok, err)
	}
	out, err := m.WriteWindow(ctx, tenant, version, t0, rows)
	if err != nil || out != writePersisted {
		t.Fatalf("write = %v, %v", out, err)
	}
	got := readRows(t, pool, tenant, version)
	if len(got) != 3 {
		t.Fatalf("rows = %v", got)
	}
	for _, r := range got {
		if r["computed_by"] != "stream" || !r["window_start"].(time.Time).Equal(t0) || !r["window_end"].(time.Time).Equal(t0.Add(5*time.Minute)) {
			t.Fatalf("row = %v", r)
		}
	}
	if got[0]["feature_name"] != "age" || got[0]["metric_type"] != "ks" || got[0]["value"].(float64) != 0.125 || got[0]["sample_count"].(int64) != 9 {
		t.Fatalf("row 0 = %v", got[0])
	}
	if ok, err := m.Exists(ctx, tenant, version, t0); err != nil || !ok {
		t.Fatalf("exists after write = %v, %v", ok, err)
	}

	// R2: a second flush of the same window writes nothing.
	out, err = m.WriteWindow(ctx, tenant, version, t0, []metricRow{{"age", "psi", 99, 99}})
	if err != nil || out != writeAlreadyPersisted {
		t.Fatalf("second write = %v, %v", out, err)
	}
	if v := readRows(t, pool, tenant, version)[1]["value"].(float64); v != 0.25 {
		t.Fatalf("R2 overwrote value: %v", v)
	}

	// The upsert itself is idempotent on the window key and updates only
	// window_end, value and sample_count.
	err = tenantTx(t, pool, tenant, func(ctx context.Context, tx pgx.Tx) error {
		for i := 0; i < 2; i++ {
			if _, err := tx.Exec(ctx, upsertQuery, tenant, version, "age", "psi", t0, t0.Add(5*time.Minute), 0.75, int64(10+i)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	got = readRows(t, pool, tenant, version)
	if len(got) != 3 || got[1]["value"].(float64) != 0.75 || got[1]["sample_count"].(int64) != 11 {
		t.Fatalf("after upserts = %v", got)
	}

	// A different window of the same version is independent.
	if out, err := m.WriteWindow(ctx, tenant, version, t0.Add(5*time.Minute), rows[:1]); err != nil || out != writePersisted {
		t.Fatalf("next window = %v, %v", out, err)
	}
}

func TestMetricsWriter_TenantIsolation(t *testing.T) {
	pool := metricsPool(t)
	m := &metricsWriter{pool: pool, timeout: 10 * time.Second}
	ctx := context.Background()
	tenant, other, version := newUUID(t), newUUID(t), newUUID(t)
	if _, err := m.WriteWindow(ctx, tenant, version, t0, []metricRow{{"age", "psi", 0.5, 1}}); err != nil {
		t.Fatal(err)
	}
	if len(readRows(t, pool, other, version)) != 0 {
		t.Fatal("another tenant can read the rows")
	}
	if ok, _ := m.Exists(ctx, other, version, t0); ok {
		t.Fatal("R2 check sees another tenant's rows")
	}
	// The other tenant's flush of the "same" window is its own window.
	if out, err := m.WriteWindow(ctx, other, version, t0, []metricRow{{"age", "psi", 0.1, 1}}); err != nil || out != writePersisted {
		t.Fatalf("other tenant write = %v, %v", out, err)
	}
	// Task 22: the writer login cannot read the table at all (no SELECT).
	var n int
	var pgErr *pgconn.PgError
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM drift_metrics WHERE model_version_id = $1::uuid`, version).Scan(&n); !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("direct read: %d rows, err = %v; want permission denied 42501", n, err)
	}

	// A row for a tenant other than app.tenant_id is refused (the upsert
	// function's tenant check, 42501).
	err := tenantTx(t, pool, tenant, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, upsertQuery, other, version, "x", "psi", t0, t0.Add(5*time.Minute), 0.1, int64(1))
		return err
	})
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("cross-tenant insert: err = %v, want RLS violation 42501", err)
	}
	// Without any tenant context nothing can be written.
	_, err = pool.Exec(ctx, upsertQuery, tenant, version, "y", "psi", t0, t0.Add(5*time.Minute), 0.1, int64(1))
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("no-context insert: err = %v", err)
	}
	// No DELETE privilege.
	err = tenantTx(t, pool, tenant, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM drift_metrics WHERE model_version_id = $1::uuid`, version)
		return err
	})
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("delete: err = %v, want permission denied", err)
	}
	if _, err := m.WriteWindow(ctx, "not-a-uuid", version, t0, []metricRow{{"age", "psi", 0.5, 1}}); !errors.Is(err, errInvalidTenant) {
		t.Fatalf("invalid tenant: %v", err)
	}
}

func TestMetricsWriter_DatabaseConstraints(t *testing.T) {
	pool := metricsOwnerPool(t) // table constraints, checked as the owner (Task 22: the writer has no INSERT)
	tenant, version := newUUID(t), newUUID(t)
	insert := func(feature, metric string, value float64, count int64, computedBy string) error {
		return tenantTx(t, pool, tenant, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO drift_metrics VALUES ($1::uuid,$2::uuid,$3,$4,$5,$6,$7,$8,$9)`,
				tenant, version, feature, metric, t0, t0.Add(5*time.Minute), value, count, computedBy)
			return err
		})
	}
	for name, err := range map[string]error{
		"NaN":         insert("f", "psi", math.NaN(), 1, "stream"),
		"+Inf":        insert("f", "psi", math.Inf(1), 1, "stream"),
		"-Inf":        insert("f", "psi", math.Inf(-1), 1, "stream"),
		"computed_by": insert("f", "psi", 1, 1, "other"),
		"empty name":  insert("", "psi", 1, 1, "stream"),
		"negative n":  insert("f", "psi", 1, -1, "stream"),
	} {
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
			t.Errorf("%s: err = %v, want check violation", name, err)
		}
	}
	if err := insert("f", "psi", 1, 1, "batch"); err != nil {
		t.Fatalf("batch row rejected: %v", err)
	}
	// stream and batch rows of the same window coexist (computed_by is part of the key).
	m := &metricsWriter{pool: pool, timeout: 10 * time.Second}
	if out, err := m.WriteWindow(context.Background(), tenant, version, t0, []metricRow{{"f", "psi", 2, 1}}); err != nil || out != writePersisted {
		t.Fatalf("stream write next to batch row = %v, %v", out, err)
	}
}

func TestMetricsWriter_FailureLeavesNoPartialRows(t *testing.T) {
	pool := metricsPool(t)
	m := &metricsWriter{pool: pool, timeout: 10 * time.Second}
	tenant, version := newUUID(t), newUUID(t)
	rows := []metricRow{
		{"a", "psi", 0.1, 1}, {"b", "psi", 0.2, 1},
		{"bad\xff\xfe", "psi", 0.3, 1}, // invalid UTF-8: PostgreSQL rejects the third upsert
	}
	if _, err := m.WriteWindow(context.Background(), tenant, version, t0, rows); err == nil {
		t.Fatal("expected failure")
	}
	if got := readRows(t, pool, tenant, version); len(got) != 0 {
		t.Fatalf("partial rows committed: %v", got)
	}
	// Validation failures write nothing either.
	if _, err := m.WriteWindow(context.Background(), tenant, version, t0, []metricRow{{"a", "psi", 1, 1}, {"b", "psi", math.NaN(), 1}}); !errors.Is(err, errInvalidMetricRow) {
		t.Fatalf("err = %v", err)
	}
	if got := readRows(t, pool, tenant, version); len(got) != 0 {
		t.Fatalf("rows after validation failure: %v", got)
	}
}

func TestMetricsWriter_ConcurrentFlushesSerializedByAdvisoryLock(t *testing.T) {
	pool := metricsPool(t)
	tenant, version := newUUID(t), newUUID(t)
	rows := []metricRow{{"age", "psi", 0.5, 2}}

	firstHasLock := make(chan struct{})
	release := make(chan struct{})
	first := &metricsWriter{pool: pool, timeout: 10 * time.Second, afterLock: func() {
		close(firstHasLock)
		<-release
	}}
	var secondLocked time.Time
	second := &metricsWriter{pool: pool, timeout: 10 * time.Second, afterLock: func() { secondLocked = time.Now() }}

	var wg sync.WaitGroup
	var out1, out2 writeOutcome
	var err1, err2 error
	wg.Add(1)
	go func() {
		defer wg.Done()
		out1, err1 = first.WriteWindow(context.Background(), tenant, version, t0, rows)
	}()
	<-firstHasLock
	wg.Add(1)
	go func() {
		defer wg.Done()
		out2, err2 = second.WriteWindow(context.Background(), tenant, version, t0, []metricRow{{"age", "psi", 0.9, 7}})
	}()
	time.Sleep(300 * time.Millisecond)
	if !secondLocked.IsZero() {
		t.Fatal("second flush acquired the lock while the first held it")
	}
	releasedAt := time.Now()
	close(release)
	wg.Wait()
	if err1 != nil || err2 != nil {
		t.Fatalf("errors: %v %v", err1, err2)
	}
	if out1 != writePersisted || out2 != writeAlreadyPersisted {
		t.Fatalf("outcomes = %v, %v; want persisted then already-persisted", out1, out2)
	}
	if secondLocked.Before(releasedAt) {
		t.Fatal("second flush was not serialized behind the first")
	}
	got := readRows(t, pool, tenant, version)
	if len(got) != 1 || got[0]["value"].(float64) != 0.5 {
		t.Fatalf("rows = %v", got)
	}
}
