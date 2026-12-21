-- 0018_audit_quarantine.sql
--
-- Platform Audit Capability (ADR-0006), delivery remediation. Additive and
-- audit-only: no earlier migration is changed.
--
-- 1. audit_outbox.quarantined_at — the relay sets it when a row can never
--    be delivered (its payload no longer matches its digest, a different
--    object already exists at its key, or the broker rejects the record
--    itself). A quarantined row is kept, unpublished, with attempts and
--    last_error as durable evidence, and is skipped by later passes so it
--    cannot starve other events. An operator re-drives it by clearing
--    quarantined_at after the cause is fixed.
--
-- 2. idx_audit_outbox_deliverable — the relay now selects deliverable rows
--    ordered by (attempts, seq): a row that keeps failing for a transient
--    reason moves behind newer rows instead of blocking them.
--
-- 3. audit_sink_quarantine — durable evidence for every audit.events
--    record the sink cannot store (undecodable, invalid fields, or a
--    permanent database error such as an unknown tenant). The sink commits
--    such a record's Kafka offset only after its quarantine row commits,
--    so no record disappears without evidence. Append-only for every role;
--    fddp_audit_writer may only INSERT; no runtime role may read it.
--
-- migrate.sh runs files without --single-transaction, so this file is its
-- own transaction. Run as the table owner; 0016 created the audit roles.

BEGIN;

ALTER TABLE audit_outbox ADD COLUMN quarantined_at TIMESTAMPTZ;
GRANT UPDATE (quarantined_at) ON audit_outbox TO fddp_audit_relay;

DROP INDEX idx_audit_outbox_unpublished;
CREATE INDEX idx_audit_outbox_deliverable ON audit_outbox (attempts, seq)
    WHERE published_at IS NULL AND quarantined_at IS NULL;

CREATE TABLE audit_sink_quarantine (
    id              BIGSERIAL PRIMARY KEY,
    topic           TEXT NOT NULL CHECK (length(topic) BETWEEN 1 AND 249),
    kafka_partition INTEGER NOT NULL CHECK (kafka_partition >= 0),
    kafka_offset    BIGINT NOT NULL CHECK (kafka_offset >= 0),
    reason          TEXT NOT NULL CHECK (length(reason) BETWEEN 1 AND 512),
    -- The record value exactly as received (bounded by the broker's
    -- message size; 1 MiB is Kafka's default) and its SHA-256.
    record_value    BYTEA NOT NULL CHECK (octet_length(record_value) <= 1048576),
    record_sha256   TEXT NOT NULL CHECK (record_sha256 ~ '^[0-9a-f]{64}$'),
    -- Identifiers as decoded, when the record could be decoded at all.
    -- Untrusted: never used for access control.
    event_id        TEXT CHECK (event_id IS NULL OR length(event_id) <= 64),
    tenant_id       TEXT CHECK (tenant_id IS NULL OR length(tenant_id) <= 64),
    quarantined_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- A redelivered record (same position, same bytes) is recorded once.
    -- The digest is part of the key so that a recreated topic, whose
    -- offsets restart, can never make new evidence look like a duplicate.
    UNIQUE (topic, kafka_partition, kafka_offset, record_sha256)
);

ALTER TABLE audit_sink_quarantine ENABLE ROW LEVEL SECURITY;
CREATE POLICY audit_sink_quarantine_insert ON audit_sink_quarantine
    FOR INSERT TO fddp_audit_writer WITH CHECK (true);
-- INSERT ... ON CONFLICT (topic, kafka_partition, kafka_offset,
-- record_sha256) DO NOTHING (idempotent re-quarantine after a redelivery)
-- needs SELECT privilege and a SELECT policy. The column grant limits the
-- writer to the four conflict-target columns: reason, record_value and the
-- decoded ids stay unreadable to every runtime role.
CREATE POLICY audit_sink_quarantine_conflict_check ON audit_sink_quarantine
    FOR SELECT TO fddp_audit_writer USING (true);
GRANT INSERT ON audit_sink_quarantine TO fddp_audit_writer;
GRANT SELECT (topic, kafka_partition, kafka_offset, record_sha256) ON audit_sink_quarantine TO fddp_audit_writer;
GRANT USAGE ON SEQUENCE audit_sink_quarantine_id_seq TO fddp_audit_writer;

CREATE FUNCTION audit_sink_quarantine_immutable() RETURNS trigger
    LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'audit_sink_quarantine is append-only';
END
$$;

CREATE TRIGGER audit_sink_quarantine_no_update_delete
    BEFORE UPDATE OR DELETE ON audit_sink_quarantine
    FOR EACH ROW EXECUTE FUNCTION audit_sink_quarantine_immutable();
CREATE TRIGGER audit_sink_quarantine_no_truncate
    BEFORE TRUNCATE ON audit_sink_quarantine
    FOR EACH STATEMENT EXECUTE FUNCTION audit_sink_quarantine_immutable();

COMMIT;
