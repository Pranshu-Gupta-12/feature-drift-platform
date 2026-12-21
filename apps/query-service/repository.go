package main

import (
	"context"
	"time"
)

// Domain repositories. tenantID is always authmiddleware.Principal.TenantID
// (already UUID-validated); no other source is ever passed.

// VersionRepository reads the OLTP model registry (fddp_query, READ ONLY,
// under RLS).
type VersionRepository interface {
	// VersionExists reports whether versionID is visible to the tenant
	// AND belongs to modelID. Another tenant's version, a nonexistent one
	// and one under a different model are indistinguishable (false).
	VersionExists(ctx context.Context, tenantID, modelID, versionID string) (bool, error)
	// JobExists (Task 28) reports whether jobID is a reprocess job of
	// versionID visible to the tenant (reprocess_jobs, migration 0029).
	JobExists(ctx context.Context, tenantID, versionID, jobID string) (bool, error)
}

// MetricsRepository reads drift_metrics (fddp_metrics_reader, READ ONLY,
// under RLS).
type MetricsRepository interface {
	// QueryMetrics returns at most limit rows with from <= window_start <
	// to, ordered by feature_name, metric_type, computed_by (bytewise,
	// COLLATE "C") and window_start.
	QueryMetrics(ctx context.Context, tenantID, versionID string, from, to time.Time, features, metrics []string, limit int) ([]metricRow, error)
	// QueryRollups is QueryMetrics over the batch rollups of one resolution
	// (1h or 1d; Task 26, ADR-0016). Every row has computed_by "batch".
	QueryRollups(ctx context.Context, tenantID, versionID, resolution string, from, to time.Time, features, metrics []string, limit int) ([]metricRow, error)
	// QueryReprocess (Task 28, ADR-0018) returns one reprocess job's rows of
	// one resolution through drift_metrics_reprocess_reader_v, with the same
	// filters, order and limit; every row has computed_by "batch".
	QueryReprocess(ctx context.Context, tenantID, versionID, jobID, resolution string, features, metrics []string, limit int) ([]metricRow, error)
}

// metricRow is one drift_metrics row (timeseries/0001 columns, Task 16).
type metricRow struct {
	ModelVersionID string
	FeatureName    string
	MetricType     string
	ComputedBy     string
	WindowStart    time.Time
	WindowEnd      time.Time
	Value          float64
	SampleCount    int64
}

// Response shapes (openapi.yaml DriftTimeSeries). computed_by is a
// series attribute; points never repeat it.
type driftPoint struct {
	WindowStart string  `json:"window_start"`
	WindowEnd   string  `json:"window_end"`
	Value       float64 `json:"value"`
	SampleCount int64   `json:"sample_count"`
}

type driftSeries struct {
	ModelVersionID string       `json:"model_version_id"`
	FeatureName    string       `json:"feature_name"`
	MetricType     string       `json:"metric_type"`
	ComputedBy     string       `json:"computed_by"`
	Points         []driftPoint `json:"points"`
}

// buildSeries groups consecutive rows with the same (feature_name,
// metric_type, computed_by) into one series, preserving the repository
// order. Stream and batch rows are never merged and nothing is
// reconciled.
func buildSeries(rows []metricRow) []driftSeries {
	out := []driftSeries{}
	for _, r := range rows {
		n := len(out)
		if n == 0 || out[n-1].FeatureName != r.FeatureName || out[n-1].MetricType != r.MetricType || out[n-1].ComputedBy != r.ComputedBy {
			out = append(out, driftSeries{
				ModelVersionID: r.ModelVersionID, FeatureName: r.FeatureName,
				MetricType: r.MetricType, ComputedBy: r.ComputedBy, Points: []driftPoint{},
			})
			n++
		}
		out[n-1].Points = append(out[n-1].Points, driftPoint{
			WindowStart: r.WindowStart.UTC().Format(time.RFC3339Nano),
			WindowEnd:   r.WindowEnd.UTC().Format(time.RFC3339Nano),
			Value:       r.Value,
			SampleCount: r.SampleCount,
		})
	}
	return out
}
