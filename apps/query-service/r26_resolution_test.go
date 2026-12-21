package main

// Task 26 (ADR-0016): the drift endpoint's resolution parameter. 5m (the
// default) reads the 5-minute series as before; 1h and 1d read the batch
// rollups (timeseries/0006) through drift_metrics_rollups_reader_v.

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestParseDriftQuery_Resolution(t *testing.T) {
	q, errs := parseDriftQuery("")
	if errs != nil || q.Resolution != "5m" {
		t.Fatalf("default: %+v %v", q, errs)
	}
	for _, r := range []string{"5m", "1h", "1d"} {
		if q, errs := parseDriftQuery("resolution=" + r); errs != nil || q.Resolution != r {
			t.Fatalf("%s: %+v %v", r, q, errs)
		}
	}
	for _, bad := range []string{"resolution=", "resolution=1m", "resolution=1H", "resolution=60m",
		"resolution=1h&resolution=1h", "resolution=1h&resolution=1d"} {
		_, errs := parseDriftQuery(bad)
		if len(errs) != 1 || errs[0].Field != paramResolution || errs[0].Message != msgInvalidResolution {
			t.Fatalf("%q: %v", bad, errs)
		}
	}
	// A bad resolution joins the other errors in a fixed order (window first).
	_, errs = parseDriftQuery("window=0h&resolution=2d")
	if len(errs) != 2 || errs[0].Field != paramWindow || errs[1].Field != paramResolution {
		t.Fatalf("order: %v", errs)
	}
}

func TestDrift_ResolutionRoutesToRollups(t *testing.T) {
	h := newHarness(t, oidcPrincipal("viewer"))
	w := fixedNow.Add(-3 * time.Hour).Truncate(time.Hour)
	h.metrics.rows = []metricRow{{ModelVersionID: versionA, FeatureName: "age", MetricType: "psi", ComputedBy: "batch",
		WindowStart: w, WindowEnd: w.Add(time.Hour), Value: 0.12, SampleCount: 600}}
	code, _, body := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA)+"?resolution=1h&window=7d", nil)
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if len(h.metrics.calls) != 1 || h.metrics.calls[0].resolution != "1h" || h.metrics.calls[0].tenantID != tenantA ||
		h.metrics.calls[0].to.Sub(h.metrics.calls[0].from) != 7*24*time.Hour {
		t.Fatalf("calls = %+v", h.metrics.calls)
	}
	s := decodeSeries(t, body)
	if len(s) != 1 || s[0]["computed_by"] != "batch" || len(s[0]["points"].([]any)) != 1 {
		t.Fatalf("series = %s", body)
	}
	// The default still reads the 5-minute series.
	h.metrics.calls = nil
	if code, _, _ := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA), nil); code != 200 ||
		len(h.metrics.calls) != 1 || h.metrics.calls[0].resolution != "" {
		t.Fatalf("default: %d %+v", code, h.metrics.calls)
	}
	// An invalid resolution never reaches a repository.
	h.metrics.calls = nil
	if code, _, _ := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA)+"?resolution=1w", nil); code != 400 ||
		len(h.metrics.calls) != 0 {
		t.Fatalf("invalid: %d %+v", code, h.metrics.calls)
	}
}

// Rollups on the real TimescaleDB: the reader sees them only through the
// view, for the verified tenant, filtered by resolution and time range.
func TestIntegration_RollupsThroughTheView(t *testing.T) {
	reader := readerPool(t)
	owner := writerPool(t)
	ctx := context.Background()
	var hasView bool
	if err := owner.QueryRow(ctx, `SELECT to_regclass('public.drift_metrics_rollups_reader_v') IS NOT NULL`).Scan(&hasView); err != nil || !hasView {
		t.Skip("skipping: timeseries/0006 not applied")
	}
	tenant, other, version := newUUID(t), newUUID(t), newUUID(t)
	start := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Hour)
	for _, tn := range []string{tenant, other} {
		for _, r := range []struct {
			res    string
			length time.Duration
		}{{"1h", time.Hour}, {"1d", 24 * time.Hour}} {
			if _, err := owner.Exec(ctx, `INSERT INTO drift_metrics_rollups (tenant_id, model_version_id, feature_name, metric_type,
				resolution, window_start, window_end, value, sample_count) VALUES ($1, $2, 'age', 'psi', $3, $4, $5, 0.3, 100)`,
				tn, version, r.res, start, start.Add(r.length)); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Cleanup(func() {
		_, _ = owner.Exec(context.Background(), `DELETE FROM drift_metrics_rollups WHERE model_version_id = $1`, version)
	})
	repo := &pgxMetricsRepository{pool: reader}
	rows, err := repo.QueryRollups(ctx, tenant, version, "1h", start.Add(-time.Hour), start.Add(time.Hour), nil, nil, 10)
	if err != nil || len(rows) != 1 || rows[0].ComputedBy != "batch" || rows[0].WindowEnd.Sub(rows[0].WindowStart) != time.Hour {
		t.Fatalf("1h: %+v %v", rows, err)
	}
	rows, err = repo.QueryRollups(ctx, tenant, version, "1d", start.Add(-time.Hour), start.Add(time.Hour), nil, nil, 10)
	if err != nil || len(rows) != 1 || rows[0].WindowEnd.Sub(rows[0].WindowStart) != 24*time.Hour {
		t.Fatalf("1d: %+v %v", rows, err)
	}
	// The reader has no privilege on the rollup table itself.
	if _, err := reader.Exec(ctx, `SELECT 1 FROM drift_metrics_rollups LIMIT 1`); pgCode(err) != "42501" {
		t.Fatalf("direct read of drift_metrics_rollups: %v", err)
	}
}
