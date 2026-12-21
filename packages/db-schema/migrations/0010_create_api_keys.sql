-- 0010_create_api_keys.sql
--
-- EDD §15.2: api_keys (id, tenant_id, hashed_key, scopes, created_at,
-- last_used_at, revoked_at)
--
-- hashed_key is UNIQUE: EDD §22 says keys are "hashed at rest... verified
-- via constant-time comparison" — the hash is the lookup key for
-- authentication, so it must be unique to identify exactly one key.
-- scopes as TEXT[]: EDD §22 describes "per-key scopes (e.g., an
-- ingest-only key cannot read data or manage config)" as a set of
-- named permissions; no further structure is specified.

CREATE TABLE api_keys (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id     UUID NOT NULL REFERENCES tenants(id),
    hashed_key    TEXT NOT NULL UNIQUE,
    scopes        TEXT[] NOT NULL DEFAULT '{}',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at  TIMESTAMPTZ,
    revoked_at    TIMESTAMPTZ
);

CREATE INDEX idx_api_keys_tenant_id ON api_keys(tenant_id);
