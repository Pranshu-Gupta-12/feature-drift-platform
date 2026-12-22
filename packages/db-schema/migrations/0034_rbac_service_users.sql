-- 0034_rbac_service_users.sql
--
-- Task 34 (ADR-0024; owner decision U1 "own workspace", 2026-12-21; U2-U6
-- from the EDD, ADR-0014 and the handoff): accounts and sign-up.
-- The Tenant & RBAC service (apps/rbac-service, EDD §12) owns the users
-- table: invite, change role, remove (EDD §24), and the gateway's sign-in
-- lookup. Keycloak keeps the login and the password; this database keeps
-- who belongs to which tenant with which role (no password column).
--
-- 1. A new login, fddp_rbac, created or checked fail-closed as in 0024.
--    Table rights: SELECT on tenants (the tenant guard); SELECT, INSERT,
--    DELETE and UPDATE of role only on users; audit_outbox INSERT. Every
--    table it touches gets 0026's restrictive tenant-assertion policy for
--    it, so without the gateway's verified tenant it sees and writes no row.
-- 2. users.last_sign_in_at: which membership a person signed in to last
--    (one Keycloak login may be a user of several tenants, 0021).
-- 3. One SECURITY DEFINER function, rbac_sign_in(subject, email,
--    email_verified, tenant_name), for the step that has no tenant yet:
--    a pending invite for the verified email is linked first (oldest
--    invite); else the person's membership used last; else a new tenant
--    with the person as its owner (U1). EXECUTE for fddp_rbac only.
--
-- Additive: one new login, one nullable column, one function, grants and
-- policies for the new login only. Fails closed, before any change, on an
-- unsafe pre-existing fddp_rbac; a self-check at the end requires exactly
-- these privileges. Requires 0021 (per-tenant SSO subjects) and 0026.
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
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'users_tenant_id_sso_subject_key') THEN
        RAISE EXCEPTION 'users has no per-tenant SSO subject key; apply 0021 first';
    END IF;
    SELECT * INTO r FROM pg_roles WHERE rolname = 'fddp_rbac';
    IF NOT FOUND THEN
        CREATE ROLE fddp_rbac LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    ELSE
        IF r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
            RAISE EXCEPTION 'fddp_rbac exists with an unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION); refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
            RAISE EXCEPTION 'fddp_rbac is a member of another role; refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relowner = r.oid) THEN
            RAISE EXCEPTION 'fddp_rbac owns a table; refusing to use it';
        END IF;
        IF NOT r.rolcanlogin THEN
            ALTER ROLE fddp_rbac LOGIN;
        END IF;
    END IF;
END
$$;

-- 2. Which membership a person used last.
ALTER TABLE users ADD COLUMN IF NOT EXISTS last_sign_in_at TIMESTAMPTZ;
-- Invites are looked up by e-mail across tenants (sign-in only, through the
-- definer function below).
CREATE INDEX IF NOT EXISTS idx_users_pending_email ON users (lower(email)) WHERE sso_subject IS NULL;
CREATE INDEX IF NOT EXISTS idx_users_sso_subject ON users (sso_subject) WHERE sso_subject IS NOT NULL;

-- 1. The login's table rights.
GRANT SELECT ON tenants TO fddp_rbac;
GRANT SELECT, INSERT, DELETE ON users TO fddp_rbac;
GRANT UPDATE (role) ON users TO fddp_rbac;
GRANT INSERT ON audit_outbox TO fddp_rbac;
GRANT USAGE ON SEQUENCE audit_outbox_seq_seq TO fddp_rbac;
CREATE POLICY audit_outbox_insert_rbac ON audit_outbox FOR INSERT TO fddp_rbac
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
GRANT USAGE ON SCHEMA fddp_auth TO fddp_rbac;
GRANT EXECUTE ON FUNCTION fddp_auth.begin_tenant(TEXT), fddp_auth.current_tenant() TO fddp_rbac;
CREATE POLICY tenant_assertion_rbac ON tenants AS RESTRICTIVE FOR ALL TO fddp_rbac
    USING (id = (SELECT fddp_auth.current_tenant()))
    WITH CHECK (id = (SELECT fddp_auth.current_tenant()));
CREATE POLICY tenant_assertion_rbac ON users AS RESTRICTIVE FOR ALL TO fddp_rbac
    USING (tenant_id = (SELECT fddp_auth.current_tenant()))
    WITH CHECK (tenant_id = (SELECT fddp_auth.current_tenant()));
CREATE POLICY tenant_assertion_rbac ON audit_outbox AS RESTRICTIVE FOR ALL TO fddp_rbac
    USING (tenant_id = (SELECT fddp_auth.current_tenant()))
    WITH CHECK (tenant_id = (SELECT fddp_auth.current_tenant()));

-- 3. Sign-in: the one step that runs before a tenant is known. Called by
-- the RBAC service for the gateway's /auth/callback with the ID token's
-- verified subject and e-mail. Never trusts an unverified e-mail.
CREATE OR REPLACE FUNCTION rbac_sign_in(p_subject TEXT, p_email TEXT, p_email_verified BOOLEAN, p_tenant_name TEXT)
RETURNS TABLE (user_id UUID, tenant_id UUID, role TEXT, created BOOLEAN)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    u users%ROWTYPE;
    t UUID;
BEGIN
    IF p_subject IS NULL OR length(p_subject) NOT BETWEEN 1 AND 255 THEN
        RAISE EXCEPTION 'rbac_sign_in: invalid subject' USING ERRCODE = '22023';
    END IF;
    IF NOT coalesce(p_email_verified, false) OR p_email IS NULL OR p_email !~ '^[^@[:space:]]+@[^@[:space:]]+$' OR length(p_email) > 320 THEN
        RAISE EXCEPTION 'rbac_sign_in: e-mail not verified' USING ERRCODE = '28000';
    END IF;
    -- (a) the oldest pending invite for this verified e-mail, in a tenant
    --     the person is not yet a user of.
    SELECT * INTO u FROM users x
     WHERE x.sso_subject IS NULL AND lower(x.email) = lower(p_email)
       AND NOT EXISTS (SELECT 1 FROM users y WHERE y.tenant_id = x.tenant_id AND y.sso_subject = p_subject)
     ORDER BY x.created_at, x.id
     LIMIT 1
     FOR UPDATE;
    IF FOUND THEN
        UPDATE users SET sso_subject = p_subject, last_sign_in_at = now() WHERE id = u.id;
        RETURN QUERY SELECT u.id, u.tenant_id, u.role, false;
        RETURN;
    END IF;
    -- (b) the membership this person used last, in an active tenant.
    SELECT x.* INTO u FROM users x JOIN tenants tn ON tn.id = x.tenant_id
     WHERE x.sso_subject = p_subject AND tn.status = 'active'
     ORDER BY x.last_sign_in_at DESC NULLS LAST, x.created_at DESC, x.id
     LIMIT 1
     FOR UPDATE OF x;
    IF FOUND THEN
        UPDATE users SET last_sign_in_at = now() WHERE id = u.id;
        RETURN QUERY SELECT u.id, u.tenant_id, u.role, false;
        RETURN;
    END IF;
    -- (c) a new workspace with this person as its owner (U1). A person who
    --     only has rows in suspended tenants gets none: no access.
    IF EXISTS (SELECT 1 FROM users x WHERE x.sso_subject = p_subject) THEN
        RAISE EXCEPTION 'rbac_sign_in: no active membership' USING ERRCODE = '42501';
    END IF;
    INSERT INTO tenants (name, tier, region)
    VALUES (left(coalesce(nullif(btrim(p_tenant_name), ''), 'My workspace'), 200), 'free', 'local')
    RETURNING id INTO t;
    INSERT INTO users (tenant_id, email, role, sso_subject, last_sign_in_at)
    VALUES (t, lower(p_email), 'owner', p_subject, now())
    RETURNING * INTO u;
    RETURN QUERY SELECT u.id, u.tenant_id, u.role, true;
END
$$;
REVOKE ALL ON FUNCTION rbac_sign_in(TEXT, TEXT, BOOLEAN, TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION rbac_sign_in(TEXT, TEXT, BOOLEAN, TEXT) TO fddp_rbac;

-- ---- Self-check: exactly these table rights for fddp_rbac ----
DO $$
DECLARE
    c TEXT;
    t TEXT;
BEGIN
    FOR t IN SELECT c2.relname FROM pg_class c2
              WHERE c2.relnamespace = 'public'::regnamespace AND c2.relkind IN ('r', 'p', 'v')
                AND has_table_privilege('fddp_rbac', c2.oid, 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER') LOOP
        IF t NOT IN ('tenants', 'users', 'audit_outbox') THEN
            RAISE EXCEPTION '0034: fddp_rbac holds a privilege on %', t;
        END IF;
    END LOOP;
    IF NOT has_table_privilege('fddp_rbac', 'users', 'SELECT') OR NOT has_table_privilege('fddp_rbac', 'users', 'INSERT')
       OR NOT has_table_privilege('fddp_rbac', 'users', 'DELETE') OR has_table_privilege('fddp_rbac', 'users', 'UPDATE')
       OR has_table_privilege('fddp_rbac', 'users', 'TRUNCATE') THEN
        RAISE EXCEPTION '0034: fddp_rbac has the wrong table privileges on users';
    END IF;
    FOR c IN SELECT column_name FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'users' LOOP
        IF has_column_privilege('fddp_rbac', 'users', c, 'UPDATE') <> (c = 'role') THEN
            RAISE EXCEPTION '0034: fddp_rbac has the wrong UPDATE privilege on users.%', c;
        END IF;
    END LOOP;
    IF has_table_privilege('fddp_rbac', 'tenants', 'INSERT, UPDATE, DELETE, TRUNCATE')
       OR has_any_column_privilege('fddp_rbac', 'tenants', 'UPDATE, INSERT') THEN
        RAISE EXCEPTION '0034: fddp_rbac may change tenants';
    END IF;
    IF has_table_privilege('fddp_rbac', 'audit_outbox', 'SELECT, UPDATE, DELETE, TRUNCATE') THEN
        RAISE EXCEPTION '0034: fddp_rbac may read or change audit_outbox';
    END IF;
    IF has_function_privilege('public', 'rbac_sign_in(text, text, boolean, text)', 'EXECUTE') THEN
        RAISE EXCEPTION '0034: rbac_sign_in is executable by PUBLIC';
    END IF;
END
$$;

COMMIT;
