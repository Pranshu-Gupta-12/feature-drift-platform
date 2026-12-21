-- 0009_create_notification_channels.sql
--
-- EDD §15.2: notification_channels (id, tenant_id, type, config JSONB,
-- verified)
--
-- type values reuse EDD §24's explicit channel list
-- (Slack/PagerDuty/webhook/email), already fixed the same way in
-- Task 4's OpenAPI contract.

CREATE TABLE notification_channels (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id  UUID NOT NULL REFERENCES tenants(id),
    type       TEXT NOT NULL CHECK (type IN ('slack', 'pagerduty', 'webhook', 'email')),
    config     JSONB NOT NULL,
    verified   BOOLEAN NOT NULL DEFAULT false
);

CREATE INDEX idx_notification_channels_tenant_id ON notification_channels(tenant_id);
