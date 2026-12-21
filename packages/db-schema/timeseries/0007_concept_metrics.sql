-- timeseries/0007_concept_metrics.sql
--
-- Task 27 (ADR-0017; owner decisions C4, C5, C7, 2026-12-15): concept-drift
-- metrics, metrics side. No table changes: concept metrics are daily rows
-- of drift_metrics_rollups (resolution '1d', feature_name = the label, i.e.
-- the prediction output), readable through drift_metrics_rollups_reader_v
-- (timeseries/0006).
--
-- metrics_concept_replace replaces, in one call, one kind of concept rows
-- of one target (tenant, version, label) for one UTC day:
--   kind 'metrics': accuracy, f1, auc, brier, ece, macro_f1, label_count
--   kind 'cusum':   cusum_accuracy, cusum_f1, cusum_auc, cusum_brier,
--                   cusum_ece, cusum_macro_f1
-- It deletes that day's rows of that kind and inserts the given ones, so a
-- recomputed day is exact (a metric that is no longer defined disappears),
-- and the two kinds never overwrite each other. It is tenant-checked like
-- metrics_rollup_upsert (app.tenant_id, timeseries/0004), refuses names of
-- the other kind or unknown names, non-finite values, negative counts and a
-- day that is not a UTC midnight. EXECUTE for fddp_metrics_batch only.
--
-- metrics_concept_series reads back one concept metric of one target over a
-- day range (the CUSUM needs the earlier days, and fddp_metrics_batch has no
-- table privilege): tenant-checked, 'metrics' names only, at most 366 days.
--
-- Requires timeseries/0006.
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

DO $$
BEGIN
    IF to_regclass('public.drift_metrics_rollups') IS NULL
       OR NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'fddp_metrics_batch') THEN
        RAISE EXCEPTION 'drift_metrics_rollups or fddp_metrics_batch is missing; apply timeseries/0006 first';
    END IF;
END
$$;

CREATE FUNCTION public.metrics_concept_replace(p_tenant uuid, p_version uuid, p_label text, p_day timestamptz,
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
        kind_names := ARRAY['accuracy','f1','auc','brier','ece','macro_f1','label_count'];
    ELSIF p_kind = 'cusum' THEN
        kind_names := ARRAY['cusum_accuracy','cusum_f1','cusum_auc','cusum_brier','cusum_ece','cusum_macro_f1'];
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

CREATE FUNCTION public.metrics_concept_series(p_tenant uuid, p_version uuid, p_label text, p_metric text,
                                              p_from timestamptz, p_to timestamptz)
RETURNS TABLE (window_start timestamptz, value double precision, sample_count bigint)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
BEGIN
    PERFORM public.metrics_check_tenant(p_tenant);
    IF NOT (p_metric = ANY (ARRAY['accuracy','f1','auc','brier','ece','macro_f1','label_count'])) THEN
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

REVOKE ALL ON FUNCTION
    public.metrics_concept_replace(uuid, uuid, text, timestamptz, text, text[], double precision[], bigint[]),
    public.metrics_concept_series(uuid, uuid, text, text, timestamptz, timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION
    public.metrics_concept_replace(uuid, uuid, text, timestamptz, text, text[], double precision[], bigint[]),
    public.metrics_concept_series(uuid, uuid, text, text, timestamptz, timestamptz) TO fddp_metrics_batch;

COMMIT;
