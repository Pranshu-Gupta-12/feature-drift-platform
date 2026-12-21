-- 0007_create_alert_rules.sql
--
-- EDD §15.2: alert_rules (id, model_version_id, feature_name,
-- metric_type, threshold, comparison, suppression_window, enabled)
--
-- metric_type and comparison are TEXT, not enums: EDD §20 explicitly
-- describes the detector catalog as pluggable/extensible, and Task 4's
-- OpenAPI contract already made the same choice for these two fields.
--
-- tenant_id added for the same RLS reason as model_versions (see
-- 0005_create_model_versions.sql and packages/db-schema/README.md).

CREATE TABLE alert_rules (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    model_version_id    UUID NOT NULL REFERENCES model_versions(id),
    tenant_id           UUID NOT NULL REFERENCES tenants(id),
    feature_name        TEXT NOT NULL,
    metric_type         TEXT NOT NULL,
    threshold           DOUBLE PRECISION NOT NULL,
    comparison           TEXT NOT NULL,
    suppression_window  TEXT,
    enabled              BOOLEAN NOT NULL DEFAULT true
);

CREATE INDEX idx_alert_rules_tenant_id ON alert_rules(tenant_id);
CREATE INDEX idx_alert_rules_model_version_id ON alert_rules(model_version_id);
