-- 0011_create_audit_log_pointers.sql
--
-- EDD §15.2: audit_log_pointers (id, tenant_id, event_ref, summary,
-- actor_id, created_at) — "full payloads in object storage, pointer
-- here for query."
--
-- actor_id is nullable: EDD FR-11 gives human-initiated examples
-- (threshold change, model deletion, role change) but the audit
-- pipeline (§28) is fed by the event bus generally, and not every
-- mutating event is necessarily attributable to a human actor (e.g. a
-- system-initiated action). Nothing in the EDD requires actor_id to be
-- mandatory.

CREATE TABLE audit_log_pointers (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   UUID NOT NULL REFERENCES tenants(id),
    event_ref   TEXT NOT NULL,
    summary     TEXT NOT NULL,
    actor_id    UUID REFERENCES users(id),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_audit_log_pointers_tenant_id ON audit_log_pointers(tenant_id);
