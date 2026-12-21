-- 0004_create_models.sql
--
-- EDD §15.2: models (id, tenant_id, name, description, owner_team)
--
-- No created_at here: the EDD's conceptual column list for this table
-- does not include one, and per Task 5's instruction not to add
-- speculative columns, none is added. (Several other tables in this
-- schema — tenants, baselines, api_keys, audit_log_pointers — do list
-- created_at explicitly; this is table-by-table fidelity to §15.2, not
-- an oversight. See packages/db-schema/README.md, "Known gaps.")

CREATE TABLE models (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id    UUID NOT NULL REFERENCES tenants(id),
    name         TEXT NOT NULL,
    description  TEXT,
    owner_team   TEXT,
    UNIQUE (tenant_id, name)
);

CREATE INDEX idx_models_tenant_id ON models(tenant_id);
