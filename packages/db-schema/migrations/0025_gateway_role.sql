-- 0025_gateway_role.sql
--
-- Task 23 (API Gateway, ADR-0013; owner decisions G1–G5, 2026-12-12).
--
-- The gateway's auth service (apps/api-gateway) authenticates every public
-- request before Envoy forwards it, with the same frozen authenticators as
-- the services (packages/auth-middleware). It therefore needs exactly what
-- those authenticators read, under its own login (Task 22 rule: one login
-- per service, ADR-0012):
--
--   * EXECUTE on lookup_api_key_by_hash(TEXT) (0015/0021, SECURITY DEFINER):
--     API-key verification;
--   * SELECT on tenants: the active-tenant guard reads the tenant's status
--     under the tenant_isolation policy (0013), as the six API services do.
--
-- Nothing else: no other table, no sequence, no write. The role is created
-- without a password (set per environment, out of band) and checked
-- fail-closed as in 0024: an existing fddp_gateway with an unsafe
-- attribute, a role membership or a table it owns stops the migration before
-- any change. Additive: 0001–0024 untouched; fddp_app unchanged.
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

DO $$
DECLARE
    r pg_roles%ROWTYPE;
BEGIN
    SELECT * INTO r FROM pg_roles WHERE rolname = 'fddp_gateway';
    IF NOT FOUND THEN
        CREATE ROLE fddp_gateway LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    ELSE
        IF r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
            RAISE EXCEPTION 'fddp_gateway exists with an unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION); refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
            RAISE EXCEPTION 'fddp_gateway is a member of another role; refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_class
                    WHERE relnamespace = 'public'::regnamespace AND relowner = r.oid) THEN
            RAISE EXCEPTION 'fddp_gateway owns a table; refusing to use it';
        END IF;
        IF NOT r.rolcanlogin THEN
            ALTER ROLE fddp_gateway LOGIN;
        END IF;
    END IF;
END
$$;

GRANT SELECT ON tenants TO fddp_gateway;
GRANT EXECUTE ON FUNCTION lookup_api_key_by_hash(TEXT) TO fddp_gateway;

COMMIT;
