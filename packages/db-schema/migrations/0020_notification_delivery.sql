-- 0020_notification_delivery.sql
--
-- Task 20 — Notification Service delivery state (ADR-0009, approved scope
-- docs/architecture/Task_20_Final_Scope_Proposal_Notification_Service.md
-- §10). Additive: no earlier migration is changed, and no existing
-- column, constraint, policy or grant is modified, narrowed or dropped.
--
-- DEPLOYMENT STATUS: PROPOSED ONLY — NOT approved for deployment. It is
-- developed on top of 0001–0019; 0018 awaits owner sign-off and 0019 is
-- not approved for deployment, and migrate.sh applies every pending file
-- in filename order. Until separately approved, apply this file ONLY to
-- disposable scratch databases (tests, the external verification kit).
-- Never apply it to a shared, staging or production database. If 0018 or
-- 0019 is renumbered or withdrawn, renumber and re-verify this file.
--
-- Contents:
--   0. Fail-closed pre-check: a pre-existing fddp_notification_relay role
--      must be safe (same pattern as 0016 and 0019).
--   1. notification_channels: creation, verification, disable and secret
--      columns; UNIQUE (tenant_id, id) for composite foreign keys; a NOT
--      VALID check that every new or updated webhook row carries an
--      encrypted signing secret.
--   2. alerts: UNIQUE (tenant_id, id) only (target of a composite FK).
--   3. notification_dispatches: one durable delivery record per (alert
--      event, channel), tenant-consistent with its alert and channel.
--   4. notification_outbox: NotificationDispatchEvent intents, published
--      by the relay role fddp_notification_relay (delivery columns only);
--      available_at schedules retries.
--   5. notification_quarantine: append-only evidence of records the router
--      or worker can never process.
--
-- Tenant isolation is application-level (ADR-0004/0005/0008/0009): RLS
-- trusts the caller-set app.tenant_id, which any fddp_app session can set,
-- so RLS is defense in depth and does not prevent tenant spoofing. The
-- composite foreign keys below make a delivery row unable to reference
-- another tenant's alert, channel or dispatch; they do not solve the other
-- isolation limits. The relay role reads every tenant's outbox rows (ids
-- only).
--
-- Rollback: migrations are forward-only. The reviewed reverse script for
-- DISPOSABLE databases lives in docs/architecture/Task_20_Decision_Addendum.md
-- and an apps/notification-service test fixture — never in this directory,
-- because migrate.sh applies every *.sql file here.
--
-- No password is set for fddp_notification_relay (EDD §28); set it out of
-- band. migrate.sh runs files without --single-transaction, so this file
-- is its own transaction. Run as the table owner.

BEGIN;

-- 0. Fail closed before any change.
DO $$
DECLARE
    r pg_roles%ROWTYPE;
BEGIN
    SELECT * INTO r FROM pg_roles WHERE rolname = 'fddp_notification_relay';
    IF NOT FOUND THEN
        CREATE ROLE fddp_notification_relay LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    ELSE
        IF r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
            RAISE EXCEPTION 'fddp_notification_relay exists with an unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION); refusing to use it as the notification relay role';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
            RAISE EXCEPTION 'fddp_notification_relay is a member of another role; refusing to use it as the notification relay role';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_class
                   WHERE relname IN ('notification_channels', 'notification_dispatches',
                                     'notification_outbox', 'notification_quarantine', 'alerts')
                     AND relnamespace = 'public'::regnamespace
                     AND relowner = r.oid) THEN
            RAISE EXCEPTION 'fddp_notification_relay owns a notification or alert table; refusing to use it as the notification relay role';
        END IF;
        IF NOT r.rolcanlogin THEN
            ALTER ROLE fddp_notification_relay LOGIN;
        END IF;
    END IF;
END
$$;

-- 1. Channels. Existing columns, the type CHECK, RLS (0013) and the
--    fddp_app grants (0013: SELECT, INSERT, UPDATE, DELETE) are unchanged;
--    new columns inherit the table-level grants.
ALTER TABLE notification_channels
    ADD COLUMN created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    ADD COLUMN verified_at             TIMESTAMPTZ,
    ADD COLUMN disabled_at             TIMESTAMPTZ,
    -- AES-256-GCM ciphertext of the webhook signing secret (format and
    -- AAD in packages/notification-delivery); never the plaintext.
    ADD COLUMN secret_ciphertext       BYTEA CHECK (secret_ciphertext IS NULL OR octet_length(secret_ciphertext) BETWEEN 29 AND 1024),
    ADD COLUMN secret_key_id           TEXT CHECK (secret_key_id IS NULL OR secret_key_id ~ '^[A-Za-z0-9._-]{1,64}$'),
    -- Keyed hash of the pending email verification code; never the code.
    ADD COLUMN verification_code_hash  BYTEA CHECK (verification_code_hash IS NULL OR octet_length(verification_code_hash) BETWEEN 34 AND 128),
    ADD COLUMN verification_expires_at TIMESTAMPTZ,
    ADD COLUMN verification_attempts   SMALLINT NOT NULL DEFAULT 0 CHECK (verification_attempts BETWEEN 0 AND 6),
    ADD COLUMN last_code_sent_at       TIMESTAMPTZ;

ALTER TABLE notification_channels
    ADD CONSTRAINT notification_channels_tenant_id_id_key UNIQUE (tenant_id, id);

-- Guards new and updated rows without failing on any pre-existing row.
ALTER TABLE notification_channels
    ADD CONSTRAINT notification_channels_webhook_secret_check
    CHECK ((type <> 'webhook') OR (secret_ciphertext IS NOT NULL AND secret_key_id IS NOT NULL)) NOT VALID;

-- 2. Alerts: only the composite-key target. Nothing else changes.
ALTER TABLE alerts
    ADD CONSTRAINT alerts_tenant_id_id_key UNIQUE (tenant_id, id);

-- 3. Delivery records. id is the notification_id (UUIDv5 of the alert
--    event id and the channel id). alert_snapshot holds the alert fields
--    that are delivered (ids, metric values, severity, status, times); it
--    is tenant data under RLS and never placed on Kafka.
CREATE TABLE notification_dispatches (
    id                      UUID PRIMARY KEY,
    tenant_id               UUID NOT NULL,
    alert_id                UUID NOT NULL,
    alert_event_id          UUID NOT NULL,
    notification_channel_id UUID NOT NULL,
    channel_type            TEXT NOT NULL CHECK (channel_type IN ('email', 'webhook')),
    alert_snapshot          JSONB NOT NULL CHECK (jsonb_typeof(alert_snapshot) = 'object' AND octet_length(alert_snapshot::text) <= 16384),
    status                  TEXT NOT NULL DEFAULT 'pending'
                            CHECK (status IN ('pending', 'in_flight', 'delivered', 'failed_permanent', 'dead_lettered')),
    attempts                INTEGER NOT NULL DEFAULT 0 CHECK (attempts BETWEEN 0 AND 8),
    next_attempt_at         TIMESTAMPTZ,
    claimed_until           TIMESTAMPTZ,
    last_result_code        TEXT CHECK (last_result_code IS NULL OR last_result_code ~ '^[a-z0-9_]{1,64}$'),
    delivered_at            TIMESTAMPTZ,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (alert_event_id, notification_channel_id),
    UNIQUE (tenant_id, id),
    FOREIGN KEY (tenant_id) REFERENCES tenants (id),
    FOREIGN KEY (tenant_id, alert_id) REFERENCES alerts (tenant_id, id),
    FOREIGN KEY (tenant_id, notification_channel_id) REFERENCES notification_channels (tenant_id, id)
);
CREATE INDEX idx_notification_dispatches_channel_status ON notification_dispatches (notification_channel_id, status);
CREATE INDEX idx_notification_dispatches_alert ON notification_dispatches (tenant_id, alert_id);

ALTER TABLE notification_dispatches ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON notification_dispatches
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
-- No DELETE for the runtime role.
GRANT SELECT, INSERT, UPDATE ON notification_dispatches TO fddp_app;

-- 4. Dispatch outbox. payload is a serialized
--    fddp.events.v1.NotificationDispatchEvent (ids only).
CREATE TABLE notification_outbox (
    seq             BIGSERIAL PRIMARY KEY,
    event_id        UUID NOT NULL UNIQUE,
    tenant_id       UUID NOT NULL,
    notification_id UUID NOT NULL,
    attempt_number  INTEGER NOT NULL CHECK (attempt_number BETWEEN 1 AND 8),
    payload         BYTEA NOT NULL CHECK (octet_length(payload) BETWEEN 1 AND 4096),
    available_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    published_at    TIMESTAMPTZ,
    attempts        INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error      TEXT CHECK (last_error IS NULL OR length(last_error) <= 512),
    quarantined_at  TIMESTAMPTZ,
    UNIQUE (notification_id, attempt_number),
    FOREIGN KEY (tenant_id, notification_id) REFERENCES notification_dispatches (tenant_id, id)
);
CREATE INDEX idx_notification_outbox_deliverable ON notification_outbox (available_at, seq)
    WHERE published_at IS NULL AND quarantined_at IS NULL;
ALTER TABLE notification_outbox ENABLE ROW LEVEL SECURITY;

-- Producers (router and worker as fddp_app): insert only, only for their tenant.
CREATE POLICY notification_outbox_insert ON notification_outbox FOR INSERT TO fddp_app
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
GRANT INSERT ON notification_outbox TO fddp_app;
GRANT USAGE ON SEQUENCE notification_outbox_seq_seq TO fddp_app;

-- Relay: every tenant's rows, delivery columns only.
CREATE POLICY notification_outbox_relay ON notification_outbox FOR ALL TO fddp_notification_relay
    USING (true) WITH CHECK (true);
GRANT SELECT ON notification_outbox TO fddp_notification_relay;
GRANT UPDATE (published_at, attempts, last_error, quarantined_at) ON notification_outbox TO fddp_notification_relay;

-- 5. Poison evidence (alert_engine_quarantine pattern). Append-only for
--    every role; the writer may read only the conflict-target columns.
--    The relay quarantines outbox rows in place (quarantined_at); 'relay'
--    is accepted for completeness.
CREATE TABLE notification_quarantine (
    id              BIGSERIAL PRIMARY KEY,
    source          TEXT NOT NULL CHECK (source IN ('router', 'relay', 'worker')),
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
    UNIQUE (topic, kafka_partition, kafka_offset, record_sha256)
);
ALTER TABLE notification_quarantine ENABLE ROW LEVEL SECURITY;
CREATE POLICY notification_quarantine_insert ON notification_quarantine
    FOR INSERT TO fddp_app WITH CHECK (true);
CREATE POLICY notification_quarantine_conflict_check ON notification_quarantine
    FOR SELECT TO fddp_app USING (true);
GRANT INSERT ON notification_quarantine TO fddp_app;
GRANT SELECT (topic, kafka_partition, kafka_offset, record_sha256) ON notification_quarantine TO fddp_app;
GRANT USAGE ON SEQUENCE notification_quarantine_id_seq TO fddp_app;

CREATE FUNCTION notification_quarantine_immutable() RETURNS trigger
    LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'notification_quarantine is append-only';
END
$$;

CREATE TRIGGER notification_quarantine_no_update_delete
    BEFORE UPDATE OR DELETE ON notification_quarantine
    FOR EACH ROW EXECUTE FUNCTION notification_quarantine_immutable();
CREATE TRIGGER notification_quarantine_no_truncate
    BEFORE TRUNCATE ON notification_quarantine
    FOR EACH STATEMENT EXECUTE FUNCTION notification_quarantine_immutable();

COMMIT;
