-- timeseries/0008_reprocess_metrics.sql
--
-- Task 28 (ADR-0018; owner decisions F1, F2, F4, F8, 2026-12-19): the
-- results of reprocess jobs, kept apart from the live series.
--
-- 1. drift_metrics_reprocess: the live drift_metrics / rollup columns plus
--    job_id and baseline_id; 5-min, hourly and daily rows of data-drift
--    metrics (psi, ks, chi_squared, js_divergence). The live tables are not
--    touched by a reprocess.
-- 2. The backfill pool's login, fddp_metrics_backfill (no table privilege),
--    writes one job-day at a time through metrics_reprocess_replace_day
--    (tenant-checked against app.tenant_id like timeseries/0004; exact: the
--    job's rows of that day are replaced) and deletes expired jobs' rows
--    through metrics_reprocess_purge.
-- 3. The reader (query service) reads them only through
--    drift_metrics_reprocess_reader_v, which admits the transaction's
--    verified tenant (fddp_auth, timeseries/0005, Task 25).
--
-- Additive: one new table; no existing table, policy or grant changes.
-- Requires timeseries/0006.
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

DO $$
DECLARE
    r pg_roles%ROWTYPE;
BEGIN
    IF to_regclass('public.drift_metrics_rollups') IS NULL
       OR NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'fddp_metrics_batch') THEN
        RAISE EXCEPTION 'drift_metrics_rollups or fddp_metrics_batch is missing; apply timeseries/0006 first';
    END IF;
    SELECT * INTO r FROM pg_roles WHERE rolname = 'fddp_metrics_backfill';
    IF NOT FOUND THEN
        CREATE ROLE fddp_metrics_backfill LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    ELSE
        IF r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
            RAISE EXCEPTION 'fddp_metrics_backfill exists with an unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION); refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
            RAISE EXCEPTION 'fddp_metrics_backfill is a member of another role; refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relowner = r.oid) THEN
            RAISE EXCEPTION 'fddp_metrics_backfill owns a table; refusing to use it';
        END IF;
        IF NOT r.rolcanlogin THEN
            ALTER ROLE fddp_metrics_backfill LOGIN;
        END IF;
    END IF;
END
$$;

CREATE TABLE public.drift_metrics_reprocess (
    job_id            UUID             NOT NULL,
    tenant_id         UUID             NOT NULL,
    model_version_id  UUID             NOT NULL,
    baseline_id       UUID             NOT NULL,
    feature_name      TEXT             NOT NULL,
    metric_type       TEXT             NOT NULL,
    resolution        TEXT             NOT NULL,
    window_start      TIMESTAMPTZ      NOT NULL,
    window_end        TIMESTAMPTZ      NOT NULL,
    value             DOUBLE PRECISION NOT NULL,
    sample_count      BIGINT           NOT NULL,

    CONSTRAINT drift_metrics_reprocess_feature_name_nonempty CHECK (feature_name <> ''),
    CONSTRAINT drift_metrics_reprocess_metric_type CHECK (metric_type IN ('psi', 'ks', 'chi_squared', 'js_divergence')),
    CONSTRAINT drift_metrics_reprocess_resolution CHECK (resolution IN ('5m', '1h', '1d')),
    CONSTRAINT drift_metrics_reprocess_window_length CHECK (
        (resolution = '5m' AND window_end = window_start + interval '5 minutes')
        OR (resolution = '1h' AND window_end = window_start + interval '1 hour')
        OR (resolution = '1d' AND window_end = window_start + interval '1 day')
    ),
    CONSTRAINT drift_metrics_reprocess_value_finite CHECK (
        value <> 'NaN'::double precision
        AND value <> 'Infinity'::double precision
        AND value <> '-Infinity'::double precision
    ),
    CONSTRAINT drift_metrics_reprocess_sample_count_nonnegative CHECK (sample_count >= 0),
    CONSTRAINT drift_metrics_reprocess_window_key UNIQUE (
        job_id, feature_name, metric_type, resolution, window_start
    )
);
SELECT create_hypertable('public.drift_metrics_reprocess', 'window_start',
                         chunk_time_interval => interval '30 days', if_not_exists => TRUE);
CREATE INDEX drift_metrics_reprocess_read ON public.drift_metrics_reprocess
    (tenant_id, job_id, resolution, feature_name, metric_type, window_start);
ALTER TABLE public.drift_metrics_reprocess ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON public.drift_metrics_reprocess
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
REVOKE ALL ON public.drift_metrics_reprocess FROM PUBLIC;

-- Replaces one job's rows of one UTC day (exact: a recomputed day leaves no
-- stale window). Every row must lie inside the day; a job's rows always
-- carry the same tenant, version and baseline.
CREATE FUNCTION public.metrics_reprocess_replace_day(p_tenant uuid, p_job uuid, p_version uuid, p_baseline uuid,
                                                     p_day timestamptz, p_features text[], p_metrics text[],
                                                     p_resolutions text[], p_starts timestamptz[],
                                                     p_values double precision[], p_counts bigint[])
RETURNS integer
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    n integer;
    i integer;
    step interval;
BEGIN
    PERFORM public.metrics_check_tenant(p_tenant);
    IF p_job IS NULL OR p_version IS NULL OR p_baseline IS NULL OR p_day IS NULL
       OR p_day <> date_trunc('day', p_day, 'UTC') THEN
        RAISE EXCEPTION 'metrics_reprocess_replace_day: job, version, baseline and a UTC-midnight day are required'
            USING ERRCODE = '22023';
    END IF;
    IF EXISTS (SELECT 1 FROM public.drift_metrics_reprocess
                WHERE job_id = p_job
                  AND (tenant_id <> p_tenant OR model_version_id <> p_version OR baseline_id <> p_baseline)) THEN
        RAISE EXCEPTION 'metrics_reprocess_replace_day: the job''s rows belong to another tenant, version or baseline'
            USING ERRCODE = '42501';
    END IF;
    n := coalesce(cardinality(p_features), 0);
    IF n <> coalesce(cardinality(p_metrics), 0) OR n <> coalesce(cardinality(p_resolutions), 0)
       OR n <> coalesce(cardinality(p_starts), 0) OR n <> coalesce(cardinality(p_values), 0)
       OR n <> coalesce(cardinality(p_counts), 0) THEN
        RAISE EXCEPTION 'metrics_reprocess_replace_day: the arrays differ in length' USING ERRCODE = '22023';
    END IF;
    IF n > 200000 THEN
        RAISE EXCEPTION 'metrics_reprocess_replace_day: at most 200000 rows per day' USING ERRCODE = '22023';
    END IF;
    FOR i IN 1 .. n LOOP
        step := CASE p_resolutions[i] WHEN '5m' THEN interval '5 minutes' WHEN '1h' THEN interval '1 hour'
                                      WHEN '1d' THEN interval '1 day' END;
        IF step IS NULL THEN
            RAISE EXCEPTION 'metrics_reprocess_replace_day: resolution must be 5m, 1h or 1d' USING ERRCODE = '22023';
        END IF;
        IF p_starts[i] IS NULL OR p_starts[i] < p_day OR p_starts[i] + step > p_day + interval '1 day' THEN
            RAISE EXCEPTION 'metrics_reprocess_replace_day: every window must lie inside the day' USING ERRCODE = '22023';
        END IF;
        IF p_values[i] IS NULL OR p_values[i] <> p_values[i] OR p_values[i] IN ('Infinity'::float8, '-Infinity'::float8) THEN
            RAISE EXCEPTION 'metrics_reprocess_replace_day: values must be finite' USING ERRCODE = '22023';
        END IF;
        IF p_counts[i] IS NULL OR p_counts[i] < 0 THEN
            RAISE EXCEPTION 'metrics_reprocess_replace_day: counts must be non-negative' USING ERRCODE = '22023';
        END IF;
    END LOOP;

    DELETE FROM public.drift_metrics_reprocess
     WHERE job_id = p_job AND window_start >= p_day AND window_start < p_day + interval '1 day';
    INSERT INTO public.drift_metrics_reprocess
        (job_id, tenant_id, model_version_id, baseline_id, feature_name, metric_type, resolution,
         window_start, window_end, value, sample_count)
    SELECT p_job, p_tenant, p_version, p_baseline, m.feature, m.metric, m.res, m.ws,
           m.ws + CASE m.res WHEN '5m' THEN interval '5 minutes' WHEN '1h' THEN interval '1 hour' ELSE interval '1 day' END,
           m.value, m.cnt
      FROM unnest(p_features, p_metrics, p_resolutions, p_starts, p_values, p_counts)
           AS m(feature, metric, res, ws, value, cnt);
    RETURN n;
END
$$;

-- Deletes the rows of expired jobs (all tenants; the OLTP side decides
-- which jobs have expired).
CREATE FUNCTION public.metrics_reprocess_purge(p_jobs uuid[])
RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    n bigint;
BEGIN
    IF coalesce(cardinality(p_jobs), 0) > 1000 THEN
        RAISE EXCEPTION 'metrics_reprocess_purge: at most 1000 jobs' USING ERRCODE = '22023';
    END IF;
    DELETE FROM public.drift_metrics_reprocess WHERE job_id = ANY (p_jobs);
    GET DIAGNOSTICS n = ROW_COUNT;
    RETURN n;
END
$$;

REVOKE ALL ON FUNCTION
    public.metrics_reprocess_replace_day(uuid, uuid, uuid, uuid, timestamptz, text[], text[], text[], timestamptz[],
                                         double precision[], bigint[]),
    public.metrics_reprocess_purge(uuid[]) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION
    public.metrics_reprocess_replace_day(uuid, uuid, uuid, uuid, timestamptz, text[], text[], text[], timestamptz[],
                                         double precision[], bigint[]),
    public.metrics_reprocess_purge(uuid[]) TO fddp_metrics_backfill;

-- ---- The reader: only through the view (Task 25 pattern) ----
CREATE VIEW public.drift_metrics_reprocess_reader_v WITH (security_barrier = true) AS
    SELECT * FROM public.drift_metrics_reprocess
     WHERE tenant_id = (SELECT fddp_auth.current_tenant());
REVOKE ALL ON public.drift_metrics_reprocess_reader_v FROM PUBLIC;
GRANT SELECT ON public.drift_metrics_reprocess_reader_v TO fddp_metrics_reader;

COMMIT;
