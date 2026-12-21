-- timeseries/0006_batch_rollups.sql
--
-- Task 26 (ADR-0016; EDD Phase 4, owner decisions B2-B4 and B8,
-- 2026-12-15): the metrics side of the nightly batch worker.
--
-- 1. The batch worker's login, fddp_metrics_batch: no table or chunk
--    privilege; it writes only through SECURITY DEFINER functions (the
--    timeseries/0004 pattern, tenant checked against app.tenant_id;
--    workers are not cut over to tenant assertions, ADR-0015).
-- 2. Batch rows of drift_metrics (computed_by = 'batch'): the authoritative
--    recompute of each 5-min window from the archive (EDD §14), beside the
--    stream's rows (computed_by is part of the window key).
-- 3. drift_metrics_rollups: exact hourly and daily windows ('1h', '1d'),
--    computed from the archive against the baseline (not averages of 5-min
--    values). Same columns as drift_metrics plus resolution; RLS as
--    drift_metrics.
-- 4. The purge (EDD §27.3): 5-min rows older than N days, hourly rows older
--    than M days; daily rows are kept. N >= 7 and M >= 30 are enforced, so
--    a holder of the batch password cannot erase recent metrics.
-- 5. The reader (query service) reads rollups only through
--    drift_metrics_rollups_reader_v, which admits the transaction's verified
--    tenant (fddp_auth, timeseries/0005, Task 25).
--
-- Roles are created without a password and checked fail-closed. Additive
-- for every existing role.
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

DO $$
DECLARE
    r pg_roles%ROWTYPE;
BEGIN
    SELECT * INTO r FROM pg_roles WHERE rolname = 'fddp_metrics_batch';
    IF NOT FOUND THEN
        CREATE ROLE fddp_metrics_batch LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    ELSE
        IF r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
            RAISE EXCEPTION 'fddp_metrics_batch exists with an unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION); refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
            RAISE EXCEPTION 'fddp_metrics_batch is a member of another role; refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relowner = r.oid) THEN
            RAISE EXCEPTION 'fddp_metrics_batch owns a table; refusing to use it';
        END IF;
        IF NOT r.rolcanlogin THEN
            ALTER ROLE fddp_metrics_batch LOGIN;
        END IF;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_proc WHERE proname = 'metrics_check_tenant'
                    AND pronamespace = 'public'::regnamespace) THEN
        RAISE EXCEPTION 'metrics_check_tenant is missing (timeseries/0004 first)';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'fddp_auth') THEN
        RAISE EXCEPTION 'schema fddp_auth is missing (timeseries/0005 first)';
    END IF;
END
$$;

-- ---- Rollups ----
CREATE TABLE public.drift_metrics_rollups (
    tenant_id         UUID             NOT NULL,
    model_version_id  UUID             NOT NULL,
    feature_name      TEXT             NOT NULL,
    metric_type       TEXT             NOT NULL,
    resolution        TEXT             NOT NULL,
    window_start      TIMESTAMPTZ      NOT NULL,
    window_end        TIMESTAMPTZ      NOT NULL,
    value             DOUBLE PRECISION NOT NULL,
    sample_count      BIGINT           NOT NULL,

    CONSTRAINT drift_metrics_rollups_feature_name_nonempty CHECK (feature_name <> ''),
    CONSTRAINT drift_metrics_rollups_metric_type_nonempty CHECK (metric_type <> ''),
    CONSTRAINT drift_metrics_rollups_resolution CHECK (resolution IN ('1h', '1d')),
    CONSTRAINT drift_metrics_rollups_window_length CHECK (
        (resolution = '1h' AND window_end = window_start + interval '1 hour')
        OR (resolution = '1d' AND window_end = window_start + interval '1 day')
    ),
    CONSTRAINT drift_metrics_rollups_value_finite CHECK (
        value <> 'NaN'::double precision
        AND value <> 'Infinity'::double precision
        AND value <> '-Infinity'::double precision
    ),
    CONSTRAINT drift_metrics_rollups_sample_count_nonnegative CHECK (sample_count >= 0),
    CONSTRAINT drift_metrics_rollups_window_key UNIQUE (
        tenant_id, model_version_id, feature_name, metric_type, resolution, window_start
    )
);
SELECT create_hypertable('public.drift_metrics_rollups', 'window_start',
                         chunk_time_interval => interval '30 days', if_not_exists => TRUE);
ALTER TABLE public.drift_metrics_rollups ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON public.drift_metrics_rollups
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
REVOKE ALL ON public.drift_metrics_rollups FROM PUBLIC;

-- ---- Batch writes ----
-- Idempotent upsert of one batch row of a 5-min window.
CREATE FUNCTION public.metrics_batch_upsert(p_tenant uuid, p_version uuid, p_feature text, p_metric text,
                                            p_window_start timestamptz, p_window_end timestamptz,
                                            p_value double precision, p_sample_count bigint)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
BEGIN
    PERFORM public.metrics_check_tenant(p_tenant);
    INSERT INTO public.drift_metrics
        (tenant_id, model_version_id, feature_name, metric_type, window_start, window_end, value, sample_count, computed_by)
    VALUES (p_tenant, p_version, p_feature, p_metric, p_window_start, p_window_end, p_value, p_sample_count, 'batch')
    ON CONFLICT ON CONSTRAINT drift_metrics_window_key
    DO UPDATE SET window_end = EXCLUDED.window_end, value = EXCLUDED.value, sample_count = EXCLUDED.sample_count;
END
$$;

-- Idempotent upsert of one rollup row.
CREATE FUNCTION public.metrics_rollup_upsert(p_tenant uuid, p_version uuid, p_feature text, p_metric text,
                                             p_resolution text, p_window_start timestamptz, p_window_end timestamptz,
                                             p_value double precision, p_sample_count bigint)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
BEGIN
    PERFORM public.metrics_check_tenant(p_tenant);
    INSERT INTO public.drift_metrics_rollups
        (tenant_id, model_version_id, feature_name, metric_type, resolution, window_start, window_end, value, sample_count)
    VALUES (p_tenant, p_version, p_feature, p_metric, p_resolution, p_window_start, p_window_end, p_value, p_sample_count)
    ON CONFLICT ON CONSTRAINT drift_metrics_rollups_window_key
    DO UPDATE SET window_end = EXCLUDED.window_end, value = EXCLUDED.value, sample_count = EXCLUDED.sample_count;
END
$$;

-- The purge (all tenants; age limits only, bounded below).
CREATE FUNCTION public.metrics_purge(p_5m_days integer, p_1h_days integer)
RETURNS TABLE (deleted_5m bigint, deleted_1h bigint)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    n5 bigint;
    n1 bigint;
BEGIN
    IF p_5m_days IS NULL OR p_1h_days IS NULL OR p_5m_days < 7 OR p_1h_days < 30 OR p_1h_days < p_5m_days THEN
        RAISE EXCEPTION 'metrics_purge: horizons must be at least 7 days (5-min) and 30 days (hourly), hourly >= 5-min'
            USING ERRCODE = '22023';
    END IF;
    DELETE FROM public.drift_metrics
     WHERE window_start < now() - make_interval(days => p_5m_days)
       AND window_end = window_start + interval '5 minutes';
    GET DIAGNOSTICS n5 = ROW_COUNT;
    DELETE FROM public.drift_metrics_rollups
     WHERE resolution = '1h' AND window_start < now() - make_interval(days => p_1h_days);
    GET DIAGNOSTICS n1 = ROW_COUNT;
    RETURN QUERY SELECT n5, n1;
END
$$;

REVOKE ALL ON FUNCTION
    public.metrics_batch_upsert(uuid, uuid, text, text, timestamptz, timestamptz, double precision, bigint),
    public.metrics_rollup_upsert(uuid, uuid, text, text, text, timestamptz, timestamptz, double precision, bigint),
    public.metrics_purge(integer, integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION
    public.metrics_batch_upsert(uuid, uuid, text, text, timestamptz, timestamptz, double precision, bigint),
    public.metrics_rollup_upsert(uuid, uuid, text, text, text, timestamptz, timestamptz, double precision, bigint),
    public.metrics_purge(integer, integer) TO fddp_metrics_batch;

-- ---- The reader: rollups only through the view (Task 25 pattern) ----
CREATE VIEW public.drift_metrics_rollups_reader_v WITH (security_barrier = true) AS
    SELECT * FROM public.drift_metrics_rollups
     WHERE tenant_id = (SELECT fddp_auth.current_tenant());
REVOKE ALL ON public.drift_metrics_rollups_reader_v FROM PUBLIC;
GRANT SELECT ON public.drift_metrics_rollups_reader_v TO fddp_metrics_reader;

COMMIT;
