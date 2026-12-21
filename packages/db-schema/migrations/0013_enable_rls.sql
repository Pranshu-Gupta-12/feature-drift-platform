-- 0013_enable_rls.sql
--
-- EDD §23: "Postgres Row-Level Security policies enforce
-- tenant_id = current_setting('app.tenant_id') on every tenant-scoped
-- table, so that even a bug in application-layer authorization cannot
-- leak cross-tenant rows."
-- EDD §28 threat model: "Tenant-spoofing: mitigated by deriving
-- tenant_id exclusively from the authenticated principal... never
-- trusting a client-supplied tenant identifier."
--
-- SECURITY MODEL / ASSUMPTIONS (see packages/db-schema/README.md for
-- the full write-up):
--
--   1. No authentication system exists yet (Task 8+). This migration
--      builds only the DATABASE-SIDE mechanism. It is the future
--      authenticated service layer's responsibility to determine the
--      caller's tenant_id from a verified credential (API key / JWT
--      claim) and set it per-transaction via:
--          SET LOCAL app.tenant_id = '<uuid>';
--      before running any query on this connection. This schema does
--      not and cannot enforce that the caller does this correctly —
--      that is an application-layer contract, documented here because
--      the DB-layer policies below depend on it.
--
--   2. FAIL-CLOSED BY DEFAULT: current_setting('app.tenant_id', true)
--      uses missing_ok=true, so if the setting was never made, it
--      evaluates to NULL rather than raising an error. Since
--      `tenant_id = NULL` is never true in SQL, an application that
--      forgets to set the tenant context sees ZERO rows on every
--      tenant-scoped table — not all rows. This is the deliberate
--      fail-safe behavior EDD §23/§28 call for.
--
--   3. RLS does not apply to the table owner (the role these migrations
--      run as) unless FORCE ROW LEVEL SECURITY is set. This migration
--      deliberately does NOT force RLS for the owner — migrations and
--      operator/admin tooling need to run without a tenant context.
--      Instead, a separate, non-owner runtime role (fddp_app) is
--      created below; only connections using that role are actually
--      subject to these policies. The future service layer must
--      connect as fddp_app (or an equivalent restricted role), never
--      as the migration-owning role, for RLS to take effect at all.
--
--   4. Denormalized tenant_id consistency (model_versions, baselines,
--      alert_rules, alerts): this migration does not add a trigger to
--      verify that a row's tenant_id matches its parent chain's tenant
--      (e.g. model_versions.tenant_id == the owning model's tenant_id).
--      That enforcement is left to the future model-registry/baseline/
--      alert-rule services (Task 6+), which is a documented limitation,
--      not an oversight — see packages/db-schema/README.md.

-- --- Enable RLS + policy per tenant-scoped table ---

ALTER TABLE tenants ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON tenants
    USING (id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE users ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON users
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE models ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON models
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE model_versions ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON model_versions
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE baselines ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON baselines
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE alert_rules ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON alert_rules
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE alerts ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON alerts
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE notification_channels ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON notification_channels
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE api_keys ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON api_keys
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE audit_log_pointers ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON audit_log_pointers
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE usage_counters ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON usage_counters
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

-- --- Runtime application role ---
--
-- Non-superuser, not the table owner, so it is actually subject to the
-- policies above (see assumption #3). Application services (Task 6+)
-- are expected to connect as this role, never as the migration-owning
-- role. No login password is set here — that is a deployment-time
-- secret, out of scope for a checked-in migration (EDD §28: "Secrets...
-- never in config files or environment variables checked into the
-- monorepo").
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'fddp_app') THEN
        CREATE ROLE fddp_app LOGIN;
    END IF;
END
$$;

GRANT SELECT, INSERT, UPDATE, DELETE ON
    tenants, users, models, model_versions, baselines, alert_rules,
    alerts, notification_channels, api_keys, audit_log_pointers,
    usage_counters
TO fddp_app;
