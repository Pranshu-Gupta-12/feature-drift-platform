-- 0027_batch_worker.sql
--
-- Task 26 (ADR-0016; EDD Phase 4, owner decisions B1-B4 and B8,
-- 2026-12-15): the OLTP side of the nightly batch worker
-- (workers/batch-worker).
--
-- 1. The worker's own login, fddp_batch (one login per worker, ADR-0012),
--    created without a password and checked fail-closed as in 0024: an
--    existing role with an unsafe attribute, a role membership or an owned
--    table stops the migration before any change.
-- 2. It reads the baseline statistics the stream worker uses (the newest
--    baseline of a model version with computed_stats), under the existing
--    tenant_isolation policy (app.tenant_id; workers are not cut over to
--    tenant assertions, ADR-0015).
-- 3. list_batch_targets(): the active tenants' model versions that have a
--    baseline with statistics, i.e. what the nightly job can recompute. A
--    SECURITY DEFINER function, the 0022 pattern: it runs before any tenant
--    is known.
--
-- Additive: no existing table, policy or grant changes.
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

DO $$
DECLARE
    r pg_roles%ROWTYPE;
BEGIN
    SELECT * INTO r FROM pg_roles WHERE rolname = 'fddp_batch';
    IF NOT FOUND THEN
        CREATE ROLE fddp_batch LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    ELSE
        IF r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
            RAISE EXCEPTION 'fddp_batch exists with an unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION); refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
            RAISE EXCEPTION 'fddp_batch is a member of another role; refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relowner = r.oid) THEN
            RAISE EXCEPTION 'fddp_batch owns a table; refusing to use it';
        END IF;
        IF NOT r.rolcanlogin THEN
            ALTER ROLE fddp_batch LOGIN;
        END IF;
    END IF;
END
$$;

-- The baseline selection of the stream worker (newest with statistics).
GRANT SELECT (id, tenant_id, model_version_id, computed_stats, created_at) ON baselines TO fddp_batch;

CREATE FUNCTION list_batch_targets()
RETURNS TABLE (
    tenant_id        UUID,
    model_version_id UUID
)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT DISTINCT baselines.tenant_id, baselines.model_version_id
    FROM baselines
    JOIN tenants ON tenants.id = baselines.tenant_id
    WHERE baselines.computed_stats IS NOT NULL
      AND tenants.status = 'active'
    ORDER BY 1, 2;
$$;
REVOKE ALL ON FUNCTION list_batch_targets() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION list_batch_targets() TO fddp_batch;

COMMIT;
