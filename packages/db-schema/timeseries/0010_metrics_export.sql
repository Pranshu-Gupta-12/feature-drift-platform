-- timeseries/0010_metrics_export.sql
--
-- Task 39C (ADR-0031; owner decision G3 "results only", 2026-12-24):
-- downloads of drift results, metrics side.
--
-- fddp_metrics_exporter, the export worker's metrics login: no table
-- privilege, one definer function. metrics_export_rows returns one page of
-- the hourly or daily results (drift_metrics_rollups: drift scores and, for
-- 1d, the accuracy, regression and CUSUM rows) of one tenant and one model
-- version, ordered by window_start, feature_name, metric_type (bytewise),
-- after the given row. The tenant must equal app.tenant_id of the
-- transaction (the timeseries/0004 rule), which the worker takes from the
-- stored job (0041).
--
-- Additive: no table, policy or existing grant changes. Fails closed on an
-- unsafe pre-existing login. Requires timeseries/0006.
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

DO $$
DECLARE
    r pg_roles%ROWTYPE;
BEGIN
    IF to_regclass('public.drift_metrics_rollups') IS NULL THEN
        RAISE EXCEPTION 'drift_metrics_rollups does not exist; apply timeseries/0006 first';
    END IF;
    SELECT * INTO r FROM pg_roles WHERE rolname = 'fddp_metrics_exporter';
    IF NOT FOUND THEN
        CREATE ROLE fddp_metrics_exporter LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    ELSE
        IF r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
            RAISE EXCEPTION 'fddp_metrics_exporter exists with an unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION); refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
            RAISE EXCEPTION 'fddp_metrics_exporter is a member of another role; refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relowner = r.oid) THEN
            RAISE EXCEPTION 'fddp_metrics_exporter owns a table; refusing to use it';
        END IF;
        IF NOT r.rolcanlogin THEN
            ALTER ROLE fddp_metrics_exporter LOGIN;
        END IF;
    END IF;
END
$$;

CREATE FUNCTION public.metrics_export_rows(p_tenant uuid, p_version uuid, p_resolution text,
                                           p_from timestamptz, p_to timestamptz, p_features text[], p_metrics text[],
                                           p_after_start timestamptz, p_after_feature text, p_after_metric text,
                                           p_limit integer)
RETURNS TABLE (window_start timestamptz, window_end timestamptz, feature_name text, metric_type text,
               value double precision, sample_count bigint)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
#variable_conflict use_column
BEGIN
    PERFORM public.metrics_check_tenant(p_tenant);
    IF p_resolution IS NULL OR p_resolution NOT IN ('1h', '1d') OR p_from IS NULL OR p_to IS NULL
       OR p_to <= p_from OR p_to > p_from + interval '366 days' THEN
        RAISE EXCEPTION 'metrics_export_rows: resolution must be 1h or 1d and the range at most 366 days' USING ERRCODE = '22023';
    END IF;
    RETURN QUERY
        SELECT r.window_start, r.window_end, r.feature_name, r.metric_type, r.value, r.sample_count
          FROM public.drift_metrics_rollups r
         WHERE r.tenant_id = p_tenant AND r.model_version_id = p_version AND r.resolution = p_resolution
           AND r.window_start >= greatest(p_from, p_after_start) AND r.window_start < p_to
           AND (p_features IS NULL OR r.feature_name = ANY (p_features))
           AND (p_metrics IS NULL OR r.metric_type = ANY (p_metrics))
           AND (p_after_start IS NULL
                OR (r.window_start, r.feature_name COLLATE "C", r.metric_type COLLATE "C")
                   > (p_after_start, p_after_feature, p_after_metric))
         ORDER BY r.window_start, r.feature_name COLLATE "C", r.metric_type COLLATE "C"
         LIMIT least(greatest(p_limit, 1), 10000);
END
$$;
REVOKE ALL ON FUNCTION public.metrics_export_rows(uuid, uuid, text, timestamptz, timestamptz, text[], text[],
                                                  timestamptz, text, text, integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.metrics_export_rows(uuid, uuid, text, timestamptz, timestamptz, text[], text[],
                                                     timestamptz, text, text, integer) TO fddp_metrics_exporter;

-- Self-check.
DO $$
DECLARE
    t TEXT;
BEGIN
    FOR t IN SELECT c.relname FROM pg_class c
              WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'v')
                AND has_table_privilege('fddp_metrics_exporter', c.oid, 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER') LOOP
        RAISE EXCEPTION 'timeseries/0010: fddp_metrics_exporter holds a privilege on %', t;
    END LOOP;
END
$$;

COMMIT;
