package main

// Task 38 (ADR-0028) on the real database (migration 0038), as the two real
// logins: fddp_ingestion (POSTGRES_SERVICE_*) and fddp_batch_upload
// (TEST_BATCH_POSTGRES_*). Skipped when no database is reachable.

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

func batchWorkerPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if os.Getenv("TEST_BATCH_POSTGRES_USER") == "" {
		t.Skip("skipping: TEST_BATCH_POSTGRES_USER not set")
	}
	c := dbConfigFromEnv()
	c.User, c.Password = os.Getenv("TEST_BATCH_POSTGRES_USER"), os.Getenv("TEST_BATCH_POSTGRES_PASSWORD")
	p, err := newPool(context.Background(), c)
	if err != nil {
		t.Fatalf("worker login: %v", err)
	}
	t.Cleanup(p.Close)
	return p
}

func batchOwnerPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	p, err := pgxpool.New(context.Background(), os.Getenv("TEST_POSTGRES_OWNER_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func exec(t *testing.T, p *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := p.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func TestBatchIT_JobLifecycle(t *testing.T) {
	app := requireTestPool(t)
	worker, owner := &pgxBatchFuncs{pool: batchWorkerPool(t)}, batchOwnerPool(t)
	repo := newPgxRepository(servicePool(t))
	a, b := seedTenant(t, app, predSchemaIT), seedTenant(t, app, predSchemaIT)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// jobs left by other suites must not be claimed here
	exec(t, owner, `UPDATE batch_upload_jobs SET status = 'failed', error_code = 'test_cleanup', finished_at = now() WHERE status IN ('pending', 'running')`)

	key := uploadPrefix + a.tenantID + "/" + uuid.NewString() + ".csv"
	in := newBatchJob{ModelID: a.modelID, ModelVersionID: a.versionID, ObjectKey: key, ETag: `"e"`, SizeBytes: 9}
	id, err := repo.CreateJob(ctx, a.tenantID, in, 1)
	if err != nil {
		t.Fatal(err)
	}
	in2 := in
	in2.ObjectKey = uploadPrefix + a.tenantID + "/" + uuid.NewString() + ".csv"
	if _, err := repo.CreateJob(ctx, a.tenantID, in2, 1); !errors.Is(err, errTooManyOpenJobs) {
		t.Fatalf("over the open-job limit: %v", err)
	}
	if _, err := repo.CreateJob(ctx, a.tenantID, in, 5); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the same file twice: %v", err)
	}
	if j, err := repo.JobByKey(ctx, a.tenantID, key); err != nil || j.ID != id || j.Status != "pending" || string(j.Errors) != "[]" {
		t.Fatalf("by key: %+v %v", j, err)
	}
	if _, err := repo.JobByID(ctx, b.tenantID, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another tenant reads the job: %v", err)
	}

	j, err := worker.Claim(ctx, time.Minute)
	if err != nil || j == nil || j.ID != id || j.TenantID != a.tenantID || j.Attempt != 1 || !j.Found || j.Schema.Status != "active" ||
		j.Schema.ModelID != a.modelID || len(j.Schema.FeatureSchema) == 0 || j.ETag != `"e"` {
		t.Fatalf("claim: %+v %v", j, err)
	}
	if again, err := worker.Claim(ctx, time.Minute); err != nil || again != nil {
		t.Fatalf("claimed twice: %+v %v", again, err)
	}
	row := int64(3)
	errs := make([]storedError, maxStoredErrors)
	for i := range errs {
		errs[i] = newStoredError(&row, fieldError{Field: "features.age", Message: "expected number"})
	}
	record := func(from, next, acc, rej int64, e []storedError, want bool) {
		t.Helper()
		if ok, err := worker.Record(ctx, j, from, next, acc, rej, e); err != nil || ok != want {
			t.Fatalf("record %d-%d: %v %v", from, next, ok, err)
		}
	}
	record(0, 0, 0, 0, nil, true)
	record(0, 10, 7, 3, errs[:15], true)
	record(0, 10, 7, 3, nil, false) // not twice
	record(10, 20, 0, 10, errs[:15], true)
	if _, err := worker.Record(ctx, j, 20, 30, 1, 1, nil); err == nil {
		t.Fatal("counts that do not add up were accepted")
	}

	// the worker falls silent: another attempt takes over where it stopped, the old one can do nothing
	exec(t, owner, `UPDATE batch_upload_jobs SET heartbeat_at = now() - interval '2 minutes' WHERE id = $1::uuid`, id)
	j2, err := worker.Claim(ctx, time.Minute)
	if err != nil || j2 == nil || j2.Attempt != 2 || j2.RowsDone != 20 {
		t.Fatalf("takeover: %+v %v", j2, err)
	}
	record(20, 21, 1, 0, nil, false)
	if ok, err := worker.Finish(ctx, j, "", nil); err != nil || ok {
		t.Fatalf("the old attempt finished the job: %v %v", ok, err)
	}
	if err := worker.Release(ctx, j2); err != nil {
		t.Fatal(err)
	}
	if early, err := worker.Claim(ctx, time.Minute); err != nil || early != nil {
		t.Fatalf("a released job was claimed at once: %+v %v", early, err)
	}
	exec(t, owner, `UPDATE batch_upload_jobs SET available_at = now() WHERE id = $1::uuid`, id)
	exec(t, owner, `UPDATE tenants SET status = 'suspended' WHERE id = $1::uuid`, a.tenantID)
	if s, err := worker.Claim(ctx, time.Minute); err != nil || s != nil {
		t.Fatalf("a suspended tenant's job was claimed: %+v %v", s, err)
	}
	exec(t, owner, `UPDATE tenants SET status = 'active' WHERE id = $1::uuid`, a.tenantID)
	j3, err := worker.Claim(ctx, time.Minute)
	if err != nil || j3 == nil {
		t.Fatalf("claim after release: %+v %v", j3, err)
	}
	if ok, err := worker.Finish(ctx, j3, "", nil); err != nil || !ok {
		t.Fatalf("finish: %v %v", ok, err)
	}
	got, err := repo.JobByID(ctx, a.tenantID, id)
	if err != nil || got.Status != "completed" || got.RowsAccepted != 7 || got.RowsRejected != 13 || got.FinishedAt == nil ||
		strings.Count(string(got.Errors), "features.age") != maxStoredErrors {
		t.Fatalf("finished: %+v %v", got, err)
	}

	// a job whose worker keeps disappearing is given up
	in2.ObjectKey = uploadPrefix + a.tenantID + "/" + uuid.NewString() + ".parquet"
	lost, err := repo.CreateJob(ctx, a.tenantID, in2, 5)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if c, err := worker.Claim(ctx, time.Minute); err != nil || c == nil || c.ID != lost {
			t.Fatalf("attempt %d: %+v %v", i+1, c, err)
		}
		exec(t, owner, `UPDATE batch_upload_jobs SET heartbeat_at = now() - interval '2 minutes' WHERE id = $1::uuid`, lost)
	}
	if c, err := worker.Claim(ctx, time.Minute); err != nil || c != nil {
		t.Fatalf("attempt 6: %+v %v", c, err)
	}
	if got, err := repo.JobByID(ctx, a.tenantID, lost); err != nil || got.Status != "failed" || got.ErrorCode == nil || *got.ErrorCode != "worker_lost" {
		t.Fatalf("lost: %+v %v", got, err)
	}
}

func TestBatchIT_LoginsCanDoNothingElse(t *testing.T) {
	app := requireTestPool(t)
	worker, svc := batchWorkerPool(t), servicePool(t)
	a := seedTenant(t, app, predSchemaIT)
	ctx := context.Background()
	for _, sql := range []string{`SELECT count(*) FROM batch_upload_jobs`, `SELECT count(*) FROM tenants`, `SELECT count(*) FROM model_versions`,
		`UPDATE batch_upload_jobs SET status = 'completed'`} {
		if _, err := worker.Exec(ctx, sql); err == nil {
			t.Errorf("the worker login ran: %s", sql)
		}
	}
	if _, err := svc.Exec(ctx, `SELECT * FROM batch_upload_claim(60)`); err == nil {
		t.Error("the API login claimed a job")
	}
	for _, sql := range []string{`UPDATE batch_upload_jobs SET rows_accepted = 1`, `DELETE FROM batch_upload_jobs`,
		`INSERT INTO batch_upload_jobs (tenant_id, model_id, model_version_id, object_key, etag, size_bytes, status)
			VALUES ('` + a.tenantID + `', '` + a.modelID + `', '` + a.versionID + `', 'k', 'e', 1, 'pending')`} {
		err := withTenantTxMode(ctx, svc, a.tenantID, pgx.ReadWrite, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, sql)
			return err
		})
		if err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("the API login ran %q: %v", sql, err)
		}
	}
}

func hashForTest(key string) string { return authmiddleware.HashKey(key) }
