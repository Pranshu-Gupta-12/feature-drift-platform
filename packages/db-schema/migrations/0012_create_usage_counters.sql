-- 0012_create_usage_counters.sql
--
-- EDD §15.2: usage_counters (tenant_id, period, predictions_ingested,
-- storage_bytes) — no separate id field is listed, so (tenant_id,
-- period) is the natural composite primary key: exactly one counter row
-- per tenant per billing period.
--
-- predictions_ingested / storage_bytes as BIGINT: EDD §2/§6 cites
-- ingestion volume at "100M/day" scale, which overflows a 32-bit INT
-- well within a single period.

CREATE TABLE usage_counters (
    tenant_id             UUID NOT NULL REFERENCES tenants(id),
    period                TEXT NOT NULL,
    predictions_ingested  BIGINT NOT NULL DEFAULT 0,
    storage_bytes         BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (tenant_id, period)
);
