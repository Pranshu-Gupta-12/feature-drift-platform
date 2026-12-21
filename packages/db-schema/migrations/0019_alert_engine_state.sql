-- 0019_alert_engine_state.sql
--
-- Task 19 — Alert Engine state (ADR-0008). Additive: no earlier migration
-- is changed, no column is dropped, renamed or narrowed, and no existing
-- constraint is weakened.
--
-- DEPLOYMENT STATUS: developed and tested against the checkpoint schema
-- 0001–0018. NOT approved for deployment. migrate.sh applies every pending
-- file in filename order, so deploying 0019 to a database without 0018
-- also applies 0018, which itself awaits owner sign-off. 0019 uses no
-- object created by 0018; if 0018 is renumbered or withdrawn, renumber
-- this file and change nothing else.
--
-- Contents:
--   0. Fail-closed pre-checks: refuse to run if any alert rule already has
--      more than one open alert, or if a pre-existing fddp_alert_relay role
--      is unsafe (same pattern as 0016).
--   1. alerts: evidence and suppression columns (all nullable or
--      defaulted; existing rows untouched) and a partial unique index that
--      enforces at most ONE open alert per rule in PostgreSQL.
--   2. alert_rule_evaluations: per-rule evaluation state (the idempotency
--      watermark). ON DELETE CASCADE from alert_rules, so evaluation state
--      never makes a rule undeletable (Task 18 maps any 23503 to 409).
--   3. alert_event_outbox: notification intent written in the same
--      transaction as the alert change; read and marked delivered by the
--      relay role fddp_alert_relay (delivery columns only).
--   4. alert_engine_quarantine: append-only evidence for measurement
--      records the engine can never process.
--
-- Tenant isolation is application-level (ADR-0004/0005): RLS trusts the
-- caller-set app.tenant_id, fddp_app is shared, and these tables carry
-- tenant_id without tenant-consistent foreign keys. Nothing here enforces
-- that an alert's tenant equals its rule's tenant.
--
-- No password is set for fddp_alert_relay (EDD §28); set it out of band
-- (packages/db-schema/README.md). migrate.sh runs files without
-- --single-transaction, so this file is its own transaction. Run as the
-- table owner.

BEGIN;

-- 0. Fail closed before any change.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM alerts
                WHERE status IN ('new', 'escalated', 'acknowledged')
                GROUP BY alert_rule_id HAVING count(*) > 1) THEN
        RAISE EXCEPTION '0019: some alert rules have more than one open alert; resolve them before applying this migration';
    END IF;
END
$$;

DO $$
DECLARE
    r pg_roles%ROWTYPE;
BEGIN
    SELECT * INTO r FROM pg_roles WHERE rolname = 'fddp_alert_relay';
    IF NOT FOUND THEN
        CREATE ROLE fddp_alert_relay LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    ELSE
        IF r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
            RAISE EXCEPTION 'fddp_alert_relay exists with an unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION); refusing to use it as the alert relay role';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
            RAISE EXCEPTION 'fddp_alert_relay is a member of another role; refusing to use it as the alert relay role';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_class
                   WHERE relname IN ('alerts', 'alert_rules', 'alert_rule_evaluations',
                                     'alert_event_outbox', 'alert_engine_quarantine')
                     AND relnamespace = 'public'::regnamespace
                     AND relowner = r.oid) THEN
            RAISE EXCEPTION 'fddp_alert_relay owns an alert table; refusing to use it as the alert relay role';
        END IF;
        IF NOT r.rolcanlogin THEN
            ALTER ROLE fddp_alert_relay LOGIN;
        END IF;
    END IF;
END
$$;

-- 1. Alert evidence and suppression state. Times are EVENT time (the
--    measurement window_end), never wall-clock time.
ALTER TABLE alerts
    ADD COLUMN first_window_start    TIMESTAMPTZ,
    ADD COLUMN last_window_start     TIMESTAMPTZ,
    ADD COLUMN last_seen_at          TIMESTAMPTZ,
    ADD COLUMN last_observed_value   DOUBLE PRECISION,
    ADD COLUMN breach_count          INTEGER NOT NULL DEFAULT 1,
    ADD COLUMN suppressed_until      TIMESTAMPTZ,
    ADD COLUMN last_notified_at      TIMESTAMPTZ,
    ADD COLUMN threshold_at_trigger  DOUBLE PRECISION,
    ADD COLUMN comparison_at_trigger TEXT,
    ADD CONSTRAINT alerts_breach_count_positive CHECK (breach_count >= 1),
    ADD CONSTRAINT alerts_comparison_at_trigger_valid
        CHECK (comparison_at_trigger IS NULL OR comparison_at_trigger IN ('gt', 'gte', 'lt', 'lte')),
    -- In PostgreSQL 'NaN' = 'NaN' is TRUE, so finiteness is checked
    -- explicitly against the three non-finite float8 values (as in
    -- timeseries/0001).
    ADD CONSTRAINT alerts_last_observed_value_finite CHECK (last_observed_value IS NULL OR (
        last_observed_value <> 'NaN'::double precision
        AND last_observed_value <> 'Infinity'::double precision
        AND last_observed_value <> '-Infinity'::double precision)),
    ADD CONSTRAINT alerts_threshold_at_trigger_finite CHECK (threshold_at_trigger IS NULL OR (
        threshold_at_trigger <> 'NaN'::double precision
        AND threshold_at_trigger <> 'Infinity'::double precision
        AND threshold_at_trigger <> '-Infinity'::double precision)),
    ADD CONSTRAINT alerts_window_order CHECK (first_window_start IS NULL OR last_window_start IS NULL
        OR last_window_start >= first_window_start);

-- At most one open alert per rule (ADR-0008 D4). EDD §21's dedup tuple
-- (model_version, feature, rule) is fixed by the rule row.
CREATE UNIQUE INDEX uq_alerts_one_open_per_rule ON alerts (alert_rule_id)
    WHERE status IN ('new', 'escalated', 'acknowledged');
-- No new grants on alerts: fddp_app already has SELECT/INSERT/UPDATE/DELETE (0013).

-- 2. Per-rule evaluation state (idempotency / ordering watermark).
CREATE TABLE alert_rule_evaluations (
    alert_rule_id        UUID PRIMARY KEY REFERENCES alert_rules(id) ON DELETE CASCADE,
    tenant_id            UUID NOT NULL REFERENCES tenants(id),
    last_window_start    TIMESTAMPTZ NOT NULL,
    last_value           DOUBLE PRECISION NOT NULL CHECK (
        last_value <> 'NaN'::double precision
        AND last_value <> 'Infinity'::double precision
        AND last_value <> '-Infinity'::double precision),
    last_breached        BOOLEAN NOT NULL,
    consecutive_breaches INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_breaches >= 0),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_alert_rule_evaluations_tenant_id ON alert_rule_evaluations (tenant_id);
ALTER TABLE alert_rule_evaluations ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON alert_rule_evaluations
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
GRANT SELECT, INSERT, UPDATE ON alert_rule_evaluations TO fddp_app;

-- 3. Notification outbox (ADR-0008 D11). payload is a serialized
--    fddp.events.v1.AlertTriggeredEvent.
CREATE TABLE alert_event_outbox (
    seq            BIGSERIAL PRIMARY KEY,
    event_id       UUID NOT NULL UNIQUE,
    tenant_id      UUID NOT NULL REFERENCES tenants(id),
    alert_id       UUID NOT NULL REFERENCES alerts(id),
    kind           TEXT NOT NULL CHECK (kind IN ('new', 'renotify')),
    payload        BYTEA NOT NULL CHECK (octet_length(payload) BETWEEN 1 AND 65536),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    published_at   TIMESTAMPTZ,
    attempts       INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error     TEXT CHECK (last_error IS NULL OR length(last_error) <= 512),
    quarantined_at TIMESTAMPTZ
);
CREATE INDEX idx_alert_event_outbox_deliverable ON alert_event_outbox (attempts, seq)
    WHERE published_at IS NULL AND quarantined_at IS NULL;
ALTER TABLE alert_event_outbox ENABLE ROW LEVEL SECURITY;

-- Producer (the engine as fddp_app): insert only, only for its tenant.
CREATE POLICY alert_event_outbox_insert ON alert_event_outbox FOR INSERT TO fddp_app
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
GRANT INSERT ON alert_event_outbox TO fddp_app;
GRANT USAGE ON SEQUENCE alert_event_outbox_seq_seq TO fddp_app;

-- Relay: every tenant's rows, delivery columns only.
CREATE POLICY alert_event_outbox_relay ON alert_event_outbox FOR ALL TO fddp_alert_relay
    USING (true) WITH CHECK (true);
GRANT SELECT ON alert_event_outbox TO fddp_alert_relay;
GRANT UPDATE (published_at, attempts, last_error, quarantined_at) ON alert_event_outbox TO fddp_alert_relay;

-- 4. Poison evidence (same pattern as audit_sink_quarantine in 0018; the
--    writer is the engine's fddp_app). Append-only for every role; the
--    writer may read only the four conflict-target columns.
CREATE TABLE alert_engine_quarantine (
    id              BIGSERIAL PRIMARY KEY,
    topic           TEXT NOT NULL CHECK (length(topic) BETWEEN 1 AND 249),
    kafka_partition INTEGER NOT NULL CHECK (kafka_partition >= 0),
    kafka_offset    BIGINT NOT NULL CHECK (kafka_offset >= 0),
    reason          TEXT NOT NULL CHECK (length(reason) BETWEEN 1 AND 512),
    record_value    BYTEA NOT NULL CHECK (octet_length(record_value) <= 1048576),
    record_sha256   TEXT NOT NULL CHECK (record_sha256 ~ '^[0-9a-f]{64}$'),
    -- Identifiers as decoded, when decodable. Untrusted: never used for
    -- access control.
    event_id        TEXT CHECK (event_id IS NULL OR length(event_id) <= 64),
    tenant_id       TEXT CHECK (tenant_id IS NULL OR length(tenant_id) <= 64),
    quarantined_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- A redelivered record (same position, same bytes) is recorded once.
    UNIQUE (topic, kafka_partition, kafka_offset, record_sha256)
);
ALTER TABLE alert_engine_quarantine ENABLE ROW LEVEL SECURITY;
CREATE POLICY alert_engine_quarantine_insert ON alert_engine_quarantine
    FOR INSERT TO fddp_app WITH CHECK (true);
-- INSERT ... ON CONFLICT DO NOTHING needs SELECT on the conflict target
-- and a SELECT policy; the column grant keeps reason, record_value and
-- the decoded ids unreadable to every runtime role.
CREATE POLICY alert_engine_quarantine_conflict_check ON alert_engine_quarantine
    FOR SELECT TO fddp_app USING (true);
GRANT INSERT ON alert_engine_quarantine TO fddp_app;
GRANT SELECT (topic, kafka_partition, kafka_offset, record_sha256) ON alert_engine_quarantine TO fddp_app;
GRANT USAGE ON SEQUENCE alert_engine_quarantine_id_seq TO fddp_app;

CREATE FUNCTION alert_engine_quarantine_immutable() RETURNS trigger
    LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'alert_engine_quarantine is append-only';
END
$$;

CREATE TRIGGER alert_engine_quarantine_no_update_delete
    BEFORE UPDATE OR DELETE ON alert_engine_quarantine
    FOR EACH ROW EXECUTE FUNCTION alert_engine_quarantine_immutable();
CREATE TRIGGER alert_engine_quarantine_no_truncate
    BEFORE TRUNCATE ON alert_engine_quarantine
    FOR EACH STATEMENT EXECUTE FUNCTION alert_engine_quarantine_immutable();

COMMIT;
