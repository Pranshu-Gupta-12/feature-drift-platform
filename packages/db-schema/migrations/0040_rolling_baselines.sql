-- 0040_rolling_baselines.sql
--
-- Task 39B (ADR-0030; EDD FR-3 and section 19): rolling baselines and the
-- regression metrics' names.
--
-- 1. baselines: a rolling baseline has rolling_days (7-90); the worker also
--    records the window its statistics cover (window_from, window_to, how
--    many days held data) and when they were computed. refresh_day is the
--    window end a refresh is due for; refresh_error why the last one failed.
--    The statistics in use stay until the new ones replace them in one
--    update, so a baseline is never without them during a refresh.
-- 2. rolling_baselines_due(day): fddp_batch, after the night of `day`, marks
--    the rolling baselines of active tenants due. Forward only, and only for
--    a day that is over (UTC): a repeat marks nothing.
-- 3. rolling_baselines_pending / rolling_baseline_schema /
--    rolling_baseline_done / rolling_baseline_failed: the baseline-stats
--    worker's side (ADR-0010, ADR-0020: functions only, tenant given and
--    checked against the row). done and failed act only on the window that is
--    due, so two workers cannot store an older window over a newer one.
-- 4. concept_enqueue (0030, replaced) also accepts mae, rmse, bias,
--    cusum_mae and cusum_rmse.
--
-- No login, table grant or policy changes: the table grants of fddp_baseline
-- and fddp_registry cover the new columns. The functions of 0022 and 0031
-- are unchanged and stay with static baselines, so older workers keep
-- working. Requires 0031.
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

DO $$
BEGIN
    IF to_regprocedure('baseline_stats_done(uuid,uuid,jsonb,jsonb)') IS NULL THEN
        RAISE EXCEPTION '0040: baseline_stats_done does not exist; apply 0031 first';
    END IF;
    IF to_regprocedure('concept_enqueue(uuid,uuid,text,date,jsonb)') IS NULL THEN
        RAISE EXCEPTION '0040: concept_enqueue does not exist; apply 0030 first';
    END IF;
END
$$;

-- ---- Columns ----

ALTER TABLE baselines
    ADD COLUMN rolling_days     INTEGER,
    ADD COLUMN window_from      DATE,
    ADD COLUMN window_to        DATE,
    ADD COLUMN window_data_days INTEGER,
    ADD COLUMN refresh_day      DATE,
    ADD COLUMN refreshed_at     TIMESTAMPTZ,
    ADD COLUMN refresh_error    TEXT,
    ADD CONSTRAINT baselines_rolling_days_valid
        CHECK (rolling_days IS NULL OR (type = 'rolling' AND rolling_days BETWEEN 7 AND 90)),
    ADD CONSTRAINT baselines_window_valid CHECK (
        (window_from IS NULL AND window_to IS NULL AND window_data_days IS NULL AND refreshed_at IS NULL)
        OR (rolling_days IS NOT NULL AND window_from IS NOT NULL AND window_to IS NOT NULL
            AND window_data_days IS NOT NULL AND refreshed_at IS NOT NULL
            AND window_from = window_to - (rolling_days - 1)
            AND window_data_days BETWEEN 1 AND rolling_days)),
    ADD CONSTRAINT baselines_refresh_valid CHECK (
        (refresh_day IS NULL OR rolling_days IS NOT NULL)
        AND (refresh_error IS NULL OR (rolling_days IS NOT NULL AND char_length(refresh_error) BETWEEN 1 AND 1024)));

CREATE INDEX idx_baselines_rolling ON baselines (created_at, id) WHERE rolling_days IS NOT NULL;

-- ---- The nightly batch: which rolling baselines are due ----

CREATE FUNCTION rolling_baselines_due(p_day DATE)
RETURNS INTEGER
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    n INTEGER;
BEGIN
    IF p_day IS NULL THEN
        RAISE EXCEPTION 'rolling_baselines_due: a day is required' USING ERRCODE = '22023';
    END IF;
    -- The day in progress is never part of a window.
    IF p_day >= (now() AT TIME ZONE 'UTC')::date THEN
        RETURN 0;
    END IF;
    -- A baseline whose first computation found no data gets another try.
    UPDATE baselines b
       SET refresh_day  = p_day,
           stats_status = CASE WHEN b.stats_status = 'failed' THEN 'pending' ELSE b.stats_status END,
           stats_error  = NULL
      FROM tenants t
     WHERE t.id = b.tenant_id AND t.status = 'active'
       AND b.type = 'rolling' AND b.rolling_days IS NOT NULL
       AND (b.window_to IS NULL OR b.window_to < p_day)
       AND (b.refresh_day IS NULL OR b.refresh_day < p_day);
    GET DIAGNOSTICS n = ROW_COUNT;
    RETURN n;
END
$$;

-- ---- The baseline-stats worker ----

-- Due windows of active tenants, oldest first. A new baseline (pending, no
-- refresh_day yet) gets the days up to yesterday (UTC).
CREATE FUNCTION rolling_baselines_pending(p_limit INTEGER)
RETURNS TABLE (tenant_id UUID, id UUID, model_version_id UUID, window_from DATE, window_to DATE)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT d.tenant_id, d.id, d.model_version_id, d.day_to - (d.rolling_days - 1), d.day_to
      FROM (SELECT b.tenant_id, b.id, b.model_version_id, b.rolling_days, b.created_at,
                   COALESCE(b.refresh_day, (now() AT TIME ZONE 'UTC')::date - 1) AS day_to
              FROM baselines b
              JOIN tenants t ON t.id = b.tenant_id AND t.status = 'active'
             WHERE b.type = 'rolling' AND b.rolling_days IS NOT NULL
               AND (b.stats_status = 'pending' OR b.refresh_day IS NOT NULL)) d
     ORDER BY d.created_at, d.id
     LIMIT LEAST(GREATEST(COALESCE(p_limit, 1), 1), 100);
$$;

-- The feature schema of a due rolling baseline of the tenant (NULL otherwise).
CREATE FUNCTION rolling_baseline_schema(p_tenant UUID, p_baseline UUID)
RETURNS JSONB
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT mv.feature_schema
      FROM baselines b
      JOIN model_versions mv ON mv.id = b.model_version_id AND mv.tenant_id = b.tenant_id
     WHERE b.id = p_baseline AND b.tenant_id = p_tenant AND b.rolling_days IS NOT NULL
       AND (b.stats_status = 'pending' OR b.refresh_day IS NOT NULL);
$$;

CREATE FUNCTION rolling_baseline_done(p_tenant UUID, p_baseline UUID, p_window_to DATE, p_data_days INTEGER,
                                      p_stats JSONB, p_skipped JSONB)
RETURNS BOOLEAN
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    n INTEGER;
BEGIN
    IF p_window_to IS NULL OR p_window_to >= (now() AT TIME ZONE 'UTC')::date
       OR p_stats IS NULL OR jsonb_typeof(p_stats) <> 'object' THEN
        RAISE EXCEPTION 'rolling_baseline_done: a day that is over and statistics are required' USING ERRCODE = '22023';
    END IF;
    UPDATE baselines
       SET computed_stats = p_stats, stats_status = 'ready', stats_error = NULL, stats_skipped = p_skipped,
           window_from = p_window_to - (rolling_days - 1), window_to = p_window_to, window_data_days = p_data_days,
           refreshed_at = now(), refresh_day = NULL, refresh_error = NULL
     WHERE id = p_baseline AND tenant_id = p_tenant AND rolling_days IS NOT NULL
       AND (refresh_day = p_window_to OR (refresh_day IS NULL AND stats_status = 'pending'));
    GET DIAGNOSTICS n = ROW_COUNT;
    RETURN n = 1;
END
$$;

-- A failed first computation fails the baseline; a failed refresh keeps the
-- statistics in use and records why. Either is tried again the next night.
CREATE FUNCTION rolling_baseline_failed(p_tenant UUID, p_baseline UUID, p_window_to DATE, p_error TEXT)
RETURNS BOOLEAN
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    n INTEGER;
BEGIN
    IF p_error IS NULL OR p_error = '' THEN
        RAISE EXCEPTION 'rolling_baseline_failed: an error is required' USING ERRCODE = '22023';
    END IF;
    UPDATE baselines
       SET stats_error   = CASE WHEN stats_status = 'pending' THEN left(p_error, 1024) END,
           refresh_error = CASE WHEN stats_status = 'pending' THEN NULL ELSE left(p_error, 1024) END,
           stats_status  = CASE WHEN stats_status = 'pending' THEN 'failed' ELSE stats_status END,
           refresh_day   = NULL
     WHERE id = p_baseline AND tenant_id = p_tenant AND rolling_days IS NOT NULL
       AND (refresh_day = p_window_to OR (refresh_day IS NULL AND stats_status = 'pending'));
    GET DIAGNOSTICS n = ROW_COUNT;
    RETURN n = 1;
END
$$;

-- ---- concept_enqueue (0030) with the regression metrics ----

CREATE OR REPLACE FUNCTION concept_enqueue(p_tenant UUID, p_version UUID, p_label TEXT, p_day DATE, p_metrics JSONB)
RETURNS BOOLEAN
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    k TEXT;
    v JSONB;
    n INTEGER;
BEGIN
    IF p_tenant IS NULL OR p_version IS NULL OR p_label IS NULL OR p_label = '' OR octet_length(p_label) > 256
       OR p_day IS NULL OR p_day < current_date - 400 OR p_day > current_date + 1 THEN
        RAISE EXCEPTION 'concept_enqueue: tenant, version, label (1-256 bytes) and a day within 400 days are required'
            USING ERRCODE = '22023';
    END IF;
    IF p_metrics IS NULL OR jsonb_typeof(p_metrics) <> 'object' OR p_metrics = '{}'::jsonb THEN
        RAISE EXCEPTION 'concept_enqueue: metrics must be a non-empty object' USING ERRCODE = '22023';
    END IF;
    FOR k, v IN SELECT * FROM jsonb_each(p_metrics) LOOP
        IF NOT (k = ANY (ARRAY['accuracy','f1','auc','brier','ece','macro_f1','label_count',
                               'cusum_accuracy','cusum_f1','cusum_auc','cusum_brier','cusum_ece','cusum_macro_f1',
                               'mae','rmse','bias','cusum_mae','cusum_rmse'])) THEN
            RAISE EXCEPTION 'concept_enqueue: % is not a concept metric', k USING ERRCODE = '22023';
        END IF;
        IF jsonb_typeof(v) <> 'number' THEN
            RAISE EXCEPTION 'concept_enqueue: values must be finite numbers' USING ERRCODE = '22023';
        END IF;
    END LOOP;
    IF NOT EXISTS (SELECT 1 FROM model_versions WHERE id = p_version AND tenant_id = p_tenant) THEN
        RAISE EXCEPTION 'concept_enqueue: the model version is not the tenant''s' USING ERRCODE = '42501';
    END IF;
    INSERT INTO concept_evaluation_queue (tenant_id, model_version_id, label, day, metrics, values_hash)
    VALUES (p_tenant, p_version, p_label, p_day, p_metrics, md5(p_metrics::text))
    ON CONFLICT ON CONSTRAINT concept_evaluation_queue_key DO NOTHING;
    GET DIAGNOSTICS n = ROW_COUNT;
    RETURN n = 1;
END
$$;

-- ---- Execute rights ----

REVOKE ALL ON FUNCTION
    rolling_baselines_due(DATE),
    rolling_baselines_pending(INTEGER),
    rolling_baseline_schema(UUID, UUID),
    rolling_baseline_done(UUID, UUID, DATE, INTEGER, JSONB, JSONB),
    rolling_baseline_failed(UUID, UUID, DATE, TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION rolling_baselines_due(DATE) TO fddp_batch;
GRANT EXECUTE ON FUNCTION
    rolling_baselines_pending(INTEGER),
    rolling_baseline_schema(UUID, UUID),
    rolling_baseline_done(UUID, UUID, DATE, INTEGER, JSONB, JSONB),
    rolling_baseline_failed(UUID, UUID, DATE, TEXT) TO fddp_baseline_stats;

-- ---- Self-check: each function for its one login, besides the owner ----
DO $$
DECLARE
    f   RECORD;
    got TEXT;
BEGIN
    FOR f IN SELECT * FROM (VALUES
        ('rolling_baselines_due(date)', 'fddp_batch'),
        ('concept_enqueue(uuid,uuid,text,date,jsonb)', 'fddp_batch'),
        ('rolling_baselines_pending(integer)', 'fddp_baseline_stats'),
        ('rolling_baseline_schema(uuid,uuid)', 'fddp_baseline_stats'),
        ('rolling_baseline_done(uuid,uuid,date,integer,jsonb,jsonb)', 'fddp_baseline_stats'),
        ('rolling_baseline_failed(uuid,uuid,date,text)', 'fddp_baseline_stats')) AS v(fn, login) LOOP
        SELECT string_agg(coalesce(r.rolname, 'PUBLIC'), ',') INTO got
          FROM pg_proc p, aclexplode(p.proacl) a LEFT JOIN pg_roles r ON r.oid = a.grantee
         WHERE p.oid = f.fn::regprocedure AND a.grantee <> p.proowner;
        IF got IS DISTINCT FROM f.login THEN
            RAISE EXCEPTION '0040: % may be executed by %, want %', f.fn, got, f.login;
        END IF;
    END LOOP;
END
$$;

COMMIT;
