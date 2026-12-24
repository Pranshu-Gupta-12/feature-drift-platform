-- 0042_model_repair.sql
--
-- Task 43 (ADR-0035; owner decision R1 "way A", 2026-12-24): model repair,
-- OLTP side. FDDP trains a replacement for a model version from the
-- predictions and outcomes in the raw archive; a person approves or rejects it.
--
-- 1. training_settings: whether a tenant lets FDDP train on its stored data.
--    No row means no (off by default, R4).
-- 2. repair_jobs: one row per repair: the request, the worker's result and the
--    person's decision. repair_model_files: the trained model's file, apart
--    from the job so that a list never reads it.
--    Row-level security on all three: tenant_isolation and the restrictive
--    tenant_assertion policy of every request-path table.
-- 3. fddp_registry reads and creates repairs, records the decision (those
--    columns only) and changes the setting. It cannot write a result or a file.
-- 4. fddp_repair, the repair worker's login: no table privilege; definer
--    functions only (the ADR-0020 worker pattern). The tenant and the model
--    version come from the stored job, never from the caller:
--      repair_claim(stale_seconds)   the next pending job of an active tenant
--                                    without a running one, or one whose worker
--                                    is silent; the attempt number fences off a
--                                    worker that was thought dead; a job lost
--                                    by 3 workers is failed (worker_lost); a
--                                    waiting job of a tenant that turned the
--                                    setting off is failed (training_off)
--      repair_inputs(job, attempt)   the version's schemas and the tenant's
--                                    raw-archive retention
--      repair_heartbeat(job, attempt)  false: stop, the job is no longer yours
--      repair_finish(job, attempt, result, file)  completed; the file is kept
--                                    30 days
--      repair_fail(job, attempt, error_code)      failed
--      repair_purge()                deletes files that expired or were rejected
--
-- Fails closed, before any change, on an unsafe pre-existing login; a
-- self-check at the end requires exactly these rights. Requires 0024 and 0026.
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
    IF to_regrole('fddp_registry') IS NULL THEN
        RAISE EXCEPTION 'fddp_registry does not exist; apply 0024 first';
    END IF;
    SELECT * INTO r FROM pg_roles WHERE rolname = 'fddp_repair';
    IF NOT FOUND THEN
        CREATE ROLE fddp_repair LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    ELSE
        IF r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
            RAISE EXCEPTION 'fddp_repair exists with an unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION); refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
            RAISE EXCEPTION 'fddp_repair is a member of another role; refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relowner = r.oid) THEN
            RAISE EXCEPTION 'fddp_repair owns a table; refusing to use it';
        END IF;
        IF NOT r.rolcanlogin THEN
            ALTER ROLE fddp_repair LOGIN;
        END IF;
    END IF;
END
$$;

-- 1. The setting.
CREATE TABLE training_settings (
    tenant_id  UUID PRIMARY KEY REFERENCES tenants(id),
    enabled    BOOLEAN NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 2. The jobs and the files.
CREATE TABLE repair_jobs (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id          UUID NOT NULL REFERENCES tenants(id),
    model_id           UUID NOT NULL REFERENCES models(id),
    model_version_id   UUID NOT NULL REFERENCES model_versions(id),
    from_day           DATE NOT NULL,
    to_day             DATE NOT NULL,
    target             TEXT NOT NULL CHECK (length(target) BETWEEN 1 AND 256),
    costs              JSONB CHECK (costs IS NULL OR jsonb_typeof(costs) = 'object'),
    status             TEXT NOT NULL DEFAULT 'pending'
                       CHECK (status IN ('pending', 'running', 'completed', 'failed')),
    attempt            INTEGER NOT NULL DEFAULT 0,
    result             JSONB CHECK (result IS NULL OR (jsonb_typeof(result) = 'object' AND octet_length(result::text) <= 262144)),
    error_code         TEXT CHECK (error_code IS NULL OR error_code ~ '^[a-z_]{1,40}$'),
    decision           TEXT CHECK (decision IS NULL OR decision IN ('approved', 'rejected')),
    chosen             TEXT CHECK (chosen IS NULL OR chosen IN ('quick_fix', 'new_model')),
    created_version_id UUID REFERENCES model_versions(id),
    decided_at         TIMESTAMPTZ,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at         TIMESTAMPTZ,
    heartbeat_at       TIMESTAMPTZ,
    finished_at        TIMESTAMPTZ,
    file_expires_at    TIMESTAMPTZ,
    CHECK (to_day >= from_day AND to_day - from_day <= 365),
    CHECK ((status IN ('pending', 'running')) = (finished_at IS NULL)),
    CHECK ((status = 'completed') = (result IS NOT NULL)),
    CHECK ((status = 'failed') = (error_code IS NOT NULL)),
    CHECK (decision IS NULL OR status = 'completed'),
    CHECK ((decision IS NULL) = (decided_at IS NULL)),
    CHECK ((decision IS NOT DISTINCT FROM 'approved') = (chosen IS NOT NULL)),
    CHECK ((chosen IS NULL) = (created_version_id IS NULL))
);
CREATE INDEX idx_repair_jobs_open ON repair_jobs (created_at, id) WHERE status IN ('pending', 'running');
CREATE INDEX idx_repair_jobs_version ON repair_jobs (tenant_id, model_version_id, created_at DESC, id DESC);

CREATE TABLE repair_model_files (
    job_id     UUID PRIMARY KEY REFERENCES repair_jobs(id),
    tenant_id  UUID NOT NULL REFERENCES tenants(id),
    content    BYTEA NOT NULL CHECK (octet_length(content) BETWEEN 1 AND 20971520),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

DO $$
DECLARE
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['training_settings', 'repair_jobs', 'repair_model_files'] LOOP
        EXECUTE format('ALTER TABLE public.%I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('CREATE POLICY tenant_isolation ON public.%I
            USING (tenant_id = NULLIF(current_setting(''app.tenant_id'', true), '''')::uuid)
            WITH CHECK (tenant_id = NULLIF(current_setting(''app.tenant_id'', true), '''')::uuid)', t);
        EXECUTE format('CREATE POLICY tenant_assertion ON public.%I AS RESTRICTIVE FOR ALL
            TO fddp_registry, fddp_ingestion, fddp_baseline, fddp_query, fddp_alert_rules, fddp_notification
            USING (tenant_id = (SELECT fddp_auth.current_tenant()))
            WITH CHECK (tenant_id = (SELECT fddp_auth.current_tenant()))', t);
        EXECUTE format('REVOKE ALL ON public.%I FROM PUBLIC', t);
    END LOOP;
END
$$;

-- 3. The model registry.
GRANT SELECT, INSERT ON training_settings TO fddp_registry;
GRANT UPDATE (enabled, updated_at) ON training_settings TO fddp_registry;
GRANT SELECT ON repair_jobs, repair_model_files TO fddp_registry;
GRANT INSERT (tenant_id, model_id, model_version_id, from_day, to_day, target, costs) ON repair_jobs TO fddp_registry;
GRANT UPDATE (decision, chosen, created_version_id, decided_at) ON repair_jobs TO fddp_registry;

-- 4. The worker: definer functions only.
CREATE FUNCTION repair_claim(p_stale_seconds INTEGER)
RETURNS TABLE (id UUID, tenant_id UUID, model_version_id UUID, from_day DATE, to_day DATE, target TEXT, costs JSONB,
               attempt INTEGER)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
#variable_conflict use_column
DECLARE
    v_stale TIMESTAMPTZ := now() - make_interval(secs => least(greatest(coalesce(p_stale_seconds, 900), 10), 86400));
    v_job   UUID;
BEGIN
    -- Claims are serialized, so two workers never run two jobs of one tenant.
    PERFORM pg_advisory_xact_lock(hashtext('fddp_repair_claim'));
    UPDATE repair_jobs j SET status = 'failed', error_code = 'worker_lost', finished_at = now()
     WHERE j.status = 'running' AND j.heartbeat_at < v_stale AND j.attempt >= 3;
    UPDATE repair_jobs j SET status = 'failed', error_code = 'training_off', finished_at = now()
     WHERE (j.status = 'pending' OR (j.status = 'running' AND j.heartbeat_at < v_stale))
       AND NOT EXISTS (SELECT 1 FROM training_settings s WHERE s.tenant_id = j.tenant_id AND s.enabled);

    SELECT j.id INTO v_job
      FROM repair_jobs j
      JOIN tenants t ON t.id = j.tenant_id AND t.status = 'active'
     WHERE (j.status = 'pending' OR (j.status = 'running' AND j.heartbeat_at < v_stale))
       AND NOT EXISTS (SELECT 1 FROM repair_jobs x WHERE x.tenant_id = j.tenant_id AND x.status = 'running' AND x.id <> j.id)
     ORDER BY j.created_at, j.id
     LIMIT 1;
    IF v_job IS NULL THEN
        RETURN;
    END IF;
    RETURN QUERY
        UPDATE repair_jobs j SET status = 'running', attempt = j.attempt + 1, started_at = now(), heartbeat_at = now()
         WHERE j.id = v_job
        RETURNING j.id, j.tenant_id, j.model_version_id, j.from_day, j.to_day, j.target, j.costs, j.attempt;
END
$$;

CREATE FUNCTION repair_inputs(p_job UUID, p_attempt INTEGER)
RETURNS TABLE (feature_schema JSONB, performance_spec JSONB, raw_archive_days INTEGER)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
    SELECT v.feature_schema, v.performance_spec,
           CASE WHEN jsonb_typeof(t.retention_policy -> 'raw_archive_days') = 'number'
                THEN (t.retention_policy ->> 'raw_archive_days')::integer END
      FROM repair_jobs j
      JOIN model_versions v ON v.id = j.model_version_id AND v.tenant_id = j.tenant_id
      JOIN tenants t ON t.id = j.tenant_id
     WHERE j.id = p_job AND j.attempt = p_attempt AND j.status = 'running'
$$;

-- A tenant that turns the setting off while its job runs stops it here.
CREATE FUNCTION repair_heartbeat(p_job UUID, p_attempt INTEGER)
RETURNS BOOLEAN
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    UPDATE repair_jobs j SET status = 'failed', error_code = 'training_off', finished_at = now()
     WHERE j.id = p_job AND j.attempt = p_attempt AND j.status = 'running'
       AND NOT EXISTS (SELECT 1 FROM training_settings s WHERE s.tenant_id = j.tenant_id AND s.enabled);
    UPDATE repair_jobs SET heartbeat_at = now()
     WHERE id = p_job AND attempt = p_attempt AND status = 'running';
    RETURN FOUND;
END
$$;

CREATE FUNCTION repair_finish(p_job UUID, p_attempt INTEGER, p_result JSONB, p_file BYTEA)
RETURNS BOOLEAN
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_tenant UUID;
BEGIN
    IF NOT repair_heartbeat(p_job, p_attempt) THEN
        RETURN false;
    END IF;
    UPDATE repair_jobs
       SET status = 'completed', result = p_result, finished_at = now(),
           file_expires_at = CASE WHEN p_file IS NOT NULL THEN now() + interval '30 days' END
     WHERE id = p_job AND attempt = p_attempt AND status = 'running'
    RETURNING tenant_id INTO v_tenant;
    IF v_tenant IS NULL THEN
        RETURN false;
    END IF;
    IF p_file IS NOT NULL THEN
        INSERT INTO repair_model_files (job_id, tenant_id, content) VALUES (p_job, v_tenant, p_file);
    END IF;
    RETURN true;
END
$$;

CREATE FUNCTION repair_fail(p_job UUID, p_attempt INTEGER, p_error_code TEXT)
RETURNS BOOLEAN
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    IF p_error_code IS NULL THEN
        RAISE EXCEPTION 'repair_fail: an error code is required' USING ERRCODE = '22023';
    END IF;
    UPDATE repair_jobs SET status = 'failed', error_code = p_error_code, finished_at = now()
     WHERE id = p_job AND attempt = p_attempt AND status = 'running';
    RETURN FOUND;
END
$$;

CREATE FUNCTION repair_purge()
RETURNS INTEGER
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    n INTEGER;
BEGIN
    DELETE FROM repair_model_files f USING repair_jobs j
     WHERE j.id = f.job_id
       AND (j.file_expires_at <= now() OR j.decision = 'rejected' OR j.chosen = 'quick_fix');
    GET DIAGNOSTICS n = ROW_COUNT;
    RETURN n;
END
$$;

REVOKE ALL ON FUNCTION repair_claim(INTEGER), repair_inputs(UUID, INTEGER), repair_heartbeat(UUID, INTEGER),
                       repair_finish(UUID, INTEGER, JSONB, BYTEA), repair_fail(UUID, INTEGER, TEXT),
                       repair_purge() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION repair_claim(INTEGER), repair_inputs(UUID, INTEGER), repair_heartbeat(UUID, INTEGER),
                          repair_finish(UUID, INTEGER, JSONB, BYTEA), repair_fail(UUID, INTEGER, TEXT),
                          repair_purge() TO fddp_repair;

-- Self-check.
DO $$
DECLARE
    t TEXT;
BEGIN
    FOR t IN SELECT c.relname FROM pg_class c
              WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'v', 'S')
                AND CASE WHEN c.relkind = 'S' THEN has_sequence_privilege('fddp_repair', c.oid, 'USAGE, SELECT, UPDATE')
                         ELSE has_table_privilege('fddp_repair', c.oid, 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER')
                              OR has_any_column_privilege('fddp_repair', c.oid, 'SELECT, INSERT, UPDATE, REFERENCES') END LOOP
        RAISE EXCEPTION '0042: fddp_repair holds a privilege on %', t;
    END LOOP;
    IF has_table_privilege('fddp_registry', 'repair_jobs', 'INSERT, UPDATE, DELETE, TRUNCATE')
       OR has_column_privilege('fddp_registry', 'repair_jobs', 'status', 'INSERT, UPDATE')
       OR has_column_privilege('fddp_registry', 'repair_jobs', 'result', 'INSERT, UPDATE')
       OR has_table_privilege('fddp_registry', 'repair_model_files', 'INSERT, UPDATE, DELETE, TRUNCATE')
       OR has_any_column_privilege('fddp_registry', 'repair_model_files', 'INSERT, UPDATE')
       OR has_table_privilege('fddp_registry', 'training_settings', 'DELETE, TRUNCATE') THEN
        RAISE EXCEPTION '0042: fddp_registry has a privilege it must not have';
    END IF;
    IF has_function_privilege('public', 'repair_claim(integer)', 'EXECUTE')
       OR has_function_privilege('fddp_registry', 'repair_claim(integer)', 'EXECUTE') THEN
        RAISE EXCEPTION '0042: the repair functions are executable by more than fddp_repair';
    END IF;
END
$$;

COMMIT;
