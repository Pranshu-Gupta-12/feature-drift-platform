package main

// Task 28 (ADR-0018): the drift endpoint's reprocess_job_id. The job must
// belong to the path's version and tenant (404 otherwise); its rows are read
// through drift_metrics_reprocess_reader_v (timeseries/0008); window and the
// concept-drift metrics cannot be combined with it.

import (
	"context"
	"net/http"
	"testing"
	"time"
)

const jobA = "b2b2b2b2-b2b2-4b2b-8b2b-b2b2b2b2b2b2"

func TestParseDriftQuery_ReprocessJob(t *testing.T) {
	q, errs := parseDriftQuery("reprocess_job_id=" + jobA + "&resolution=1d&metric_type=psi")
	if errs != nil || q.ReprocessJob != jobA || q.Resolution != "1d" {
		t.Fatalf("valid: %+v %v", q, errs)
	}
	for bad, field := range map[string]string{
		"reprocess_job_id=x": paramReprocessJob,
		"reprocess_job_id=" + jobA + "&reprocess_job_id=" + jobA:      paramReprocessJob,
		"reprocess_job_id=" + jobA + "&window=24h":                    paramWindow,
		"reprocess_job_id=" + jobA + "&resolution=1d&metric_type=auc": paramMetricType,
		"reprocess_job_id=" + jobA + "&metric_type=accuracy":          paramMetricType,
	} {
		_, errs := parseDriftQuery(bad)
		if len(errs) == 0 || errs[0].Field != field {
			t.Fatalf("%q: %v", bad, errs)
		}
	}
}

func TestDrift_ReprocessJobRoutesToItsResults(t *testing.T) {
	h := newHarness(t, oidcPrincipal("viewer"))
	h.versions.jobs = map[string]bool{jobA: true}
	w := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	h.metrics.rows = []metricRow{{ModelVersionID: versionA, FeatureName: "age", MetricType: "psi", ComputedBy: "batch",
		WindowStart: w, WindowEnd: w.Add(24 * time.Hour), Value: 0.2, SampleCount: 900}}
	code, _, body := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA)+"?reprocess_job_id="+jobA+"&resolution=1d", nil)
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if len(h.metrics.calls) != 1 || h.metrics.calls[0].resolution != "reprocess:"+jobA+":1d" || h.metrics.calls[0].tenantID != tenantA {
		t.Fatalf("calls = %+v", h.metrics.calls)
	}
	if s := decodeSeries(t, body); len(s) != 1 || s[0]["computed_by"] != "batch" {
		t.Fatalf("series = %s", body)
	}
	// another version's or tenant's job: 404, no metrics read
	h.metrics.calls = nil
	other := "c3c3c3c3-c3c3-4c3c-8c3c-c3c3c3c3c3c3"
	if code, _, _ := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA)+"?reprocess_job_id="+other, nil); code != 404 ||
		len(h.metrics.calls) != 0 {
		t.Fatalf("unknown job: %d %+v", code, h.metrics.calls)
	}
	// window with a job: 400 before any domain call
	before := h.domainCalls()
	if code, _, _ := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA)+"?reprocess_job_id="+jobA+"&window=1d", nil); code != 400 ||
		h.domainCalls() != before {
		t.Fatalf("window with job: %d", code)
	}
}

// Reprocess rows on the real TimescaleDB: only through the view, only the
// verified tenant's, filtered by job and resolution.
func TestIntegration_ReprocessThroughTheView(t *testing.T) {
	reader := readerPool(t)
	owner := writerPool(t)
	ctx := context.Background()
	var hasView bool
	if err := owner.QueryRow(ctx, `SELECT to_regclass('public.drift_metrics_reprocess_reader_v') IS NOT NULL`).Scan(&hasView); err != nil || !hasView {
		t.Skip("skipping: timeseries/0008 not applied")
	}
	tenant, other, version, job, otherJob, baseline := newUUID(t), newUUID(t), newUUID(t), newUUID(t), newUUID(t), newUUID(t)
	day := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	for _, r := range []struct{ tenant, job, res string }{{tenant, job, "1d"}, {tenant, job, "1h"}, {other, otherJob, "1d"}} {
		length := map[string]time.Duration{"1h": time.Hour, "1d": 24 * time.Hour}[r.res]
		if _, err := owner.Exec(ctx, `INSERT INTO drift_metrics_reprocess (job_id, tenant_id, model_version_id, baseline_id,
			feature_name, metric_type, resolution, window_start, window_end, value, sample_count)
			VALUES ($1, $2, $3, $4, 'age', 'psi', $5, $6, $7, 0.4, 100)`, r.job, r.tenant, version, baseline, r.res, day, day.Add(length)); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = owner.Exec(context.Background(), `DELETE FROM drift_metrics_reprocess WHERE model_version_id = $1`, version)
	})
	repo := &pgxMetricsRepository{pool: reader}
	rows, err := repo.QueryReprocess(ctx, tenant, version, job, "1d", nil, nil, 10)
	if err != nil || len(rows) != 1 || rows[0].ComputedBy != "batch" || rows[0].WindowEnd.Sub(rows[0].WindowStart) != 24*time.Hour {
		t.Fatalf("1d: %+v %v", rows, err)
	}
	if rows, err := repo.QueryReprocess(ctx, tenant, version, otherJob, "1d", nil, nil, 10); err != nil || len(rows) != 0 {
		t.Fatalf("another tenant's job: %+v %v", rows, err)
	}
	if _, err := reader.Exec(ctx, `SELECT 1 FROM drift_metrics_reprocess LIMIT 1`); pgCode(err) != "42501" {
		t.Fatalf("direct read of drift_metrics_reprocess: %v", err)
	}
}
