-- 0022_baseline_stats_and_retention.sql
--
-- r8: baseline statistics producer (Task 14 gap #20) and raw-archive
-- retention (Task 6 retention_policy, enforced by the Task 13 archival
-- worker). Additive: no table, column, policy or grant is dropped.
--
-- 1. baselines gains the statistics lifecycle:
--      stats_status   'pending' | 'ready' | 'failed' (NOT NULL, default
--                     'pending')
--      stats_error    why statistics could not be computed (failed only)
--      stats_skipped  {"<feature>": "<reason>"} for features left out of
--                     computed_stats (e.g. number-array). computed_stats
--                     itself stays the drift-engine format version 1,
--                     which allows no extra keys.
--    A CHECK keeps the three consistent. A trigger marks a row 'ready'
--    whenever computed_stats is written while the row is 'pending', so
--    existing writers that set computed_stats directly (test fixtures,
--    the stream-worker and alert-engine suites) keep working unchanged.
--    Existing rows with statistics become 'ready'.
--
-- 2. tenants.retention_policy gets a defined format:
--      {}                                       keep raw data forever
--      {"version": 1, "raw_archive_days": N}    N in 1..36500
--    No other keys are allowed, so a typo cannot silently mean "keep
--    forever". The column default stays '{}'.
--
-- 3. Two worker roles, each with only what its worker needs (same
--    fail-closed role pattern as 0016/0019/0020). No passwords are set
--    here (EDD §28); set them out of band (packages/db-schema/README.md).
--      fddp_baseline_stats      workers/baseline-stats-worker
--      fddp_archive_retention   workers/archival-worker (retention purge)
--
-- 4. Two SECURITY DEFINER functions, the 0015 pattern: they exist because
--    a background worker has no tenant yet when it looks for work, and RLS
--    hides every row until app.tenant_id is set. Each takes no filter
--    input except a bounded LIMIT, returns a fixed narrow column set, and
--    is executable only by its worker role.
--      list_baselines_pending_stats(p_limit)  (tenant_id, id,
--          model_version_id, reference_pointer) of pending static
--          baselines of active tenants, oldest first.
--      list_retention_policies()  (tenant_id, raw_archive_days) of every
--          tenant with an explicit policy.
--    After discovery the stats worker reads and writes the baseline under
--    SET LOCAL app.tenant_id, fully subject to RLS.

BEGIN;

-- 0. Worker roles, created or checked fail-closed.
DO $$
DECLARE
    rname TEXT;
    r pg_roles%ROWTYPE;
BEGIN
    FOREACH rname IN ARRAY ARRAY['fddp_baseline_stats', 'fddp_archive_retention'] LOOP
        SELECT * INTO r FROM pg_roles WHERE rolname = rname;
        IF NOT FOUND THEN
            EXECUTE format('CREATE ROLE %I LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS', rname);
        ELSE
            IF r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
                RAISE EXCEPTION '% exists with an unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION); refusing to use it', rname;
            END IF;
            IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
                RAISE EXCEPTION '% is a member of another role; refusing to use it', rname;
            END IF;
            IF EXISTS (SELECT 1 FROM pg_class
                        WHERE relnamespace = 'public'::regnamespace AND relowner = r.oid) THEN
                RAISE EXCEPTION '% owns a table; refusing to use it', rname;
            END IF;
            IF NOT r.rolcanlogin THEN
                EXECUTE format('ALTER ROLE %I LOGIN', rname);
            END IF;
        END IF;
    END LOOP;
END
$$;

-- 1. Baseline statistics lifecycle.
ALTER TABLE baselines
    ADD COLUMN stats_status  TEXT NOT NULL DEFAULT 'pending',
    ADD COLUMN stats_error   TEXT,
    ADD COLUMN stats_skipped JSONB;

UPDATE baselines SET stats_status = 'ready' WHERE computed_stats IS NOT NULL;

ALTER TABLE baselines
    ADD CONSTRAINT baselines_stats_status_valid
        CHECK (stats_status IN ('pending', 'ready', 'failed')),
    ADD CONSTRAINT baselines_stats_consistent CHECK (
        (stats_status = 'pending' AND computed_stats IS NULL AND stats_error IS NULL)
        OR (stats_status = 'ready' AND computed_stats IS NOT NULL AND stats_error IS NULL)
        OR (stats_status = 'failed' AND computed_stats IS NULL AND stats_error IS NOT NULL)),
    ADD CONSTRAINT baselines_stats_error_length
        CHECK (stats_error IS NULL OR char_length(stats_error) BETWEEN 1 AND 1024),
    ADD CONSTRAINT baselines_stats_skipped_object
        CHECK (stats_skipped IS NULL OR jsonb_typeof(stats_skipped) = 'object');

CREATE FUNCTION baselines_mark_stats_ready() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, public
AS $$
BEGIN
    IF NEW.computed_stats IS NOT NULL AND NEW.stats_status = 'pending' THEN
        NEW.stats_status := 'ready';
    END IF;
    RETURN NEW;
END
$$;

CREATE TRIGGER baselines_mark_stats_ready
    BEFORE INSERT OR UPDATE OF computed_stats ON baselines
    FOR EACH ROW EXECUTE FUNCTION baselines_mark_stats_ready();

CREATE INDEX idx_baselines_stats_pending ON baselines (created_at, id)
    WHERE stats_status = 'pending';

-- 2. Retention policy format.
ALTER TABLE tenants
    ADD CONSTRAINT tenants_retention_policy_format CHECK (
        retention_policy = '{}'::jsonb
        OR (
            jsonb_typeof(retention_policy) = 'object'
            AND retention_policy - 'version' - 'raw_archive_days' = '{}'::jsonb
            AND retention_policy ? 'version'
            AND retention_policy ? 'raw_archive_days'
            AND retention_policy -> 'version' = '1'::jsonb
            AND jsonb_typeof(retention_policy -> 'raw_archive_days') = 'number'
            -- CASE, not AND: AND does not guarantee the regex runs before
            -- the cast.
            AND CASE WHEN (retention_policy ->> 'raw_archive_days') ~ '^[0-9]{1,5}$'
                     THEN (retention_policy ->> 'raw_archive_days')::integer BETWEEN 1 AND 36500
                     ELSE false END
        ));

-- 3. Grants for the stats worker: read what it needs, write only the three
--    statistics columns. RLS (0013 tenant_isolation, no TO clause) applies.
GRANT SELECT (id, tenant_id, model_version_id, type, reference_pointer, computed_stats,
              stats_status, stats_error, stats_skipped, created_at)
    ON baselines TO fddp_baseline_stats;
GRANT UPDATE (computed_stats, stats_status, stats_error, stats_skipped)
    ON baselines TO fddp_baseline_stats;
GRANT SELECT (id, tenant_id, feature_schema) ON model_versions TO fddp_baseline_stats;

-- 4. Discovery functions.
CREATE FUNCTION list_baselines_pending_stats(p_limit INTEGER)
RETURNS TABLE (
    tenant_id         UUID,
    id                UUID,
    model_version_id  UUID,
    reference_pointer TEXT
)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT baselines.tenant_id, baselines.id, baselines.model_version_id, baselines.reference_pointer
    FROM baselines
    JOIN tenants ON tenants.id = baselines.tenant_id
    WHERE baselines.stats_status = 'pending'
      AND baselines.type = 'static'
      AND tenants.status = 'active'
    ORDER BY baselines.created_at, baselines.id
    LIMIT LEAST(GREATEST(COALESCE(p_limit, 1), 1), 100);
$$;
REVOKE ALL ON FUNCTION list_baselines_pending_stats(INTEGER) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION list_baselines_pending_stats(INTEGER) TO fddp_baseline_stats;

CREATE FUNCTION list_retention_policies()
RETURNS TABLE (
    tenant_id        UUID,
    raw_archive_days INTEGER
)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT tenants.id, (tenants.retention_policy ->> 'raw_archive_days')::integer
    FROM tenants
    WHERE tenants.retention_policy ? 'raw_archive_days'
    ORDER BY tenants.id;
$$;
REVOKE ALL ON FUNCTION list_retention_policies() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION list_retention_policies() TO fddp_archive_retention;

COMMIT;
