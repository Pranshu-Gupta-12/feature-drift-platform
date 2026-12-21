-- 0014_add_tenant_lifecycle_and_settings.sql
--
-- Task 6 — Tenant Model. Additive migration on top of Task 5's tenants
-- table (0002_create_tenants.sql), which is NOT rewritten — this follows
-- the same additive-evolution rule established for schema-contracts
-- (packages/schema-contracts/README.md, "Versioning and schema
-- evolution rules"): existing columns/migrations stay untouched, new
-- capability arrives as a new migration.
--
-- EDD §15.2's conceptual `tenants` column list (id, name, tier, region,
-- created_at) does not include either column added here. Both are added
-- because EDD §24's API surface requires them and nothing in Task 5
-- covers them:
--
--   - status: `POST /internal/tenants/{id}/suspend` (§24) implies a
--     tenant lifecycle state that did not previously exist in the
--     schema. Only two states are added — 'active' and 'suspended' —
--     since those are the only two the EDD actually evidences (normal
--     operation, and the explicit suspend endpoint). No 'pending' or
--     'deleted' state is added; nothing in the EDD names them.
--
--   - retention_policy: `GET /v1/tenant` / `PATCH /v1/tenant (settings,
--     retention policy)` (§24) and FR-14 ("Configurable retention
--     windows per tenant tier") both name retention policy explicitly
--     as tenant-level configuration. Modeled as its own JSONB column,
--     not folded into a generic `settings` bucket, so the schema keeps
--     that responsibility explicit rather than inventing an
--     unstructured catch-all the EDD doesn't ask for.
--
-- RLS: no policy changes needed or made. The existing tenant_isolation
-- policy on `tenants` (0013_enable_rls.sql) is row-level, not
-- column-level — it already covers these two new columns on every row
-- it already governs.

ALTER TABLE tenants ADD COLUMN status TEXT NOT NULL DEFAULT 'active'
    CHECK (status IN ('active', 'suspended'));

ALTER TABLE tenants ADD COLUMN retention_policy JSONB NOT NULL DEFAULT '{}'::jsonb;
