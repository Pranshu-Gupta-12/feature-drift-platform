-- 0003_create_users.sql
--
-- EDD §15.2: users (id, tenant_id, email, role, sso_subject, created_at)
--
-- Decisions where the EDD gives conceptual fields only:
--   - role: CHECK constraint against the 5 roles named in EDD §23
--     (Owner, Admin, ML Engineer, Viewer, Billing Admin), stored as text
--     rather than a Postgres ENUM. Adding a role later only needs
--     dropping/recreating this CHECK, not an ALTER TYPE migration on a
--     live enum — smaller/safer for a value set that RBAC (Task 7) may
--     still evolve.
--   - email uniqueness scoped to (tenant_id, email), not globally unique
--     — the same email plausibly belongs to different tenants (e.g. a
--     consultant with multiple client accounts); nothing in the EDD
--     requires global uniqueness.
--   - sso_subject: nullable (a user row may exist before SSO linkage
--     completes), unique when present (an IdP subject claim identifies
--     exactly one identity).

CREATE TABLE users (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id    UUID NOT NULL REFERENCES tenants(id),
    email        TEXT NOT NULL,
    role         TEXT NOT NULL CHECK (role IN ('owner', 'admin', 'ml_engineer', 'viewer', 'billing_admin')),
    sso_subject  TEXT,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, email),
    UNIQUE (sso_subject)
);

CREATE INDEX idx_users_tenant_id ON users(tenant_id);
