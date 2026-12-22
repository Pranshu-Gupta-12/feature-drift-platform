-- 0035_tenant_settings_api_keys.sql
--
-- Task 35 (ADR-0025; owner decision K1 "24 hours", 2026-12-22; K2-K6 from
-- the EDD and earlier decisions): workspace settings and API keys. The Tenant
-- & RBAC service (fddp_rbac, 0034) serves GET/PATCH /v1/tenant and
-- POST /v1/api-keys, POST /v1/api-keys/{id}/rotate, DELETE /v1/api-keys/{id}.
--
-- 1. fddp_rbac may change a tenant's name and retention_policy only (tier,
--    region and status stay with operators).
-- 2. fddp_rbac may read and create api_keys and set revoked_at only (a
--    rotation sets the old key's revoked_at to the end of the window; a
--    revocation to now). No DELETE: a key row is kept for the audit trail.
-- 3. api_keys gets 0026's restrictive tenant-assertion policy for fddp_rbac.
--
-- Additive: grants and one policy for the existing login fddp_rbac only; no
-- table, column or function change. Fails closed, before any change, when
-- fddp_rbac is missing or unsafe; a self-check requires exactly these rights.
-- Requires 0034.
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

DO $$
DECLARE
    r pg_roles%ROWTYPE;
BEGIN
    SELECT * INTO r FROM pg_roles WHERE rolname = 'fddp_rbac';
    IF NOT FOUND THEN
        RAISE EXCEPTION 'fddp_rbac does not exist; apply 0034 first';
    END IF;
    IF r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
        RAISE EXCEPTION 'fddp_rbac exists with an unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION); refusing to use it';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
        RAISE EXCEPTION 'fddp_rbac is a member of another role; refusing to use it';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relowner = r.oid) THEN
        RAISE EXCEPTION 'fddp_rbac owns a table; refusing to use it';
    END IF;
    IF NOT (SELECT relrowsecurity FROM pg_class WHERE oid = 'public.api_keys'::regclass) THEN
        RAISE EXCEPTION 'api_keys has row-level security off';
    END IF;
END
$$;

GRANT UPDATE (name, retention_policy) ON tenants TO fddp_rbac;
GRANT SELECT, INSERT ON api_keys TO fddp_rbac;
GRANT UPDATE (revoked_at) ON api_keys TO fddp_rbac;
CREATE POLICY tenant_assertion_rbac ON api_keys AS RESTRICTIVE FOR ALL TO fddp_rbac
    USING (tenant_id = (SELECT fddp_auth.current_tenant()))
    WITH CHECK (tenant_id = (SELECT fddp_auth.current_tenant()));

-- ---- Self-check ----
DO $$
DECLARE
    c TEXT;
    t TEXT;
BEGIN
    FOR t IN SELECT c2.relname FROM pg_class c2
              WHERE c2.relnamespace = 'public'::regnamespace AND c2.relkind IN ('r', 'p', 'v')
                AND has_table_privilege('fddp_rbac', c2.oid, 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER') LOOP
        IF t NOT IN ('tenants', 'users', 'audit_outbox', 'api_keys') THEN
            RAISE EXCEPTION '0035: fddp_rbac holds a privilege on %', t;
        END IF;
    END LOOP;
    FOR c IN SELECT column_name FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'tenants' LOOP
        IF has_column_privilege('fddp_rbac', 'tenants', c, 'UPDATE') <> (c IN ('name', 'retention_policy')) THEN
            RAISE EXCEPTION '0035: fddp_rbac has the wrong UPDATE privilege on tenants.%', c;
        END IF;
    END LOOP;
    FOR c IN SELECT column_name FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'api_keys' LOOP
        IF has_column_privilege('fddp_rbac', 'api_keys', c, 'UPDATE') <> (c = 'revoked_at') THEN
            RAISE EXCEPTION '0035: fddp_rbac has the wrong UPDATE privilege on api_keys.%', c;
        END IF;
    END LOOP;
    IF has_table_privilege('fddp_rbac', 'tenants', 'INSERT, UPDATE, DELETE, TRUNCATE')
       OR has_table_privilege('fddp_rbac', 'api_keys', 'UPDATE, DELETE, TRUNCATE')
       OR NOT has_table_privilege('fddp_rbac', 'api_keys', 'SELECT')
       OR NOT has_table_privilege('fddp_rbac', 'api_keys', 'INSERT') THEN
        RAISE EXCEPTION '0035: fddp_rbac has the wrong table privileges on tenants or api_keys';
    END IF;
END
$$;

COMMIT;
