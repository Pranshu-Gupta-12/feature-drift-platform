-- 0030_concept_alerting.sql
--
-- Task 29 (ADR-0019; owner decisions M1-M8, 2026-12-19): alerting on
-- concept-drift results.
--
-- 1. concept_evaluation_queue: one row per (tenant, model version, label,
--    UTC day, values) the batch worker wrote (new or revised; owner decision
--    M2). The row carries the day's concept values, so the alert engine never
--    reads the metrics database. A repeated enqueue of the same values is a
--    no-op (unique key includes a hash of the values).
-- 2. fddp_batch (0027) enqueues through concept_enqueue, a SECURITY DEFINER
--    function; it gets no table privilege.
-- 3. fddp_alert_engine (0024) claims rows (oldest first, FOR UPDATE SKIP
--    LOCKED; a claim older than 10 minutes is retried, at most 20 attempts)
--    and records the outcome through definer functions; it then evaluates
--    the claimed row's tenant under app.tenant_id as for stream events. No
--    table privilege.
--
-- Additive: one new table; no existing table, policy or grant changes.
-- Requires 0024 and 0027.
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'fddp_batch') THEN
        RAISE EXCEPTION 'fddp_batch does not exist; apply 0027 first';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'fddp_alert_engine') THEN
        RAISE EXCEPTION 'fddp_alert_engine does not exist; apply 0024 first';
    END IF;
END
$$;

CREATE TABLE concept_evaluation_queue (
    id               UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id        UUID        NOT NULL REFERENCES tenants(id),
    model_version_id UUID        NOT NULL REFERENCES model_versions(id),
    label            TEXT        NOT NULL,
    day              DATE        NOT NULL,
    metrics          JSONB       NOT NULL,
    values_hash      TEXT        NOT NULL,
    enqueued_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    claimed_at       TIMESTAMPTZ NULL,
    attempts         INTEGER     NOT NULL DEFAULT 0,
    processed_at     TIMESTAMPTZ NULL,
    error_code       TEXT        NULL,

    CONSTRAINT concept_evaluation_queue_label CHECK (label <> '' AND octet_length(label) <= 256),
    CONSTRAINT concept_evaluation_queue_metrics CHECK (jsonb_typeof(metrics) = 'object'),
    CONSTRAINT concept_evaluation_queue_error_code CHECK (error_code IS NULL OR error_code ~ '^[a-z_]{1,40}$'),
    CONSTRAINT concept_evaluation_queue_key UNIQUE (tenant_id, model_version_id, label, day, values_hash)
);
CREATE INDEX concept_evaluation_queue_pending ON concept_evaluation_queue (enqueued_at, id) WHERE processed_at IS NULL;

ALTER TABLE concept_evaluation_queue ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON concept_evaluation_queue
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
REVOKE ALL ON concept_evaluation_queue FROM PUBLIC;

-- The batch worker: enqueue one target-day (returns true when it was new).
CREATE FUNCTION concept_enqueue(p_tenant UUID, p_version UUID, p_label TEXT, p_day DATE, p_metrics JSONB)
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
                               'cusum_accuracy','cusum_f1','cusum_auc','cusum_brier','cusum_ece','cusum_macro_f1'])) THEN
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

-- The alert engine: claim up to p_limit unprocessed rows, oldest first.
CREATE FUNCTION concept_queue_claim(p_limit integer)
RETURNS TABLE (id UUID, tenant_id UUID, model_version_id UUID, label TEXT, day DATE, metrics JSONB, attempts INTEGER)
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
BEGIN
    IF p_limit IS NULL OR p_limit < 1 OR p_limit > 100 THEN
        RAISE EXCEPTION 'concept_queue_claim: limit must be 1-100' USING ERRCODE = '22023';
    END IF;
    RETURN QUERY
    UPDATE concept_evaluation_queue q
       SET claimed_at = now(), attempts = q.attempts + 1
     WHERE q.id IN (SELECT c.id FROM concept_evaluation_queue c
                     WHERE c.processed_at IS NULL AND c.attempts < 20
                       AND (c.claimed_at IS NULL OR c.claimed_at < now() - interval '10 minutes')
                     ORDER BY c.enqueued_at, c.id
                     LIMIT p_limit
                       FOR UPDATE SKIP LOCKED)
    RETURNING q.id, q.tenant_id, q.model_version_id, q.label, q.day, q.metrics, q.attempts;
END
$$;

-- The alert engine: a claimed row is done (error code NULL) or failed
-- permanently (an error code); returns false when the row is not claimed.
CREATE FUNCTION concept_queue_finish(p_id UUID, p_error_code TEXT)
RETURNS BOOLEAN
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    n integer;
BEGIN
    IF p_error_code IS NOT NULL AND p_error_code !~ '^[a-z_]{1,40}$' THEN
        RAISE EXCEPTION 'concept_queue_finish: error code must be [a-z_]{1,40}' USING ERRCODE = '22023';
    END IF;
    UPDATE concept_evaluation_queue
       SET processed_at = now(), error_code = p_error_code
     WHERE id = p_id AND processed_at IS NULL AND claimed_at IS NOT NULL;
    GET DIAGNOSTICS n = ROW_COUNT;
    RETURN n = 1;
END
$$;

REVOKE ALL ON FUNCTION
    concept_enqueue(UUID, UUID, TEXT, DATE, JSONB),
    concept_queue_claim(integer),
    concept_queue_finish(UUID, TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION concept_enqueue(UUID, UUID, TEXT, DATE, JSONB) TO fddp_batch;
GRANT EXECUTE ON FUNCTION concept_queue_claim(integer), concept_queue_finish(UUID, TEXT) TO fddp_alert_engine;

COMMIT;
