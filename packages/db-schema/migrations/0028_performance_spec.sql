-- 0028_performance_spec.sql
--
-- Task 27 (ADR-0017; EDD Phase 4 part 2, owner decisions C1-C7,
-- 2026-12-15): ground truth and concept drift, OLTP side.
--
-- 1. model_versions.performance_spec (JSONB, NULL = no concept metrics):
--    what the nightly job compares (owner decision C3). Written only by the
--    model registry, which validates it against prediction_schema and stores
--    it normalized; the column check only guarantees a JSON object.
--    fddp_registry already has UPDATE on model_versions (0024).
-- 2. list_concept_targets(): the active tenants' model versions that have a
--    performance_spec, with the spec, for the batch worker (fddp_batch). A
--    SECURITY DEFINER function, the 0022/0027 pattern: it runs before any
--    tenant is known, and it gives fddp_batch no table privilege.
--
-- Additive: one nullable column, one constraint, one function; no existing
-- grant or policy changes. Requires 0027 (fddp_batch).
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'fddp_batch') THEN
        RAISE EXCEPTION 'fddp_batch does not exist; apply 0027 first';
    END IF;
END
$$;

ALTER TABLE model_versions ADD COLUMN performance_spec JSONB NULL;
ALTER TABLE model_versions ADD CONSTRAINT model_versions_performance_spec_object
    CHECK (performance_spec IS NULL OR jsonb_typeof(performance_spec) = 'object');

CREATE FUNCTION list_concept_targets()
RETURNS TABLE (
    tenant_id        UUID,
    model_id         UUID,
    model_version_id UUID,
    performance_spec JSONB
)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT model_versions.tenant_id, model_versions.model_id, model_versions.id, model_versions.performance_spec
    FROM model_versions
    JOIN tenants ON tenants.id = model_versions.tenant_id
    WHERE model_versions.performance_spec IS NOT NULL
      AND tenants.status = 'active'
    ORDER BY 1, 3;
$$;
REVOKE ALL ON FUNCTION list_concept_targets() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION list_concept_targets() TO fddp_batch;

COMMIT;
