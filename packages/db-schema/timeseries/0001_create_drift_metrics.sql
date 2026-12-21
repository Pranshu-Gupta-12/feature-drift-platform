-- timeseries/0001_create_drift_metrics.sql
--
-- TimescaleDB (database `fddp_metrics`) — drift metric time series.
-- Separate from the OLTP migration sequence in ../migrations/ (0001–0015),
-- which this file neither extends nor depends on.
--
-- EDD §15.3 (conceptual):
--   drift_metrics(tenant_id, model_version_id, feature_name, metric_type,
--                 window_start, window_end, value, sample_count,
--                 computed_by[stream|batch])
--
-- This migration is deliberately plain PostgreSQL (no TimescaleDB
-- functions), so the table, its constraints, the runtime role and RLS can
-- be exercised on a plain PostgreSQL server. 0002 converts the table into
-- a hypertable and is the only step that requires TimescaleDB.
--
-- Columns are exactly the §15.3 set. In particular there is no
-- baseline_id, no p-value column and no extra metric column.

CREATE TABLE IF NOT EXISTS drift_metrics (
    tenant_id         UUID             NOT NULL,
    model_version_id  UUID             NOT NULL,
    feature_name      TEXT             NOT NULL,
    metric_type       TEXT             NOT NULL,
    window_start      TIMESTAMPTZ      NOT NULL,
    window_end        TIMESTAMPTZ      NOT NULL,
    value             DOUBLE PRECISION NOT NULL,
    sample_count      BIGINT           NOT NULL,
    computed_by       TEXT             NOT NULL,

    CONSTRAINT drift_metrics_feature_name_nonempty CHECK (feature_name <> ''),
    -- metric_type is free text (not an enum), matching the deliberately
    -- open metric_type in events/v1/alert_triggered_event.proto. The
    -- stream worker (Task 16) writes only psi, ks, chi_squared and
    -- js_divergence.
    CONSTRAINT drift_metrics_metric_type_nonempty CHECK (metric_type <> ''),
    CONSTRAINT drift_metrics_window_order CHECK (window_end > window_start),
    -- In PostgreSQL 'NaN' = 'NaN' is TRUE, so finiteness is checked
    -- explicitly against the three non-finite float8 values.
    CONSTRAINT drift_metrics_value_finite CHECK (
        value <> 'NaN'::double precision
        AND value <> 'Infinity'::double precision
        AND value <> '-Infinity'::double precision
    ),
    CONSTRAINT drift_metrics_sample_count_nonnegative CHECK (sample_count >= 0),
    CONSTRAINT drift_metrics_computed_by CHECK (computed_by IN ('stream', 'batch')),

    -- Idempotent upsert identity (EDD §18: "upsert-by-window-key"). It
    -- includes the time column window_start, which TimescaleDB requires
    -- of every unique index on a hypertable. Tenant-leading, so it also
    -- serves the tenant/version/feature/metric/time read pattern.
    CONSTRAINT drift_metrics_window_key UNIQUE (
        tenant_id, model_version_id, feature_name, metric_type, window_start, computed_by
    )
);

-- --- Runtime role (mirrors fddp_app in ../migrations/0013_enable_rls.sql) ---
--
-- The stream worker connects as fddp_metrics_app, never as the migration
-- owner (a table owner bypasses RLS, exactly as documented in 0013). The
-- role is created without a password; set one per environment, e.g.
--   ALTER ROLE fddp_metrics_app PASSWORD '...';

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'fddp_metrics_app') THEN
        CREATE ROLE fddp_metrics_app LOGIN;
    END IF;
END
$$;

-- No DELETE: the stream path only inserts and upserts.
GRANT SELECT, INSERT, UPDATE ON drift_metrics TO fddp_metrics_app;

-- --- Tenant isolation (EDD §23, same policy shape as 0013) ---
--
-- FAIL-CLOSED: with no app.tenant_id set, NULLIF(...) is NULL, the
-- comparison is never true, and the runtime role sees and writes nothing.
-- Every writer transaction must run
--   SET LOCAL app.tenant_id = '<tenant uuid>';
-- first; WITH CHECK then rejects any row for a different tenant.

ALTER TABLE drift_metrics ENABLE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS tenant_isolation ON drift_metrics;
CREATE POLICY tenant_isolation ON drift_metrics
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
