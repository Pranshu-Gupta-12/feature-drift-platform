-- 0017_harden_audit_log_pointers.sql
--
-- Platform Audit Capability (ADR-0006). Makes audit_log_pointers (0011,
-- EDD §15.2: "full payloads in object storage, pointer here for query")
-- an append-only, queryable audit store.
--
--   * Additive query columns (AUD-D6, AUD-D12): event_id (idempotency
--     key, UNIQUE), action, resource_type, resource_id, actor_subject,
--     actor_type, payload_sha256, occurred_at. Nullable at the DDL level
--     only for compatibility with pre-existing rows (none are written by
--     any code before this capability); apps/audit-service always fills
--     them. actor_id (0011, -> users.id) stays nullable and is set only
--     when a users.sso_subject matches the actor subject.
--   * Append-only (AUD-D5): fddp_app loses INSERT, UPDATE and DELETE (it
--     writes audit events only through audit_outbox, 0016). A trigger
--     rejects UPDATE, DELETE and TRUNCATE for every role, including the
--     owner. Retention purge (FR-14) is out of scope and will need its own
--     controlled, audited path.
--   * fddp_audit_writer (created in 0016) may INSERT and SELECT, and is
--     subject to the existing tenant_isolation RLS policy (0013): the sink
--     inserts each record under that record's tenant context.
--
-- Run as the owner of audit_log_pointers. Own transaction (migrate.sh
-- does not use --single-transaction).

BEGIN;

ALTER TABLE audit_log_pointers
    ADD COLUMN event_id       UUID,
    ADD COLUMN action         TEXT,
    ADD COLUMN resource_type  TEXT,
    ADD COLUMN resource_id    TEXT,
    ADD COLUMN actor_subject  TEXT,
    ADD COLUMN actor_type     TEXT CHECK (actor_type IN ('oidc', 'api_key', 'system')),
    ADD COLUMN payload_sha256 TEXT CHECK (payload_sha256 ~ '^[0-9a-f]{64}$'),
    ADD COLUMN occurred_at    TIMESTAMPTZ;

CREATE UNIQUE INDEX uq_audit_log_pointers_event_id ON audit_log_pointers (event_id);
CREATE INDEX idx_audit_log_pointers_tenant_created ON audit_log_pointers (tenant_id, created_at);

REVOKE INSERT, UPDATE, DELETE ON audit_log_pointers FROM fddp_app;

CREATE FUNCTION audit_log_pointers_immutable() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'audit_log_pointers is append-only';
END
$$;

CREATE TRIGGER audit_log_pointers_no_update_delete
    BEFORE UPDATE OR DELETE ON audit_log_pointers
    FOR EACH ROW EXECUTE FUNCTION audit_log_pointers_immutable();

CREATE TRIGGER audit_log_pointers_no_truncate
    BEFORE TRUNCATE ON audit_log_pointers
    FOR EACH STATEMENT EXECUTE FUNCTION audit_log_pointers_immutable();

GRANT SELECT, INSERT ON audit_log_pointers TO fddp_audit_writer;
-- Actor mapping (AUD-D6): the sink looks up users.sso_subject within the
-- record's tenant (users RLS applies).
GRANT SELECT (id, tenant_id, sso_subject) ON users TO fddp_audit_writer;

COMMIT;
