-- timeseries/0009_regression_metrics.sql
--
-- Task 39B (ADR-0030): the daily metrics of regression targets. Replaces
-- metrics_concept_replace and metrics_concept_series (timeseries/0007) with
-- the same functions plus the names mae, rmse, bias, cusum_mae and
-- cusum_rmse. Nothing else changes: same checks, same login
-- (fddp_metrics_batch keeps its execute right), no table, view or grant.
-- A batch worker from before Task 39B keeps working.
--
-- Requires timeseries/0007.
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

DO $$
BEGIN
    IF to_regprocedure('public.metrics_concept_replace(uuid,uuid,text,timestamptz,text,text[],double precision[],bigint[])') IS NULL THEN
        RAISE EXCEPTION 'metrics_concept_replace is missing; apply timeseries/0007 first';
    END IF;
END
$$;

CREATE OR REPLACE FUNCTION public.metrics_concept_replace(p_tenant uuid, p_version uuid, p_label text, p_day timestamptz,
                                               p_kind text, p_metrics text[], p_values double precision[],
                                               p_counts bigint[])
RETURNS integer
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    kind_names text[];
    n integer;
    i integer;
BEGIN
    PERFORM public.metrics_check_tenant(p_tenant);
    IF p_kind = 'metrics' THEN
        kind_names := ARRAY['accuracy','f1','auc','brier','ece','macro_f1','mae','rmse','bias','label_count'];
    ELSIF p_kind = 'cusum' THEN
        kind_names := ARRAY['cusum_accuracy','cusum_f1','cusum_auc','cusum_brier','cusum_ece','cusum_macro_f1',
                            'cusum_mae','cusum_rmse'];
    ELSE
        RAISE EXCEPTION 'metrics_concept_replace: kind must be metrics or cusum' USING ERRCODE = '22023';
    END IF;
    IF p_version IS NULL OR p_label IS NULL OR p_label = '' OR p_day IS NULL
       OR p_day <> date_trunc('day', p_day, 'UTC') THEN
        RAISE EXCEPTION 'metrics_concept_replace: version, label and a UTC-midnight day are required' USING ERRCODE = '22023';
    END IF;
    n := coalesce(cardinality(p_metrics), 0);
    IF n <> coalesce(cardinality(p_values), 0) OR n <> coalesce(cardinality(p_counts), 0) THEN
        RAISE EXCEPTION 'metrics_concept_replace: metric, value and count arrays differ in length' USING ERRCODE = '22023';
    END IF;
    FOR i IN 1 .. n LOOP
        IF p_metrics[i] IS NULL OR NOT (p_metrics[i] = ANY (kind_names)) THEN
            RAISE EXCEPTION 'metrics_concept_replace: % is not a % metric', p_metrics[i], p_kind USING ERRCODE = '22023';
        END IF;
        IF p_values[i] IS NULL OR p_values[i] <> p_values[i] OR p_values[i] IN ('Infinity'::float8, '-Infinity'::float8) THEN
            RAISE EXCEPTION 'metrics_concept_replace: values must be finite' USING ERRCODE = '22023';
        END IF;
        IF p_counts[i] IS NULL OR p_counts[i] < 0 THEN
            RAISE EXCEPTION 'metrics_concept_replace: counts must be non-negative' USING ERRCODE = '22023';
        END IF;
    END LOOP;

    DELETE FROM public.drift_metrics_rollups
     WHERE tenant_id = p_tenant AND model_version_id = p_version AND feature_name = p_label
       AND resolution = '1d' AND window_start = p_day AND metric_type = ANY (kind_names);
    INSERT INTO public.drift_metrics_rollups
        (tenant_id, model_version_id, feature_name, metric_type, resolution, window_start, window_end, value, sample_count)
    SELECT p_tenant, p_version, p_label, m.metric, '1d', p_day, p_day + interval '1 day', m.value, m.cnt
      FROM unnest(p_metrics, p_values, p_counts) AS m(metric, value, cnt);
    RETURN n;
END
$$;

CREATE OR REPLACE FUNCTION public.metrics_concept_series(p_tenant uuid, p_version uuid, p_label text, p_metric text,
                                              p_from timestamptz, p_to timestamptz)
RETURNS TABLE (window_start timestamptz, value double precision, sample_count bigint)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
BEGIN
    PERFORM public.metrics_check_tenant(p_tenant);
    IF NOT (p_metric = ANY (ARRAY['accuracy','f1','auc','brier','ece','macro_f1','mae','rmse','bias','label_count'])) THEN
        RAISE EXCEPTION 'metrics_concept_series: % is not a concept metric', p_metric USING ERRCODE = '22023';
    END IF;
    IF p_from IS NULL OR p_to IS NULL OR p_to < p_from OR p_to - p_from > interval '366 days' THEN
        RAISE EXCEPTION 'metrics_concept_series: the range must be at most 366 days' USING ERRCODE = '22023';
    END IF;
    RETURN QUERY
        SELECT r.window_start, r.value, r.sample_count
          FROM public.drift_metrics_rollups r
         WHERE r.tenant_id = p_tenant AND r.model_version_id = p_version AND r.feature_name = p_label
           AND r.metric_type = p_metric AND r.resolution = '1d'
           AND r.window_start >= p_from AND r.window_start <= p_to
         ORDER BY r.window_start;
END
$$;

-- ---- Self-check: the execute right is still fddp_metrics_batch's alone ----
DO $$
DECLARE
    bad TEXT;
BEGIN
    SELECT string_agg(p.proname || ':' || coalesce(r.rolname, 'PUBLIC'), ', ') INTO bad
      FROM pg_proc p, aclexplode(p.proacl) a LEFT JOIN pg_roles r ON r.oid = a.grantee
     WHERE p.proname IN ('metrics_concept_replace', 'metrics_concept_series')
       AND a.grantee <> p.proowner AND coalesce(r.rolname, 'PUBLIC') <> 'fddp_metrics_batch';
    IF bad IS NOT NULL THEN
        RAISE EXCEPTION 'timeseries/0009: unexpected execute right: %', bad;
    END IF;
END
$$;

COMMIT;
