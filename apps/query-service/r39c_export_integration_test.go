package main

// Task 39C on the real databases (migrations 0041 and timeseries/0010) with
// the service's and the worker's own logins; the file store is in memory
// (the CI step drift-export-e2e uses the real one). Environment:
//
//	TEST_EXPORT_POSTGRES_USER/_PASSWORD    fddp_drift_exporter
//	TEST_EXPORT_TIMESCALE_USER/_PASSWORD   fddp_metrics_exporter
//	TEST_POSTGRES_OWNER_DSN                moves expires_at and started_at

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

type exportStack struct {
	repo  *pgxExportRepository
	w     *exportWorker
	files *memFiles
	owner *pgxpool.Pool // OLTP
	tsdb  *pgxpool.Pool
	f     tenantFixture
}

func newExportStack(t *testing.T) *exportStack {
	t.Helper()
	jobs, metrics := oltpConfigFromEnv(), tsdbConfigFromEnv()
	jobs.User, jobs.Password = envOrSkip(t, "TEST_EXPORT_POSTGRES_USER"), envOrSkip(t, "TEST_EXPORT_POSTGRES_PASSWORD")
	metrics.User, metrics.Password = envOrSkip(t, "TEST_EXPORT_TIMESCALE_USER"), envOrSkip(t, "TEST_EXPORT_TIMESCALE_PASSWORD")
	owner, err := pgxpool.New(context.Background(), envOrSkip(t, "TEST_POSTGRES_OWNER_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner.Close)
	s := &exportStack{owner: owner, files: &memFiles{m: map[string][]byte{}}, tsdb: writerPool(t), f: seedTenant(t, oltpPool(t))}
	s.repo = newPgxExportRepository(servicePool(t))
	s.w = &exportWorker{queue: &pgxExportQueue{pool: connect(t, jobs, "SELECT 1")}, results: &pgxResultReader{pool: connect(t, metrics, "SELECT 1")},
		files: s.files, cfg: exportConfig{MaxRows: 1000, Lease: 10 * time.Minute}}
	t.Cleanup(func() {
		_, _ = s.tsdb.Exec(context.Background(), `DELETE FROM drift_metrics_rollups WHERE model_version_id = $1::uuid`, s.f.v1)
		_, _ = s.owner.Exec(context.Background(), `DELETE FROM drift_exports WHERE tenant_id = $1::uuid`, s.f.tenant)
	})
	return s
}

func (s *exportStack) principal() *authmiddleware.Principal {
	return &authmiddleware.Principal{TenantID: s.f.tenant, Subject: "u39c", Role: "viewer", AuthMethod: authMethodOIDC}
}

func (s *exportStack) create(t *testing.T, r exportRequest) *exportJob {
	t.Helper()
	j, err := s.repo.Create(context.Background(), s.principal(), r)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return j
}

// work runs the worker until the job has left pending and running.
func (s *exportStack) work(t *testing.T, id string) *exportJob {
	t.Helper()
	for i := 0; i < 50; i++ {
		if _, err := s.w.once(context.Background()); err != nil {
			t.Fatalf("worker: %v", err)
		}
		j, err := s.repo.Get(context.Background(), s.f.tenant, id)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if j.Status != "pending" && j.Status != "running" {
			return j
		}
	}
	t.Fatal("the job did not finish")
	return nil
}

func (s *exportStack) rollup(t *testing.T, tenant, feature, metric, res string, start time.Time, v float64) {
	t.Helper()
	length := 24 * time.Hour
	if res == "1h" {
		length = time.Hour
	}
	if _, err := s.tsdb.Exec(context.Background(), `INSERT INTO drift_metrics_rollups (tenant_id, model_version_id, feature_name, metric_type,
		resolution, window_start, window_end, value, sample_count) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 100)`,
		tenant, s.f.v1, feature, metric, res, start, start.Add(length), v); err != nil {
		t.Fatal(err)
	}
}

func TestIntegration_R39C_FileHoldsExactlyTheRequest(t *testing.T) {
	s := newExportStack(t)
	old := exportPage
	exportPage = 3 // several pages, with ties on window_start
	t.Cleanup(func() { exportPage = old })
	d := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -10)
	other := newUUID(t)
	for i := -1; i <= 3; i++ { // -1 and 3 are outside d … d+2
		for _, f := range []string{"b", "B", "a"} {
			s.rollup(t, s.f.tenant, f, "psi", "1d", d.AddDate(0, 0, i), float64(i))
		}
		s.rollup(t, s.f.tenant, "price", "rmse", "1d", d.AddDate(0, 0, i), 2.5)
		s.rollup(t, s.f.tenant, "a", "psi", "1h", d.AddDate(0, 0, i).Add(23*time.Hour), 9)
		s.rollup(t, other, "a", "psi", "1d", d.AddDate(0, 0, i), 99)
	}
	j := s.work(t, s.create(t, exportRequest{VersionID: s.f.v1, Resolution: "1d", From: d, To: d.AddDate(0, 0, 2)}).JobID)
	if j.Status != "completed" || j.RowCount == nil || *j.RowCount != 12 || j.ExpiresAt == nil || time.Until(*j.ExpiresAt) < 6*24*time.Hour {
		t.Fatalf("daily: %+v", j)
	}
	rows, err := csv.NewReader(bytes.NewReader(s.files.m[j.objectKey])).ReadAll()
	if err != nil || len(rows) != 13 {
		t.Fatalf("daily file: %d lines, %v", len(rows), err)
	}
	for i, want := range []string{"B", "a", "b", "price", "B", "a", "b", "price"} {
		r := rows[i+1]
		if r[4] != want || r[2] != d.AddDate(0, 0, i/4).In(exportZone).Format(time.RFC3339) || r[6] == "99" {
			t.Fatalf("line %d: %v, want %s", i+1, r, want)
		}
	}
	j = s.work(t, s.create(t, exportRequest{VersionID: s.f.v1, Resolution: "1h", From: d, To: d}).JobID)
	if j.Status != "completed" || *j.RowCount != 1 {
		t.Fatalf("hourly: %+v", j)
	}
	j = s.work(t, s.create(t, exportRequest{VersionID: s.f.v1, Resolution: "1d", From: d, To: d.AddDate(0, 0, 2), Features: []string{"a", "price"}, Metrics: []string{"psi"}}).JobID)
	if j.Status != "completed" || *j.RowCount != 3 {
		t.Fatalf("filtered: %+v", j)
	}
	j = s.work(t, s.create(t, exportRequest{VersionID: s.f.v2, Resolution: "1d", From: d, To: d}).JobID)
	if j.Status != "completed" || *j.RowCount != 0 {
		t.Fatalf("no results is an empty file: %+v", j)
	}
	s.w.cfg.MaxRows = 11
	j = s.work(t, s.create(t, exportRequest{VersionID: s.f.v1, Resolution: "1d", From: d, To: d.AddDate(0, 0, 2)}).JobID)
	if j.Status != "failed" || j.Error == nil || *j.Error != "too_many_rows" || j.objectKey != "" {
		t.Fatalf("too many rows: %+v", j)
	}
}

func TestIntegration_R39C_LimitIsolationAndAudit(t *testing.T) {
	s := newExportStack(t)
	ctx := context.Background()
	today := time.Now().UTC().Truncate(24 * time.Hour)
	req := exportRequest{VersionID: s.f.v1, Resolution: "1d", From: today, To: today}
	missing := req
	missing.VersionID = newUUID(t)
	if _, err := s.repo.Create(ctx, s.principal(), missing); !errors.Is(err, errVersionNotFound) {
		t.Fatalf("unknown version: %v", err)
	}
	// Ten requests at once: exactly three are taken.
	results := make(chan error, 10)
	for i := 0; i < cap(results); i++ {
		go func() { _, err := s.repo.Create(ctx, s.principal(), req); results <- err }()
	}
	taken := 0
	for i := 0; i < cap(results); i++ {
		if err := <-results; err == nil {
			taken++
		} else if !errors.Is(err, errTooManyExports) {
			t.Fatalf("create: %v", err)
		}
	}
	if taken != maxOpenExports {
		t.Fatalf("%d exports taken, want %d", taken, maxOpenExports)
	}
	var audited int
	var id string
	if err := s.owner.QueryRow(ctx, `SELECT count(*), max(resource_id::text) FROM audit_outbox WHERE tenant_id = $1::uuid
		AND action = 'drift_export.created' AND actor_subject = 'u39c'`, s.f.tenant).Scan(&audited, &id); err != nil || audited != taken {
		t.Fatalf("audited %d (%v), want %d", audited, err, taken)
	}
	other := seedTenant(t, oltpPool(t))
	if _, err := s.repo.Get(ctx, other.tenant, id); !errors.Is(err, errExportNotFound) {
		t.Fatalf("another tenant reads the job: %v", err)
	}
	p := &authmiddleware.Principal{TenantID: other.tenant, Subject: "x", Role: "owner", AuthMethod: authMethodOIDC}
	if _, err := s.repo.Create(ctx, p, req); !errors.Is(err, errVersionNotFound) {
		t.Fatalf("another tenant exports this version: %v", err)
	}
}

func TestIntegration_R39C_LostWorkerAndExpiry(t *testing.T) {
	s := newExportStack(t)
	ctx := context.Background()
	today := time.Now().UTC().Truncate(24 * time.Hour)
	id := s.create(t, exportRequest{VersionID: s.f.v1, Resolution: "1d", From: today, To: today}).JobID
	// A worker takes the job and disappears; another takes it after the lease.
	var first *exportTask
	for first == nil || first.ID != id {
		var err error
		if first, err = s.w.queue.Claim(ctx, s.w.cfg.Lease); err != nil || first == nil {
			t.Fatalf("claim: %v %v", first, err)
		}
	}
	if j, _ := s.repo.Get(ctx, s.f.tenant, id); j == nil || j.Status != "running" {
		t.Fatalf("claimed: %+v", j)
	}
	if _, err := s.owner.Exec(ctx, `UPDATE drift_exports SET started_at = now() - interval '11 minutes' WHERE id = $1::uuid`, id); err != nil {
		t.Fatal(err)
	}
	j := s.work(t, id)
	if j.Status != "completed" || j.objectKey != exportKey(first, 2) {
		t.Fatalf("second attempt: %+v", j)
	}
	if ok, err := s.w.queue.Finish(ctx, first, 1, "late"); err != nil || ok {
		t.Fatalf("the first attempt finished a job it lost: %v %v", ok, err)
	}
	if _, err := s.owner.Exec(ctx, `UPDATE drift_exports SET expires_at = now() - interval '1 second' WHERE id = $1::uuid`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.w.once(ctx); err != nil {
		t.Fatal(err)
	}
	if j, err := s.repo.Get(ctx, s.f.tenant, id); err != nil || j.Status != "expired" || len(s.files.m) != 0 {
		t.Fatalf("expiry: %+v %v, files %d", j, err, len(s.files.m))
	}
}
