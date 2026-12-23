-- 0036_audit_log_api.sql
--
-- Task 36 (ADR-0026; owner decisions D1 "split", D2 "status + download",
-- 2026-12-23; D3-D7 from the EDD and earlier decisions): the audit log API
-- and its export.
--
-- 1. fddp_audit_reader, the audit service's API login: reads the tenant's
--    audit_log_pointers and tenants (the tenant guard), reads and creates
--    audit_exports, writes audit_outbox (the export request is audited).
--    Restrictive tenant-assertion policies on those tables for it: without
--    the gateway's verified tenant it sees and writes nothing.
-- 2. audit_exports: one row per export request (RLS, tenant_isolation).
-- 3. fddp_audit_exporter, the export worker's login: no table privilege;
--    definer functions only (the ADR-0020 worker pattern), each taking the
--    tenant from the stored job, never from the caller:
--      audit_export_claim()                       next pending job, or a job stuck
--                                                 in running for 10 minutes
--      audit_export_rows(job, after_at, after_id, limit)  the job's rows, oldest first
--      audit_export_finish(job, rows, object_key) completed; kept 7 days
--      audit_export_fail(job, error_code)         failed
--      audit_export_expired(limit)                completed jobs past expires_at
--      audit_export_mark_expired(job)             expired (file deleted)
--
-- Fails closed, before any change, on an unsafe pre-existing login; a
-- self-check at the end requires exactly these rights. Requires 0017
-- (audit_log_pointers columns) and 0026.
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

DO $$
DECLARE
    rname TEXT;
    r pg_roles%ROWTYPE;
BEGIN
    IF to_regnamespace('fddp_auth') IS NULL THEN
        RAISE EXCEPTION 'fddp_auth does not exist; apply 0026 first';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM information_schema.columns
                    WHERE table_schema = 'public' AND table_name = 'audit_log_pointers' AND column_name = 'event_id') THEN
        RAISE EXCEPTION 'audit_log_pointers has no event columns; apply 0017 first';
    END IF;
    FOREACH rname IN ARRAY ARRAY['fddp_audit_reader', 'fddp_audit_exporter'] LOOP
        SELECT * INTO r FROM pg_roles WHERE rolname = rname;
        IF NOT FOUND THEN
            EXECUTE format('CREATE ROLE %I LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS', rname);
        ELSE
            IF r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
                RAISE EXCEPTION '% exists with an unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION); refusing to use it', rname;
            END IF;
            IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
                RAISE EXCEPTION '% is a member of another role; refusing to use it', rname;
            END IF;
            IF EXISTS (SELECT 1 FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relowner = r.oid) THEN
                RAISE EXCEPTION '% owns a table; refusing to use it', rname;
            END IF;
            IF NOT r.rolcanlogin THEN
                EXECUTE format('ALTER ROLE %I LOGIN', rname);
            END IF;
        END IF;
    END LOOP;
END
$$;

-- 2. Export requests.
CREATE TABLE audit_exports (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id    UUID NOT NULL REFERENCES tenants(id),
    requested_by TEXT NOT NULL CHECK (length(requested_by) BETWEEN 1 AND 255),
    filters      JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(filters) = 'object'),
    status       TEXT NOT NULL DEFAULT 'pending'
                 CHECK (status IN ('pending', 'running', 'completed', 'failed', 'expired')),
    row_count    INTEGER CHECK (row_count IS NULL OR row_count >= 0),
    object_key   TEXT,
    error_code   TEXT CHECK (error_code IS NULL OR error_code ~ '^[a-z_]{1,40}$'),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at   TIMESTAMPTZ,
    finished_at  TIMESTAMPTZ,
    expires_at   TIMESTAMPTZ
);
CREATE INDEX idx_audit_exports_tenant_created ON audit_exports (tenant_id, created_at DESC);
CREATE INDEX idx_audit_exports_pending ON audit_exports (created_at) WHERE status IN ('pending', 'running');
ALTER TABLE audit_exports ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON audit_exports
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
-- The audit list's newest-first order per tenant.
CREATE INDEX IF NOT EXISTS idx_audit_log_pointers_tenant_newest ON audit_log_pointers (tenant_id, created_at DESC, id DESC);

-- 1. The API login.
GRANT SELECT ON audit_log_pointers, tenants TO fddp_audit_reader;
GRANT SELECT, INSERT ON audit_exports TO fddp_audit_reader;
GRANT INSERT ON audit_outbox TO fddp_audit_reader;
GRANT USAGE ON SEQUENCE audit_outbox_seq_seq TO fddp_audit_reader;
CREATE POLICY audit_outbox_insert_audit_reader ON audit_outbox FOR INSERT TO fddp_audit_reader
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
GRANT USAGE ON SCHEMA fddp_auth TO fddp_audit_reader;
GRANT EXECUTE ON FUNCTION fddp_auth.begin_tenant(TEXT), fddp_auth.current_tenant() TO fddp_audit_reader;
DO $$
DECLARE
    t   TEXT;
    col TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['audit_log_pointers', 'tenants', 'audit_exports', 'audit_outbox'] LOOP
        col := CASE WHEN t = 'tenants' THEN 'id' ELSE 'tenant_id' END;
        EXECUTE format('CREATE POLICY tenant_assertion_audit_reader ON public.%I AS RESTRICTIVE FOR ALL TO fddp_audit_reader
                          USING (%I = (SELECT fddp_auth.current_tenant()))
                          WITH CHECK (%I = (SELECT fddp_auth.current_tenant()))', t, col, col);
    END LOOP;
END
$$;

-- 3. The export worker: definer functions only.
CREATE FUNCTION audit_export_claim()
RETURNS TABLE (id UUID, tenant_id UUID, filters JSONB)
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
    UPDATE audit_exports e SET status = 'running', started_at = now()
     WHERE e.id = (SELECT x.id FROM audit_exports x
                    WHERE x.status = 'pending' OR (x.status = 'running' AND x.started_at < now() - interval '10 minutes')
                    ORDER BY x.created_at, x.id
                    FOR UPDATE SKIP LOCKED
                    LIMIT 1)
    RETURNING e.id, e.tenant_id, e.filters
$$;

-- The job's rows, oldest first (created_at, id), with the job's own filters
-- and tenant. Only while the job is running.
CREATE FUNCTION audit_export_rows(p_job UUID, p_after_at TIMESTAMPTZ, p_after_id UUID, p_limit INTEGER)
RETURNS TABLE (id UUID, event_id UUID, tenant_id UUID, action TEXT, resource_type TEXT, resource_id TEXT,
               summary TEXT, actor_id UUID, actor_subject TEXT, actor_type TEXT, event_ref TEXT,
               payload_sha256 TEXT, occurred_at TIMESTAMPTZ, created_at TIMESTAMPTZ)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
    SELECT p.id, p.event_id, p.tenant_id, p.action, p.resource_type, p.resource_id, p.summary, p.actor_id,
           p.actor_subject, p.actor_type, p.event_ref, p.payload_sha256, p.occurred_at, p.created_at
      FROM audit_exports e
      JOIN audit_log_pointers p ON p.tenant_id = e.tenant_id
     WHERE e.id = p_job AND e.status = 'running'
       AND (e.filters->>'from' IS NULL OR p.created_at >= (e.filters->>'from')::timestamptz)
       AND (e.filters->>'to' IS NULL OR p.created_at < (e.filters->>'to')::timestamptz)
       AND (e.filters->>'action' IS NULL OR p.action = e.filters->>'action')
       AND (e.filters->>'resource_type' IS NULL OR p.resource_type = e.filters->>'resource_type')
       AND (e.filters->>'resource_id' IS NULL OR p.resource_id = e.filters->>'resource_id')
       AND (p_after_at IS NULL OR (p.created_at, p.id) > (p_after_at, p_after_id))
     ORDER BY p.created_at, p.id
     LIMIT least(greatest(p_limit, 1), 1000)
$$;

CREATE FUNCTION audit_export_finish(p_job UUID, p_rows INTEGER, p_object_key TEXT)
RETURNS BOOLEAN
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    UPDATE audit_exports SET status = 'completed', row_count = p_rows, object_key = p_object_key,
           finished_at = now(), expires_at = now() + interval '7 days'
     WHERE id = p_job AND status = 'running';
    RETURN FOUND;
END
$$;

CREATE FUNCTION audit_export_fail(p_job UUID, p_error_code TEXT)
RETURNS BOOLEAN
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    UPDATE audit_exports SET status = 'failed', error_code = p_error_code, finished_at = now()
     WHERE id = p_job AND status = 'running';
    RETURN FOUND;
END
$$;

CREATE FUNCTION audit_export_expired(p_limit INTEGER)
RETURNS TABLE (id UUID, object_key TEXT)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
    SELECT e.id, e.object_key FROM audit_exports e
     WHERE e.status = 'completed' AND e.expires_at <= now()
     ORDER BY e.expires_at, e.id
     LIMIT least(greatest(p_limit, 1), 1000)
$$;

CREATE FUNCTION audit_export_mark_expired(p_job UUID)
RETURNS BOOLEAN
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    UPDATE audit_exports SET status = 'expired', object_key = NULL
     WHERE id = p_job AND status = 'completed' AND expires_at <= now();
    RETURN FOUND;
END
$$;

REVOKE ALL ON FUNCTION audit_export_claim(), audit_export_rows(UUID, TIMESTAMPTZ, UUID, INTEGER),
                       audit_export_finish(UUID, INTEGER, TEXT), audit_export_fail(UUID, TEXT),
                       audit_export_expired(INTEGER), audit_export_mark_expired(UUID) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION audit_export_claim(), audit_export_rows(UUID, TIMESTAMPTZ, UUID, INTEGER),
                          audit_export_finish(UUID, INTEGER, TEXT), audit_export_fail(UUID, TEXT),
                          audit_export_expired(INTEGER), audit_export_mark_expired(UUID) TO fddp_audit_exporter;

-- ---- Self-check ----
DO $$
DECLARE
    t TEXT;
BEGIN
    FOR t IN SELECT c.relname FROM pg_class c
              WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'v', 'S')
                AND CASE WHEN c.relkind = 'S' THEN has_sequence_privilege('fddp_audit_exporter', c.oid, 'USAGE, SELECT, UPDATE')
                         ELSE has_table_privilege('fddp_audit_exporter', c.oid, 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER') END LOOP
        RAISE EXCEPTION '0036: fddp_audit_exporter holds a privilege on %', t;
    END LOOP;
    FOR t IN SELECT c.relname FROM pg_class c
              WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'v')
                AND has_table_privilege('fddp_audit_reader', c.oid, 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER') LOOP
        IF t NOT IN ('audit_log_pointers', 'tenants', 'audit_exports', 'audit_outbox') THEN
            RAISE EXCEPTION '0036: fddp_audit_reader holds a privilege on %', t;
        END IF;
    END LOOP;
    IF has_table_privilege('fddp_audit_reader', 'audit_log_pointers', 'INSERT, UPDATE, DELETE, TRUNCATE')
       OR has_table_privilege('fddp_audit_reader', 'audit_exports', 'UPDATE, DELETE, TRUNCATE')
       OR has_any_column_privilege('fddp_audit_reader', 'audit_exports', 'UPDATE')
       OR has_table_privilege('fddp_audit_reader', 'tenants', 'INSERT, UPDATE, DELETE, TRUNCATE')
       OR has_any_column_privilege('fddp_audit_reader', 'tenants', 'UPDATE')
       OR has_table_privilege('fddp_audit_reader', 'audit_outbox', 'SELECT, UPDATE, DELETE, TRUNCATE') THEN
        RAISE EXCEPTION '0036: fddp_audit_reader has a write privilege it must not have';
    END IF;
    IF has_function_privilege('public', 'audit_export_claim()', 'EXECUTE')
       OR has_function_privilege('fddp_audit_reader', 'audit_export_claim()', 'EXECUTE') THEN
        RAISE EXCEPTION '0036: the export functions are executable by more than fddp_audit_exporter';
    END IF;
END
$$;

COMMIT;
