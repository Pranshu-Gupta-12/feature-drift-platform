-- 0043_platform_health.sql
--
-- Task 42 (ADR-0040; owner decision M8, 2026-12-25): what the operator's Health
-- page asks the database.
--
-- fddp_health, the login of workers/platform-health: no table privilege; two
-- definer functions that only read (the ADR-0020 worker pattern). It sees how
-- long the oldest waiting job of each kind has waited, over all tenants, and
-- the tenants' names; no prediction, no address, no alert.
--      health_waiting_jobs()   per kind of job that nobody has started, how long
--                              the oldest has waited; 0 when none waits. The
--                              jobs of a suspended tenant wait on purpose and
--                              do not count
--      health_workspaces()     tenant ids and names, for the warnings
--
-- One partial index, so that the question every 15 seconds does not read every
-- message ever sent. No table, column or policy change.
--
-- Fails closed, before any change, on an unsafe pre-existing login; a self-check
-- at the end requires exactly these rights. Requires 0042.
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

DO $$
DECLARE
    r pg_roles%ROWTYPE;
BEGIN
    IF to_regclass('public.repair_jobs') IS NULL THEN
        RAISE EXCEPTION 'repair_jobs does not exist; apply 0042 first';
    END IF;
    SELECT * INTO r FROM pg_roles WHERE rolname = 'fddp_health';
    IF NOT FOUND THEN
        CREATE ROLE fddp_health LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    ELSE
        IF r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
            RAISE EXCEPTION 'fddp_health exists with an unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION); refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
            RAISE EXCEPTION 'fddp_health is a member of another role; refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relowner = r.oid) THEN
            RAISE EXCEPTION 'fddp_health owns a table; refusing to use it';
        END IF;
        IF NOT r.rolcanlogin THEN
            ALTER ROLE fddp_health LOGIN;
        END IF;
    END IF;
END
$$;

CREATE INDEX idx_notification_dispatches_email_waiting ON notification_dispatches (created_at)
    WHERE channel_type = 'email' AND status IN ('pending', 'in_flight');

CREATE FUNCTION health_waiting_jobs()
RETURNS TABLE (kind TEXT, oldest_seconds DOUBLE PRECISION)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
    WITH job (kind, tenant_id, created_at) AS (
        SELECT 'baseline', tenant_id, created_at FROM baselines WHERE stats_status = 'pending' AND type = 'static'
        UNION ALL SELECT 'upload', tenant_id, created_at FROM batch_upload_jobs WHERE status = 'pending'
        UNION ALL SELECT 'repair', tenant_id, created_at FROM repair_jobs WHERE status = 'pending'
        UNION ALL SELECT 'reprocess', tenant_id, created_at FROM reprocess_jobs WHERE status = 'pending'
        UNION ALL SELECT 'drift_export', tenant_id, created_at FROM drift_exports WHERE status = 'pending'
        UNION ALL SELECT 'activity_export', tenant_id, created_at FROM audit_exports WHERE status = 'pending'
        UNION ALL SELECT 'alert', tenant_id, created_at FROM alert_event_outbox
                   WHERE published_at IS NULL AND quarantined_at IS NULL
        UNION ALL SELECT 'alert_email', tenant_id, created_at FROM notification_dispatches
                   WHERE channel_type = 'email' AND status IN ('pending', 'in_flight')
    )
    SELECT k.kind, coalesce(extract(epoch FROM now() - min(j.created_at) FILTER (WHERE t.id IS NOT NULL)), 0)::double precision
      FROM unnest(ARRAY['baseline', 'upload', 'repair', 'reprocess', 'drift_export', 'activity_export', 'alert', 'alert_email']) AS k(kind)
      LEFT JOIN job j ON j.kind = k.kind
      LEFT JOIN tenants t ON t.id = j.tenant_id AND t.status = 'active'
     GROUP BY k.kind
$$;

CREATE FUNCTION health_workspaces()
RETURNS TABLE (id UUID, name TEXT)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
    SELECT t.id, t.name FROM tenants t
$$;

REVOKE ALL ON FUNCTION health_waiting_jobs(), health_workspaces() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION health_waiting_jobs(), health_workspaces() TO fddp_health;

-- Self-check.
DO $$
DECLARE
    t TEXT;
    f TEXT;
BEGIN
    FOR t IN SELECT c.relname FROM pg_class c
              WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'v', 'S')
                AND CASE WHEN c.relkind = 'S' THEN has_sequence_privilege('fddp_health', c.oid, 'USAGE, SELECT, UPDATE')
                         ELSE has_table_privilege('fddp_health', c.oid, 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER')
                              OR has_any_column_privilege('fddp_health', c.oid, 'SELECT, INSERT, UPDATE, REFERENCES') END LOOP
        RAISE EXCEPTION '0043: fddp_health holds a privilege on %', t;
    END LOOP;
    FOREACH f IN ARRAY ARRAY['health_waiting_jobs()', 'health_workspaces()'] LOOP
        IF has_function_privilege('public', f, 'EXECUTE') THEN
            RAISE EXCEPTION '0043: % is executable by everyone', f;
        END IF;
    END LOOP;
END
$$;

COMMIT;
