-- 0006_create_baselines.sql
--
-- EDD §15.2: baselines (id, model_version_id, type[static|rolling],
-- reference_pointer, computed_stats JSONB, created_at)
--
-- tenant_id added for the same RLS reason as model_versions (see
-- 0005_create_model_versions.sql and packages/db-schema/README.md).

CREATE TABLE baselines (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    model_version_id  UUID NOT NULL REFERENCES model_versions(id),
    tenant_id         UUID NOT NULL REFERENCES tenants(id),
    type              TEXT NOT NULL CHECK (type IN ('static', 'rolling')),
    reference_pointer TEXT,
    computed_stats    JSONB,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_baselines_tenant_id ON baselines(tenant_id);
CREATE INDEX idx_baselines_model_version_id ON baselines(model_version_id);
