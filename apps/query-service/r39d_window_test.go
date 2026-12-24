package main

// Task 39D (ADR-0032): daily results up to 90 days back.

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestR39D_DailyWindow(t *testing.T) {
	for n := 1; n <= 90; n++ {
		w := strconv.Itoa(n) + "d"
		q, errs := parseDriftQuery("resolution=1d&window=" + w)
		if errs != nil || q.Window != time.Duration(n)*24*time.Hour {
			t.Fatalf("%s at 1d: %v %v", w, q.Window, errs)
		}
		for _, r := range []string{"", "&resolution=5m", "&resolution=1h"} {
			if _, errs := parseDriftQuery("window=" + w + r); (errs == nil) != (n <= 7) {
				t.Fatalf("%s%s: %v", w, r, errs)
			}
		}
	}
	for _, bad := range []string{"0d", "91d", "99d", "100d", "08d", "169h", "2160h", "90D", "%2B9d", "9d9d", ""} {
		if _, errs := parseDriftQuery("resolution=1d&window=" + bad); len(errs) != 1 || errs[0].Field != paramWindow || errs[0].Message != msgInvalidWindow {
			t.Errorf("%q: %v", bad, errs)
		}
	}
	if _, errs := parseDriftQuery("resolution=1d&resolution=1d&window=30d"); len(errs) != 2 {
		t.Errorf("two resolutions: %v", errs)
	}
	if q, errs := parseDriftQuery("resolution=1d"); errs != nil || q.Window != defaultWindow {
		t.Errorf("default: %v %v", q.Window, errs)
	}
}

func TestR39D_WindowReachesTheRollups(t *testing.T) {
	h := newHarness(t, oidcPrincipal("viewer"))
	code, _, body := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA)+"?resolution=1d&window=90d&metric_type=accuracy", nil)
	if code != 200 || len(h.metrics.calls) != 1 {
		t.Fatalf("%d %s, %d calls", code, body, len(h.metrics.calls))
	}
	if c := h.metrics.calls[0]; !c.from.Equal(fixedNow.Add(-90*24*time.Hour)) || !c.to.Equal(fixedNow) {
		t.Fatalf("range %v to %v", c.from, c.to)
	}
	if code, _, _ := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA)+"?window=90d", nil); code != 400 || len(h.metrics.calls) != 1 {
		t.Fatalf("90 days of 5-minute results: %d", code)
	}
}

func TestIntegration_R39D_NinetyDaysOfAccuracy(t *testing.T) {
	reader, owner := readerPool(t), writerPool(t)
	ctx := context.Background()
	tenant, version := newUUID(t), newUUID(t)
	now := time.Now().UTC()
	today := now.Truncate(24 * time.Hour)
	if _, err := owner.Exec(ctx, `INSERT INTO drift_metrics_rollups (tenant_id, model_version_id, feature_name, metric_type,
		resolution, window_start, window_end, value, sample_count)
		SELECT $1::uuid, $2::uuid, 'is_fraud', 'accuracy', '1d', d, d + interval '1 day', 0.9, 50
		  FROM generate_series($3::timestamptz - interval '120 days', $3::timestamptz, interval '1 day') d`, tenant, version, today); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = owner.Exec(context.Background(), `DELETE FROM drift_metrics_rollups WHERE model_version_id = $1::uuid`, version)
	})
	rows, err := (&pgxMetricsRepository{pool: reader}).QueryRollups(ctx, tenant, version, "1d", now.Add(-90*24*time.Hour), now, nil, []string{"accuracy"}, 1000)
	if err != nil || len(rows) != 90 || !rows[89].WindowStart.Equal(today) {
		t.Fatalf("%d rows, want 90 ending today (%v)", len(rows), err)
	}
}
