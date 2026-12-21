-- 0005_create_model_versions.sql
--
-- EDD §15.2: model_versions (id, model_id, version_label,
-- feature_schema JSONB, prediction_schema JSONB, status)
--
-- tenant_id is NOT in the EDD's conceptual column list for this table,
-- but is added here as a deliberate, documented deviation: EDD §23
-- states RLS enforces "tenant_id = current_setting('app.tenant_id') on
-- every tenant-scoped table," and model_versions is tenant-scoped
-- (transitively, via model_id -> models.tenant_id, per the §16 ER
-- diagram). A denormalized column is what makes that literal predicate
-- possible without a multi-level subquery in every policy. See
-- packages/db-schema/README.md, "Denormalized tenant_id" for the full
-- rationale and its consistency assumption.
--
-- status: EDD text doesn't enumerate values in §15.2 itself, but
-- packages/schema-contracts/openapi/openapi.yaml (Task 4) already
-- fixes this as active|deprecated — reusing that here rather than
-- inventing a different value set.

CREATE TABLE model_versions (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    model_id           UUID NOT NULL REFERENCES models(id),
    tenant_id          UUID NOT NULL REFERENCES tenants(id),
    version_label      TEXT NOT NULL,
    feature_schema     JSONB NOT NULL,
    prediction_schema  JSONB,
    status             TEXT NOT NULL CHECK (status IN ('active', 'deprecated')),
    UNIQUE (model_id, version_label)
);

CREATE INDEX idx_model_versions_tenant_id ON model_versions(tenant_id);
CREATE INDEX idx_model_versions_model_id ON model_versions(model_id);
