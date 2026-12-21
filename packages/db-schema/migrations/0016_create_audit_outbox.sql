-- 0016_create_audit_outbox.sql
--
-- Platform Audit Capability (ADR-0006). EDD FR-11: "Every mutating action
-- ... is recorded immutably for compliance." EDD §28: audit events are
-- "written via the event bus so audit logging never blocks the
-- originating request and can never be 'conveniently skipped'".
--
-- Transactional outbox (ADR-0006, AUD-D1): a producing service writes one
-- audit_outbox row in the SAME transaction as its mutation, so a
-- committed mutation always has its audit event and a rolled-back one
-- never does. apps/audit-service's relay publishes rows to object
-- storage + Kafka (audit.events) afterwards; producers never depend on
-- Kafka, object storage or the audit sink.
--
-- Roles (AUD-D4), created fail-closed with the pattern of
-- timeseries/0003_create_query_reader_role.sql:
--   * fddp_app            — producers: INSERT only on audit_outbox, only
--                            for the transaction's own tenant (RLS policy);
--                            no SELECT/UPDATE/DELETE, so producers cannot
--                            read or alter queued audit events.
--   * fddp_audit_relay    — relay: SELECT on audit_outbox (all tenants)
--                            and UPDATE of the delivery columns only.
--   * fddp_audit_writer   — sink: INSERT/SELECT on audit_log_pointers
--                            (granted in 0017), subject to tenant RLS.
-- A pre-existing role with SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or
-- REPLICATION, any role membership, or ownership of an audit table makes
-- this migration FAIL before any change. No password is set here
-- (EDD §28); set it out of band (see packages/db-schema/README.md).
--
-- payload is BYTEA, not JSONB: it holds the exact canonical JSON bytes
-- produced by packages/audit, whose SHA-256 is payload_sha256. JSONB
-- would re-serialise the document and break the byte-exact digest.
--
-- migrate.sh runs files without --single-transaction, so this file is
-- its own transaction.

BEGIN;

DO $$
DECLARE
    rname text;
    r     pg_roles%ROWTYPE;
BEGIN
    FOREACH rname IN ARRAY ARRAY['fddp_audit_relay', 'fddp_audit_writer'] LOOP
        SELECT * INTO r FROM pg_roles WHERE rolname = rname;
        IF NOT FOUND THEN
            EXECUTE format('CREATE ROLE %I LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS', rname);
        ELSE
            IF r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
                RAISE EXCEPTION '% exists with an unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION); refusing to use it as an audit role', rname;
            END IF;
            IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
                RAISE EXCEPTION '% is a member of another role; refusing to use it as an audit role', rname;
            END IF;
            IF EXISTS (SELECT 1 FROM pg_class
                       WHERE relname IN ('audit_log_pointers', 'audit_outbox')
                         AND relnamespace = 'public'::regnamespace
                         AND relowner = r.oid) THEN
                RAISE EXCEPTION '% owns an audit table; refusing to use it as an audit role', rname;
            END IF;
            IF NOT r.rolcanlogin THEN
                EXECUTE format('ALTER ROLE %I LOGIN', rname);
            END IF;
        END IF;
    END LOOP;
END
$$;

CREATE TABLE audit_outbox (
    seq            BIGSERIAL PRIMARY KEY,
    event_id       UUID NOT NULL UNIQUE,
    tenant_id      UUID NOT NULL REFERENCES tenants(id),
    action         TEXT NOT NULL CHECK (action ~ '^[a-z][a-z_]*\.[a-z][a-z_]*$' AND length(action) <= 64),
    resource_type  TEXT NOT NULL CHECK (resource_type ~ '^[a-z][a-z_]*$' AND length(resource_type) <= 64),
    resource_id    TEXT NOT NULL CHECK (length(resource_id) BETWEEN 1 AND 128),
    actor_subject  TEXT NOT NULL CHECK (length(actor_subject) BETWEEN 1 AND 256),
    actor_type     TEXT NOT NULL CHECK (actor_type IN ('oidc', 'api_key', 'system')),
    summary        TEXT NOT NULL CHECK (length(summary) BETWEEN 1 AND 512),
    payload        BYTEA NOT NULL CHECK (octet_length(payload) BETWEEN 2 AND 65536),
    payload_sha256 TEXT NOT NULL CHECK (payload_sha256 ~ '^[0-9a-f]{64}$'),
    trace_id       TEXT NOT NULL DEFAULT '' CHECK (length(trace_id) <= 128),
    occurred_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    published_at   TIMESTAMPTZ,
    attempts       INTEGER NOT NULL DEFAULT 0,
    last_error     TEXT
);

CREATE INDEX idx_audit_outbox_unpublished ON audit_outbox (seq) WHERE published_at IS NULL;

ALTER TABLE audit_outbox ENABLE ROW LEVEL SECURITY;

-- Producers: insert only, and only rows for the transaction's tenant.
CREATE POLICY audit_outbox_insert ON audit_outbox FOR INSERT TO fddp_app
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
GRANT INSERT ON audit_outbox TO fddp_app;
GRANT USAGE ON SEQUENCE audit_outbox_seq_seq TO fddp_app;

-- Relay: every tenant's rows, delivery columns only.
CREATE POLICY audit_outbox_relay ON audit_outbox FOR ALL TO fddp_audit_relay
    USING (true) WITH CHECK (true);
GRANT SELECT ON audit_outbox TO fddp_audit_relay;
GRANT UPDATE (published_at, attempts, last_error) ON audit_outbox TO fddp_audit_relay;

COMMIT;
