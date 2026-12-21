-- 0021_tenant_consistency_and_active_tenants.sql
--
-- r7 hardening of the Phase 0/1 schema (Tasks 5, 6, 9). Additive: no
-- table, column, policy or grant is dropped, except the one global
-- UNIQUE (sso_subject) constraint on users that item 2 replaces.
--
-- 1. Tenant-consistent foreign keys. Until now a child row pointed at its
--    parent by id only (model_versions.model_id, baselines.model_version_id,
--    alert_rules.model_version_id, alerts.alert_rule_id,
--    alert_rule_evaluations.alert_rule_id, alert_event_outbox.alert_id).
--    Foreign-key checks are not subject to row-level security, so the
--    database itself accepted a child row in tenant A that pointed at a
--    parent owned by tenant B; only application code prevented it. Each
--    parent now also carries UNIQUE (tenant_id, id) and each child a
--    composite FOREIGN KEY (tenant_id, <parent>_id) REFERENCES
--    parent (tenant_id, id), the same pattern 0020 uses. The existing
--    single-column foreign keys stay. Adding the constraints validates
--    existing rows: a database that already holds a cross-tenant row
--    fails here and must be repaired first (by design).
--
-- 2. users.sso_subject was UNIQUE across ALL tenants, so the same identity
--    could never be a user of two tenants. An OIDC subject is only unique
--    per issuer, and each tenant has one identity provider, so the
--    uniqueness is now per tenant: UNIQUE (tenant_id, sso_subject). The
--    audit sink looks users up by (sso_subject, tenant_id), which stays
--    unique.
--
-- 3. Suspended tenants (Task 6 status) can no longer authenticate with an
--    API key: lookup_api_key_by_hash returns a key only when its tenant's
--    status is 'active'. The function's signature and returned columns are
--    unchanged (Task 9). Keys already cached in Redis stop working when
--    their cache entry expires (API_KEY_CACHE_TTL, default 5 minutes), the
--    same bounded staleness as a revoked key.

BEGIN;

-- 1. Composite targets on the parents.
ALTER TABLE models
    ADD CONSTRAINT models_tenant_id_id_key UNIQUE (tenant_id, id);
ALTER TABLE model_versions
    ADD CONSTRAINT model_versions_tenant_id_id_key UNIQUE (tenant_id, id);
ALTER TABLE alert_rules
    ADD CONSTRAINT alert_rules_tenant_id_id_key UNIQUE (tenant_id, id);
-- alerts already has alerts_tenant_id_id_key (0020).

-- 1. Tenant-consistent references on the children.
ALTER TABLE model_versions
    ADD CONSTRAINT model_versions_tenant_model_fkey
    FOREIGN KEY (tenant_id, model_id) REFERENCES models (tenant_id, id);
ALTER TABLE baselines
    ADD CONSTRAINT baselines_tenant_model_version_fkey
    FOREIGN KEY (tenant_id, model_version_id) REFERENCES model_versions (tenant_id, id);
ALTER TABLE alert_rules
    ADD CONSTRAINT alert_rules_tenant_model_version_fkey
    FOREIGN KEY (tenant_id, model_version_id) REFERENCES model_versions (tenant_id, id);
ALTER TABLE alerts
    ADD CONSTRAINT alerts_tenant_alert_rule_fkey
    FOREIGN KEY (tenant_id, alert_rule_id) REFERENCES alert_rules (tenant_id, id);
ALTER TABLE alert_rule_evaluations
    ADD CONSTRAINT alert_rule_evaluations_tenant_alert_rule_fkey
    FOREIGN KEY (tenant_id, alert_rule_id) REFERENCES alert_rules (tenant_id, id) ON DELETE CASCADE;
ALTER TABLE alert_event_outbox
    ADD CONSTRAINT alert_event_outbox_tenant_alert_fkey
    FOREIGN KEY (tenant_id, alert_id) REFERENCES alerts (tenant_id, id);

-- 2. SSO subjects are unique per tenant, not globally.
ALTER TABLE users DROP CONSTRAINT users_sso_subject_key;
ALTER TABLE users
    ADD CONSTRAINT users_tenant_id_sso_subject_key UNIQUE (tenant_id, sso_subject);

-- 3. API keys of suspended tenants do not authenticate. Same signature,
--    same columns, same SECURITY DEFINER settings and grants as 0015.
CREATE OR REPLACE FUNCTION lookup_api_key_by_hash(p_hashed_key TEXT)
RETURNS TABLE (
    id          UUID,
    tenant_id   UUID,
    scopes      TEXT[],
    hashed_key  TEXT,
    revoked_at  TIMESTAMPTZ
)
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT api_keys.id, api_keys.tenant_id, api_keys.scopes, api_keys.hashed_key, api_keys.revoked_at
    FROM api_keys
    JOIN tenants ON tenants.id = api_keys.tenant_id
    WHERE api_keys.hashed_key = p_hashed_key
      AND tenants.status = 'active';
$$;
REVOKE ALL ON FUNCTION lookup_api_key_by_hash(TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION lookup_api_key_by_hash(TEXT) TO fddp_app;

COMMIT;
