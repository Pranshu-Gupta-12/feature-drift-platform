-- 0041_drift_exports.sql
--
-- Task 39C (ADR-0031; owner decision G3 "results only", 2026-12-24; the rest
-- from the EDD and earlier decisions): downloads of drift results, OLTP side.
--
-- 1. drift_exports: one row per export request (RLS; tenant_isolation and the
--    restrictive tenant_assertion policy of every request-path table).
-- 2. fddp_query, the query service's API login, additionally reads the
--    tenant's drift_exports, creates them (the request columns only) and
--    writes audit_outbox (the request is audited). It cannot change a job.
-- 3. fddp_drift_exporter, the export worker's login: no table privilege;
--    definer functions only (the ADR-0020 worker pattern). The tenant and the
--    model version come from the stored job, never from the caller:
--      drift_export_claim(stale_seconds)  next pending job of an active tenant,
--                                         or one running longer than that; the
--                                         attempt number fences off a worker
--                                         that was thought dead; a job lost by
--                                         5 workers is failed (worker_lost)
--      drift_export_finish(job, attempt, rows, object_key)  completed; 7 days
--      drift_export_fail(job, attempt, error_code)          failed
--      drift_export_expired(limit)        completed jobs past expires_at
--      drift_export_mark_expired(job)     expired (its file is deleted)
--
-- Fails closed, before any change, on an unsafe pre-existing login; a
-- self-check at the end requires exactly these rights. Requires 0024 and
-- 0026. The results are read through timeseries/0010.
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
    IF to_regrole('fddp_query') IS NULL THEN
        RAISE EXCEPTION 'fddp_query does not exist; apply 0024 first';
    END IF;
    SELECT * INTO r FROM pg_roles WHERE rolname = 'fddp_drift_exporter';
    IF NOT FOUND THEN
        CREATE ROLE fddp_drift_exporter LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    ELSE
        IF r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
            RAISE EXCEPTION 'fddp_drift_exporter exists with an unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION); refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
            RAISE EXCEPTION 'fddp_drift_exporter is a member of another role; refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relowner = r.oid) THEN
            RAISE EXCEPTION 'fddp_drift_exporter owns a table; refusing to use it';
        END IF;
        IF NOT r.rolcanlogin THEN
            ALTER ROLE fddp_drift_exporter LOGIN;
        END IF;
    END IF;
END
$$;

-- 1. The jobs.
CREATE TABLE drift_exports (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id        UUID NOT NULL REFERENCES tenants(id),
    model_version_id UUID NOT NULL REFERENCES model_versions(id),
    requested_by     TEXT NOT NULL CHECK (length(requested_by) BETWEEN 1 AND 255),
    resolution       TEXT NOT NULL CHECK (resolution IN ('1h', '1d')),
    from_day         DATE NOT NULL,
    to_day           DATE NOT NULL,
    feature_names    TEXT[] CHECK (feature_names IS NULL OR cardinality(feature_names) BETWEEN 1 AND 50),
    metric_types     TEXT[] CHECK (metric_types IS NULL OR cardinality(metric_types) BETWEEN 1 AND 50),
    status           TEXT NOT NULL DEFAULT 'pending'
                     CHECK (status IN ('pending', 'running', 'completed', 'failed', 'expired')),
    attempt          INTEGER NOT NULL DEFAULT 0,
    row_count        INTEGER CHECK (row_count IS NULL OR row_count >= 0),
    object_key       TEXT,
    error_code       TEXT CHECK (error_code IS NULL OR error_code ~ '^[a-z_]{1,40}$'),
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at       TIMESTAMPTZ,
    finished_at      TIMESTAMPTZ,
    expires_at       TIMESTAMPTZ,
    CHECK (to_day >= from_day AND to_day - from_day <= 365),
    CHECK ((status IN ('pending', 'running')) = (finished_at IS NULL)),
    CHECK ((status = 'completed') = (object_key IS NOT NULL)),
    CHECK ((status = 'failed') = (error_code IS NOT NULL))
);
CREATE INDEX idx_drift_exports_open ON drift_exports (created_at, id) WHERE status IN ('pending', 'running');
CREATE INDEX idx_drift_exports_tenant_open ON drift_exports (tenant_id) WHERE status IN ('pending', 'running');
CREATE INDEX idx_drift_exports_expiry ON drift_exports (expires_at) WHERE status = 'completed';

ALTER TABLE drift_exports ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON drift_exports
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY tenant_assertion ON drift_exports AS RESTRICTIVE FOR ALL
    TO fddp_registry, fddp_ingestion, fddp_baseline, fddp_query, fddp_alert_rules, fddp_notification
    USING (tenant_id = (SELECT fddp_auth.current_tenant()))
    WITH CHECK (tenant_id = (SELECT fddp_auth.current_tenant()));
REVOKE ALL ON drift_exports FROM PUBLIC;

-- 2. The API login. audit_outbox already has 0026's tenant_assertion for it.
GRANT SELECT ON drift_exports TO fddp_query;
GRANT INSERT (tenant_id, model_version_id, requested_by, resolution, from_day, to_day, feature_names, metric_types)
    ON drift_exports TO fddp_query;
GRANT INSERT ON audit_outbox TO fddp_query;
GRANT USAGE ON SEQUENCE audit_outbox_seq_seq TO fddp_query;
CREATE POLICY audit_outbox_insert_query ON audit_outbox FOR INSERT TO fddp_query
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

-- 3. The worker: definer functions only.
CREATE FUNCTION drift_export_claim(p_stale_seconds INTEGER)
RETURNS TABLE (id UUID, tenant_id UUID, model_version_id UUID, resolution TEXT, from_day DATE, to_day DATE,
               feature_names TEXT[], metric_types TEXT[], attempt INTEGER)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
#variable_conflict use_column
DECLARE
    v_stale TIMESTAMPTZ := now() - make_interval(secs => least(greatest(coalesce(p_stale_seconds, 600), 10), 3600));
    v_job   UUID;
BEGIN
    UPDATE drift_exports e SET status = 'failed', error_code = 'worker_lost', finished_at = now()
     WHERE e.status = 'running' AND e.started_at < v_stale AND e.attempt >= 5;

    SELECT e.id INTO v_job
      FROM drift_exports e
      JOIN tenants t ON t.id = e.tenant_id AND t.status = 'active'
     WHERE e.status = 'pending' OR (e.status = 'running' AND e.started_at < v_stale)
     ORDER BY e.created_at, e.id
     LIMIT 1
       FOR UPDATE OF e SKIP LOCKED;
    IF v_job IS NULL THEN
        RETURN;
    END IF;
    RETURN QUERY
        UPDATE drift_exports e SET status = 'running', started_at = now(), attempt = e.attempt + 1
         WHERE e.id = v_job
        RETURNING e.id, e.tenant_id, e.model_version_id, e.resolution, e.from_day, e.to_day,
                  e.feature_names, e.metric_types, e.attempt;
END
$$;

CREATE FUNCTION drift_export_finish(p_job UUID, p_attempt INTEGER, p_rows INTEGER, p_object_key TEXT)
RETURNS BOOLEAN
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    UPDATE drift_exports SET status = 'completed', row_count = p_rows, object_key = p_object_key,
           finished_at = now(), expires_at = now() + interval '7 days'
     WHERE id = p_job AND attempt = p_attempt AND status = 'running';
    RETURN FOUND;
END
$$;

CREATE FUNCTION drift_export_fail(p_job UUID, p_attempt INTEGER, p_error_code TEXT)
RETURNS BOOLEAN
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    UPDATE drift_exports SET status = 'failed', error_code = p_error_code, finished_at = now()
     WHERE id = p_job AND attempt = p_attempt AND status = 'running';
    RETURN FOUND;
END
$$;

CREATE FUNCTION drift_export_expired(p_limit INTEGER)
RETURNS TABLE (id UUID, object_key TEXT)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
    SELECT e.id, e.object_key FROM drift_exports e
     WHERE e.status = 'completed' AND e.expires_at <= now()
     ORDER BY e.expires_at, e.id
     LIMIT least(greatest(p_limit, 1), 1000)
$$;

CREATE FUNCTION drift_export_mark_expired(p_job UUID)
RETURNS BOOLEAN
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    UPDATE drift_exports SET status = 'expired', object_key = NULL
     WHERE id = p_job AND status = 'completed' AND expires_at <= now();
    RETURN FOUND;
END
$$;

REVOKE ALL ON FUNCTION drift_export_claim(INTEGER), drift_export_finish(UUID, INTEGER, INTEGER, TEXT),
                       drift_export_fail(UUID, INTEGER, TEXT), drift_export_expired(INTEGER),
                       drift_export_mark_expired(UUID) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION drift_export_claim(INTEGER), drift_export_finish(UUID, INTEGER, INTEGER, TEXT),
                          drift_export_fail(UUID, INTEGER, TEXT), drift_export_expired(INTEGER),
                          drift_export_mark_expired(UUID) TO fddp_drift_exporter;

-- Self-check.
DO $$
DECLARE
    t TEXT;
BEGIN
    FOR t IN SELECT c.relname FROM pg_class c
              WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'v', 'S')
                AND CASE WHEN c.relkind = 'S' THEN has_sequence_privilege('fddp_drift_exporter', c.oid, 'USAGE, SELECT, UPDATE')
                         ELSE has_table_privilege('fddp_drift_exporter', c.oid, 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER')
                              OR has_any_column_privilege('fddp_drift_exporter', c.oid, 'SELECT, INSERT, UPDATE, REFERENCES') END LOOP
        RAISE EXCEPTION '0041: fddp_drift_exporter holds a privilege on %', t;
    END LOOP;
    IF has_table_privilege('fddp_query', 'drift_exports', 'INSERT, UPDATE, DELETE, TRUNCATE')
       OR has_any_column_privilege('fddp_query', 'drift_exports', 'UPDATE')
       OR has_column_privilege('fddp_query', 'drift_exports', 'status', 'INSERT')
       OR has_table_privilege('fddp_query', 'audit_outbox', 'SELECT, UPDATE, DELETE, TRUNCATE') THEN
        RAISE EXCEPTION '0041: fddp_query has a privilege it must not have';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_policy WHERE polrelid = 'audit_outbox'::regclass AND polname = 'tenant_assertion'
                    AND NOT polpermissive AND to_regrole('fddp_query')::oid = ANY (polroles)) THEN
        RAISE EXCEPTION '0041: audit_outbox does not require the verified tenant from fddp_query';
    END IF;
    IF has_function_privilege('public', 'drift_export_claim(integer)', 'EXECUTE')
       OR has_function_privilege('fddp_query', 'drift_export_claim(integer)', 'EXECUTE') THEN
        RAISE EXCEPTION '0041: the export functions are executable by more than fddp_drift_exporter';
    END IF;
END
$$;

COMMIT;
