-- 0008_create_alerts.sql
--
-- EDD §15.2: alerts (id, alert_rule_id, triggered_at, resolved_at,
-- severity, status)
--
-- severity/status value sets reuse what Task 4's OpenAPI contract and
-- Protobuf AlertTriggeredEvent already fixed (EDD §21's severity/status
-- language), rather than inventing a different set here.
--
-- tenant_id added for the same RLS reason as model_versions (see
-- 0005_create_model_versions.sql and packages/db-schema/README.md).

CREATE TABLE alerts (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    alert_rule_id  UUID NOT NULL REFERENCES alert_rules(id),
    tenant_id      UUID NOT NULL REFERENCES tenants(id),
    triggered_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at    TIMESTAMPTZ,
    severity       TEXT NOT NULL CHECK (severity IN ('warning', 'critical')),
    status         TEXT NOT NULL CHECK (status IN ('new', 'escalated', 'acknowledged', 'resolved'))
);

CREATE INDEX idx_alerts_tenant_id ON alerts(tenant_id);
CREATE INDEX idx_alerts_alert_rule_id ON alerts(alert_rule_id);
