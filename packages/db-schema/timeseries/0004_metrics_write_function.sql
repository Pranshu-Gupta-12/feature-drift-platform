-- 0004_metrics_write_function.sql
--
-- Task 22 (database hardening H-1, ADR-0012; owner decisions 2026-12-12).
--
-- TimescaleDB chunks copy the hypertable's grants but not its row-level
-- security (ADR-0004 "Security limitations", ADR-0005). With direct
-- SELECT/INSERT/UPDATE on drift_metrics, fddp_metrics_app could read and
-- write any tenant's rows straight in the chunks. From here the stream
-- worker reaches drift_metrics only through three SECURITY DEFINER
-- functions; fddp_metrics_app keeps EXECUTE on them and no table or chunk
-- privilege.
--
-- Each function refuses (42501) a tenant other than the transaction's
-- app.tenant_id, and returns nothing without one. This closes the chunk
-- path and cross-tenant writes from bugs (T1). It does NOT stop a holder of
-- the fddp_metrics_app password from choosing app.tenant_id (T2): that is
-- ADR-0005 candidate A, after the API Gateway.
--
-- The functions follow the 0015 / 0022 pattern: owned by the migration
-- owner (the table owner), SECURITY DEFINER, search_path pinned to
-- pg_catalog, public, every reference schema-qualified.
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

CREATE FUNCTION public.metrics_current_tenant() RETURNS uuid
LANGUAGE sql STABLE
SET search_path = pg_catalog, public
AS $$ SELECT NULLIF(pg_catalog.current_setting('app.tenant_id', true), '')::uuid $$;

CREATE FUNCTION public.metrics_check_tenant(p_tenant uuid) RETURNS void
LANGUAGE plpgsql STABLE
SET search_path = pg_catalog, public
AS $$
BEGIN
    IF p_tenant IS NULL OR public.metrics_current_tenant() IS NULL OR p_tenant <> public.metrics_current_tenant() THEN
        RAISE EXCEPTION 'drift_metrics: tenant does not match the transaction tenant' USING ERRCODE = '42501';
    END IF;
END
$$;

-- R2 pre-check: does any stream row exist for this window?
CREATE FUNCTION public.metrics_stream_window_exists(p_tenant uuid, p_version uuid, p_window_start timestamptz)
RETURNS boolean
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
BEGIN
    PERFORM public.metrics_check_tenant(p_tenant);
    RETURN EXISTS (SELECT 1 FROM public.drift_metrics
                    WHERE tenant_id = p_tenant AND model_version_id = p_version
                      AND window_start = p_window_start AND computed_by = 'stream');
END
$$;

-- Read-back of one stored stream window (Task 19).
CREATE FUNCTION public.metrics_stream_window_rows(p_tenant uuid, p_version uuid, p_window_start timestamptz)
RETURNS TABLE (feature_name text, metric_type text, value double precision, sample_count bigint, window_end timestamptz)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
BEGIN
    PERFORM public.metrics_check_tenant(p_tenant);
    RETURN QUERY
        SELECT d.feature_name, d.metric_type, d.value, d.sample_count, d.window_end
          FROM public.drift_metrics d
         WHERE d.tenant_id = p_tenant AND d.model_version_id = p_version
           AND d.window_start = p_window_start AND d.computed_by = 'stream'
         ORDER BY d.feature_name, d.metric_type;
END
$$;

-- Idempotent upsert of one stream row (EDD §18 "upsert-by-window-key").
CREATE FUNCTION public.metrics_stream_upsert(p_tenant uuid, p_version uuid, p_feature text, p_metric text,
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
    VALUES (p_tenant, p_version, p_feature, p_metric, p_window_start, p_window_end, p_value, p_sample_count, 'stream')
    ON CONFLICT ON CONSTRAINT drift_metrics_window_key
    DO UPDATE SET window_end = EXCLUDED.window_end, value = EXCLUDED.value, sample_count = EXCLUDED.sample_count;
END
$$;

REVOKE ALL ON FUNCTION public.metrics_current_tenant(), public.metrics_check_tenant(uuid),
    public.metrics_stream_window_exists(uuid, uuid, timestamptz),
    public.metrics_stream_window_rows(uuid, uuid, timestamptz),
    public.metrics_stream_upsert(uuid, uuid, text, text, timestamptz, timestamptz, double precision, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.metrics_stream_window_exists(uuid, uuid, timestamptz),
    public.metrics_stream_window_rows(uuid, uuid, timestamptz),
    public.metrics_stream_upsert(uuid, uuid, text, text, timestamptz, timestamptz, double precision, bigint)
    TO fddp_metrics_app;

-- No direct access for the writer: the hypertable and every existing chunk
-- (new chunks copy the hypertable's grants, so they get none).
REVOKE ALL ON drift_metrics FROM fddp_metrics_app;
DO $$
DECLARE
    c regclass;
BEGIN
    FOR c IN SELECT show_chunks('drift_metrics') LOOP
        EXECUTE format('REVOKE ALL ON %s FROM fddp_metrics_app', c);
    END LOOP;
END
$$;

COMMIT;
