-- 0002_create_tenants.sql
--
-- EDD §15.2: tenants (id, name, tier, region, created_at)
-- Root of the tenant hierarchy (EDD §16 ER diagram) — every other
-- tenant-scoped table ultimately references this one.

CREATE TABLE tenants (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name        TEXT NOT NULL,
    tier        TEXT NOT NULL,
    region      TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
