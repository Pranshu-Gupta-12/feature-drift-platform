-- 0038_batch_upload.sql
--
-- Task 38 (ADR-0028; owner decision B1 "Our own storage", 2026-12-23; the
-- rest from the EDD and earlier decisions): batch upload of predictions.
--
-- 1. batch_upload_jobs: one row per registered file (RLS, tenant_isolation,
--    and the restrictive tenant assertion for the six request-path logins).
--    A file is registered once per tenant. No prediction value is stored:
--    `errors` holds at most 20 {row, field, message} entries.
-- 2. fddp_ingestion, the ingestion service's existing login: may read its
--    tenant's jobs and insert the columns that describe a file; never the
--    status, the counters or the worker's columns.
-- 3. fddp_batch_upload, the worker's login: no table privilege; definer
--    functions only (the ADR-0020 worker pattern), the tenant always the
--    stored job's:
--      batch_upload_claim(lease_seconds)   the oldest pending job of an active
--                                          tenant, or a running one whose worker
--                                          has been silent for the lease; with the
--                                          model version's schemas and a new
--                                          attempt number
--      batch_upload_record(job, attempt, from, next, accepted, rejected, errors)
--                                          progress of one block; false when the
--                                          job moved on (another attempt owns it)
--      batch_upload_finish(job, attempt, error_code, errors)
--                                          completed (error_code null) or failed
--      batch_upload_release(job, attempt)  give the job back after an outage;
--                                          tried again 15 seconds later
--    A job whose worker disappeared 5 times without progress is failed.
--
-- Fails closed, before any change, on an unsafe pre-existing login; a
-- self-check at the end requires exactly these rights. Requires 0024 and
-- 0026.
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

DO $$
DECLARE
    r pg_roles%ROWTYPE;
BEGIN
    IF to_regnamespace('fddp_auth') IS NULL THEN
        RAISE EXCEPTION 'fddp_auth does not exist; apply 0026 first';
    END IF;
    IF to_regrole('fddp_ingestion') IS NULL THEN
        RAISE EXCEPTION 'fddp_ingestion does not exist; apply 0024 first';
    END IF;
    SELECT * INTO r FROM pg_roles WHERE rolname = 'fddp_batch_upload';
    IF NOT FOUND THEN
        CREATE ROLE fddp_batch_upload LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    ELSE
        IF r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
            RAISE EXCEPTION 'fddp_batch_upload exists with an unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION); refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
            RAISE EXCEPTION 'fddp_batch_upload is a member of another role; refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relowner = r.oid) THEN
            RAISE EXCEPTION 'fddp_batch_upload owns a table; refusing to use it';
        END IF;
        IF NOT r.rolcanlogin THEN
            ALTER ROLE fddp_batch_upload LOGIN;
        END IF;
    END IF;
END
$$;

-- 1. The jobs.
CREATE TABLE batch_upload_jobs (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id        UUID NOT NULL REFERENCES tenants(id),
    model_id         UUID NOT NULL REFERENCES models(id),
    model_version_id UUID NOT NULL REFERENCES model_versions(id),
    object_key       TEXT NOT NULL CHECK (length(object_key) BETWEEN 1 AND 512),
    etag             TEXT NOT NULL CHECK (length(etag) BETWEEN 1 AND 256),
    size_bytes       BIGINT NOT NULL CHECK (size_bytes > 0),
    status           TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'running', 'completed', 'failed')),
    rows_done        BIGINT NOT NULL DEFAULT 0,
    rows_accepted    BIGINT NOT NULL DEFAULT 0 CHECK (rows_accepted >= 0),
    rows_rejected    BIGINT NOT NULL DEFAULT 0 CHECK (rows_rejected >= 0),
    errors           JSONB NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(errors) = 'array'),
    error_code       TEXT CHECK (error_code IS NULL OR error_code ~ '^[a-z_]{1,40}$'),
    attempt          INTEGER NOT NULL DEFAULT 0,
    silent_attempts  INTEGER NOT NULL DEFAULT 0,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    available_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at       TIMESTAMPTZ,
    heartbeat_at     TIMESTAMPTZ,
    finished_at      TIMESTAMPTZ,
    UNIQUE (tenant_id, object_key),
    CHECK (rows_done = rows_accepted + rows_rejected),
    CHECK ((status IN ('completed', 'failed')) = (finished_at IS NOT NULL)),
    CHECK ((status = 'failed') = (error_code IS NOT NULL))
);
CREATE INDEX idx_batch_upload_jobs_open ON batch_upload_jobs (created_at, id) WHERE status IN ('pending', 'running');
CREATE INDEX idx_batch_upload_jobs_tenant_open ON batch_upload_jobs (tenant_id) WHERE status IN ('pending', 'running');

ALTER TABLE batch_upload_jobs ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON batch_upload_jobs
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY tenant_assertion ON batch_upload_jobs AS RESTRICTIVE FOR ALL
    TO fddp_registry, fddp_ingestion, fddp_baseline, fddp_query, fddp_alert_rules, fddp_notification
    USING (tenant_id = (SELECT fddp_auth.current_tenant()))
    WITH CHECK (tenant_id = (SELECT fddp_auth.current_tenant()));
REVOKE ALL ON batch_upload_jobs FROM PUBLIC;

-- 2. The API login.
GRANT SELECT ON batch_upload_jobs TO fddp_ingestion;
GRANT INSERT (tenant_id, model_id, model_version_id, object_key, etag, size_bytes) ON batch_upload_jobs TO fddp_ingestion;

-- 3. The worker: definer functions only.
CREATE FUNCTION batch_upload_claim(p_lease_seconds INTEGER)
RETURNS TABLE (id UUID, tenant_id UUID, model_id UUID, model_version_id UUID, object_key TEXT, etag TEXT,
               size_bytes BIGINT, attempt INTEGER, rows_done BIGINT, feature_schema JSONB, prediction_schema JSONB,
               version_status TEXT)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
#variable_conflict use_column
DECLARE
    v_silent TIMESTAMPTZ := now() - make_interval(secs => least(greatest(p_lease_seconds, 10), 3600));
    v_job    UUID;
BEGIN
    UPDATE batch_upload_jobs j SET status = 'failed', error_code = 'worker_lost', finished_at = now()
     WHERE j.status = 'running' AND j.heartbeat_at < v_silent AND j.silent_attempts >= 5;

    SELECT j.id INTO v_job
      FROM batch_upload_jobs j
      JOIN tenants t ON t.id = j.tenant_id AND t.status = 'active'
     WHERE (j.status = 'pending' AND j.available_at <= now())
        OR (j.status = 'running' AND j.heartbeat_at < v_silent)
     ORDER BY j.created_at, j.id
     LIMIT 1
       FOR UPDATE OF j SKIP LOCKED;
    IF v_job IS NULL THEN
        RETURN;
    END IF;
    UPDATE batch_upload_jobs j
       SET status = 'running', attempt = j.attempt + 1, silent_attempts = j.silent_attempts + 1,
           started_at = coalesce(j.started_at, now()), heartbeat_at = now()
     WHERE j.id = v_job;
    -- The version must be the job's tenant's, under the job's model; else the schemas are null.
    RETURN QUERY
    SELECT j.id, j.tenant_id, j.model_id, j.model_version_id, j.object_key, j.etag, j.size_bytes, j.attempt, j.rows_done,
           v.feature_schema, v.prediction_schema, v.status
      FROM batch_upload_jobs j
      LEFT JOIN model_versions v ON v.id = j.model_version_id AND v.model_id = j.model_id AND v.tenant_id = j.tenant_id
     WHERE j.id = v_job;
END
$$;

-- Progress of the rows [p_from, p_next); p_from = p_next only says "still working".
CREATE FUNCTION batch_upload_record(p_job UUID, p_attempt INTEGER, p_from BIGINT, p_next BIGINT,
                                    p_accepted BIGINT, p_rejected BIGINT, p_errors JSONB)
RETURNS BOOLEAN
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    IF p_next < p_from OR p_accepted < 0 OR p_rejected < 0 OR p_accepted + p_rejected <> p_next - p_from
       OR jsonb_typeof(p_errors) IS DISTINCT FROM 'array' OR jsonb_array_length(p_errors) > 20 THEN
        RAISE EXCEPTION 'batch_upload_record: invalid progress';
    END IF;
    UPDATE batch_upload_jobs j
       SET rows_done = p_next, rows_accepted = j.rows_accepted + p_accepted, rows_rejected = j.rows_rejected + p_rejected,
           errors = jsonb_path_query_array(j.errors || p_errors, '$[0 to 19]'), heartbeat_at = now(),
           silent_attempts = CASE WHEN p_next > p_from THEN 0 ELSE j.silent_attempts END
     WHERE j.id = p_job AND j.status = 'running' AND j.attempt = p_attempt AND j.rows_done = p_from;
    RETURN FOUND;
END
$$;

CREATE FUNCTION batch_upload_finish(p_job UUID, p_attempt INTEGER, p_error_code TEXT, p_errors JSONB)
RETURNS BOOLEAN
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    IF jsonb_typeof(p_errors) IS DISTINCT FROM 'array' OR jsonb_array_length(p_errors) > 20 THEN
        RAISE EXCEPTION 'batch_upload_finish: invalid errors';
    END IF;
    UPDATE batch_upload_jobs j
       SET status = CASE WHEN p_error_code IS NULL THEN 'completed' ELSE 'failed' END, error_code = p_error_code,
           errors = jsonb_path_query_array(j.errors || p_errors, '$[0 to 19]'), finished_at = now()
     WHERE j.id = p_job AND j.status = 'running' AND j.attempt = p_attempt;
    RETURN FOUND;
END
$$;

CREATE FUNCTION batch_upload_release(p_job UUID, p_attempt INTEGER)
RETURNS BOOLEAN
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    UPDATE batch_upload_jobs j
       SET status = 'pending', available_at = now() + interval '15 seconds', silent_attempts = greatest(j.silent_attempts - 1, 0)
     WHERE j.id = p_job AND j.status = 'running' AND j.attempt = p_attempt;
    RETURN FOUND;
END
$$;

REVOKE ALL ON FUNCTION batch_upload_claim(INTEGER),
                       batch_upload_record(UUID, INTEGER, BIGINT, BIGINT, BIGINT, BIGINT, JSONB),
                       batch_upload_finish(UUID, INTEGER, TEXT, JSONB), batch_upload_release(UUID, INTEGER) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION batch_upload_claim(INTEGER),
                          batch_upload_record(UUID, INTEGER, BIGINT, BIGINT, BIGINT, BIGINT, JSONB),
                          batch_upload_finish(UUID, INTEGER, TEXT, JSONB), batch_upload_release(UUID, INTEGER)
    TO fddp_batch_upload;

-- ---- Self-check ----
DO $$
DECLARE
    t TEXT;
BEGIN
    FOR t IN SELECT c.relname FROM pg_class c
              WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'v', 'S')
                AND CASE WHEN c.relkind = 'S' THEN has_sequence_privilege('fddp_batch_upload', c.oid, 'USAGE, SELECT, UPDATE')
                         ELSE has_table_privilege('fddp_batch_upload', c.oid, 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER')
                              OR has_any_column_privilege('fddp_batch_upload', c.oid, 'SELECT, INSERT, UPDATE, REFERENCES') END LOOP
        RAISE EXCEPTION '0038: fddp_batch_upload holds a privilege on %', t;
    END LOOP;
    IF has_table_privilege('fddp_ingestion', 'batch_upload_jobs', 'INSERT, UPDATE, DELETE, TRUNCATE')
       OR has_any_column_privilege('fddp_ingestion', 'batch_upload_jobs', 'UPDATE')
       OR has_column_privilege('fddp_ingestion', 'batch_upload_jobs', 'status', 'INSERT')
       OR has_column_privilege('fddp_ingestion', 'batch_upload_jobs', 'rows_accepted', 'INSERT') THEN
        RAISE EXCEPTION '0038: fddp_ingestion has a write privilege it must not have';
    END IF;
    IF has_function_privilege('public', 'batch_upload_claim(integer)', 'EXECUTE')
       OR has_function_privilege('fddp_ingestion', 'batch_upload_claim(integer)', 'EXECUTE') THEN
        RAISE EXCEPTION '0038: the worker functions are executable by more than fddp_batch_upload';
    END IF;
END
$$;

COMMIT;
