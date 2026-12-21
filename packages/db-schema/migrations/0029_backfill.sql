-- 0029_backfill.sql
--
-- Task 28 (ADR-0018; EDD Phase 4 part 3, owner decisions F1-F8,
-- 2026-12-19): backfill and reprocessing, OLTP side.
--
-- 1. reprocess_jobs: one row per reprocess job (POST
--    /v1/models/{id}/versions/{version_id}/reprocess). The model registry
--    (fddp_registry, cut over to tenant assertions in 0026) creates, lists,
--    reads and cancels jobs; tenant_isolation (app.tenant_id) and the
--    restrictive tenant_assertion policy apply to it as to every request
--    path table.
-- 2. fddp_registry also reads baselines (a job's baseline must belong to
--    the version and have statistics) and may change only a job's
--    status, cancel_requested, finished_at and expires_at (cancel).
--    fddp_query reads a job's id, tenant and version only (the drift
--    endpoint's reprocess_job_id must name a job of the path's version).
-- 3. The backfill pool's login, fddp_backfill (one login per worker,
--    ADR-0012), created without a password and checked fail-closed as in
--    0024. It has no table privilege: SECURITY DEFINER functions (the
--    0022/0027 pattern) claim pending jobs, read a job's inputs, record
--    progress and the outcome, and list and mark jobs whose results have
--    expired.
--
-- Additive: one new table; no existing table, policy or grant is dropped or
-- narrowed. Requires 0026 (fddp_auth) and 0027.
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

DO $$
DECLARE
    r pg_roles%ROWTYPE;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'fddp_batch') THEN
        RAISE EXCEPTION 'fddp_batch does not exist; apply 0027 first';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'fddp_registry')
       OR NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'fddp_query') THEN
        RAISE EXCEPTION 'fddp_registry or fddp_query does not exist; apply 0024 first';
    END IF;
    IF to_regprocedure('fddp_auth.current_tenant()') IS NULL THEN
        RAISE EXCEPTION 'fddp_auth.current_tenant() does not exist; apply 0026 first';
    END IF;
    SELECT * INTO r FROM pg_roles WHERE rolname = 'fddp_backfill';
    IF NOT FOUND THEN
        CREATE ROLE fddp_backfill LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    ELSE
        IF r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
            RAISE EXCEPTION 'fddp_backfill exists with an unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION); refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
            RAISE EXCEPTION 'fddp_backfill is a member of another role; refusing to use it';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relowner = r.oid) THEN
            RAISE EXCEPTION 'fddp_backfill owns a table; refusing to use it';
        END IF;
        IF NOT r.rolcanlogin THEN
            ALTER ROLE fddp_backfill LOGIN;
        END IF;
    END IF;
END
$$;

-- ---- Jobs ----
CREATE TABLE reprocess_jobs (
    id                UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id         UUID        NOT NULL REFERENCES tenants(id),
    model_id          UUID        NOT NULL REFERENCES models(id),
    model_version_id  UUID        NOT NULL REFERENCES model_versions(id),
    baseline_id       UUID        NOT NULL REFERENCES baselines(id),
    from_day          DATE        NOT NULL,
    to_day            DATE        NOT NULL,
    detector_version  TEXT        NULL,
    status            TEXT        NOT NULL DEFAULT 'pending',
    cancel_requested  BOOLEAN     NOT NULL DEFAULT false,
    days_total        INTEGER     NOT NULL,
    days_done         INTEGER     NOT NULL DEFAULT 0,
    error_code        TEXT        NULL,
    error_day         DATE        NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at        TIMESTAMPTZ NULL,
    finished_at       TIMESTAMPTZ NULL,
    expires_at        TIMESTAMPTZ NULL,
    results_purged_at TIMESTAMPTZ NULL,

    CONSTRAINT reprocess_jobs_status CHECK (status IN ('pending', 'running', 'completed', 'failed', 'cancelled')),
    CONSTRAINT reprocess_jobs_range CHECK (to_day >= from_day AND days_total = (to_day - from_day) + 1),
    CONSTRAINT reprocess_jobs_days_total CHECK (days_total BETWEEN 1 AND 366),
    CONSTRAINT reprocess_jobs_days_done CHECK (days_done BETWEEN 0 AND days_total),
    CONSTRAINT reprocess_jobs_detector_version CHECK (detector_version IS NULL OR detector_version ~ '^[0-9A-Za-z.+-]{1,32}$'),
    CONSTRAINT reprocess_jobs_error_code CHECK (error_code IS NULL OR error_code ~ '^[a-z_]{1,40}$'),
    CONSTRAINT reprocess_jobs_finished CHECK (
        (status IN ('pending', 'running')) = (finished_at IS NULL)
    )
);
CREATE INDEX reprocess_jobs_pending ON reprocess_jobs (created_at, id) WHERE status = 'pending';
CREATE INDEX reprocess_jobs_version ON reprocess_jobs (tenant_id, model_version_id, created_at DESC, id DESC);
CREATE INDEX reprocess_jobs_expired ON reprocess_jobs (expires_at) WHERE results_purged_at IS NULL AND expires_at IS NOT NULL;

ALTER TABLE reprocess_jobs ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON reprocess_jobs
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
-- Task 25 (ADR-0015): the request path admits only the verified tenant; for
-- all six cut-over logins, as 0026 does for every request-path table.
CREATE POLICY tenant_assertion ON reprocess_jobs AS RESTRICTIVE FOR ALL
    TO fddp_registry, fddp_ingestion, fddp_baseline, fddp_query, fddp_alert_rules, fddp_notification
    USING (tenant_id = (SELECT fddp_auth.current_tenant()))
    WITH CHECK (tenant_id = (SELECT fddp_auth.current_tenant()));
REVOKE ALL ON reprocess_jobs FROM PUBLIC;

-- ---- The model registry ----
GRANT SELECT ON baselines TO fddp_registry;
GRANT SELECT, INSERT ON reprocess_jobs TO fddp_registry;
GRANT UPDATE (status, cancel_requested, finished_at, expires_at) ON reprocess_jobs TO fddp_registry;

-- ---- The query service ----
GRANT SELECT (id, tenant_id, model_version_id) ON reprocess_jobs TO fddp_query;

-- ---- The backfill pool (fddp_backfill): definer functions only ----

-- Claims up to p_limit pending jobs, oldest first, at most one running job
-- per tenant (owner decision F5) and only for active tenants; returns the
-- claimed jobs. Claims are serialized by a transaction advisory lock, so
-- two pollers never claim two jobs of one tenant.
CREATE FUNCTION backfill_claim_jobs(p_limit integer)
RETURNS TABLE (job_id UUID, tenant_id UUID, model_version_id UUID)
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    j record;
    seen UUID[] := ARRAY[]::UUID[];
    n integer := 0;
BEGIN
    IF p_limit IS NULL OR p_limit < 1 OR p_limit > 64 THEN
        RAISE EXCEPTION 'backfill_claim_jobs: limit must be 1-64' USING ERRCODE = '22023';
    END IF;
    PERFORM pg_advisory_xact_lock(hashtext('fddp_backfill_claim'));
    FOR j IN
        SELECT rj.id, rj.tenant_id, rj.model_version_id
          FROM reprocess_jobs rj
          JOIN tenants t ON t.id = rj.tenant_id
         WHERE rj.status = 'pending'
           AND t.status = 'active'
           AND NOT EXISTS (SELECT 1 FROM reprocess_jobs x WHERE x.tenant_id = rj.tenant_id AND x.status = 'running')
         ORDER BY rj.created_at, rj.id
         FOR UPDATE OF rj
    LOOP
        CONTINUE WHEN j.tenant_id = ANY (seen);
        UPDATE reprocess_jobs SET status = 'running', started_at = now() WHERE id = j.id;
        seen := seen || j.tenant_id;
        job_id := j.id;
        tenant_id := j.tenant_id;
        model_version_id := j.model_version_id;
        RETURN NEXT;
        n := n + 1;
        EXIT WHEN n >= p_limit;
    END LOOP;
END
$$;

-- The running jobs (a restarted worker resumes their workflows).
CREATE FUNCTION backfill_running_jobs()
RETURNS TABLE (job_id UUID, tenant_id UUID, model_version_id UUID)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT id, reprocess_jobs.tenant_id, reprocess_jobs.model_version_id
      FROM reprocess_jobs
     WHERE status = 'running'
     ORDER BY started_at, id;
$$;

-- One job's inputs: its range, progress, cancellation flag, the baseline's
-- statistics (the baseline must still belong to the job's version and
-- tenant) and the tenant's raw-archive retention in days (NULL = forever).
CREATE FUNCTION backfill_job_inputs(p_job UUID)
RETURNS TABLE (
    tenant_id        UUID,
    model_version_id UUID,
    baseline_id      UUID,
    computed_stats   JSONB,
    from_day         DATE,
    to_day           DATE,
    days_done        INTEGER,
    status           TEXT,
    cancel_requested BOOLEAN,
    raw_archive_days INTEGER
)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT rj.tenant_id, rj.model_version_id, rj.baseline_id, b.computed_stats, rj.from_day, rj.to_day,
           rj.days_done, rj.status, rj.cancel_requested,
           CASE WHEN jsonb_typeof(t.retention_policy -> 'raw_archive_days') = 'number'
                THEN (t.retention_policy ->> 'raw_archive_days')::integer END
      FROM reprocess_jobs rj
      JOIN tenants t ON t.id = rj.tenant_id
      LEFT JOIN baselines b ON b.id = rj.baseline_id AND b.model_version_id = rj.model_version_id
                           AND b.tenant_id = rj.tenant_id
     WHERE rj.id = p_job;
$$;

-- Progress of a running job (only forward); returns whether a cancel was
-- requested, or NULL when the job is not running.
CREATE FUNCTION backfill_job_progress(p_job UUID, p_days_done integer)
RETURNS BOOLEAN
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    cancel BOOLEAN;
BEGIN
    UPDATE reprocess_jobs
       SET days_done = GREATEST(days_done, LEAST(p_days_done, days_total))
     WHERE id = p_job AND status = 'running'
    RETURNING cancel_requested INTO cancel;
    RETURN cancel;
END
$$;

-- The outcome of a running job: completed, failed (with an error code and
-- the failed day) or cancelled; its results expire after p_result_days.
CREATE FUNCTION backfill_job_finish(p_job UUID, p_status TEXT, p_error_code TEXT, p_error_day DATE,
                                    p_result_days integer)
RETURNS BOOLEAN
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    n integer;
BEGIN
    IF p_status IS NULL OR p_status NOT IN ('completed', 'failed', 'cancelled') THEN
        RAISE EXCEPTION 'backfill_job_finish: status must be completed, failed or cancelled' USING ERRCODE = '22023';
    END IF;
    IF p_result_days IS NULL OR p_result_days < 1 OR p_result_days > 3660 THEN
        RAISE EXCEPTION 'backfill_job_finish: result days must be 1-3660' USING ERRCODE = '22023';
    END IF;
    IF (p_status = 'failed') <> (p_error_code IS NOT NULL) THEN
        RAISE EXCEPTION 'backfill_job_finish: an error code is required for failed and only for failed' USING ERRCODE = '22023';
    END IF;
    UPDATE reprocess_jobs
       SET status = p_status, error_code = p_error_code, error_day = p_error_day,
           finished_at = now(), expires_at = now() + make_interval(days => p_result_days),
           days_done = CASE WHEN p_status = 'completed' THEN days_total ELSE days_done END
     WHERE id = p_job AND status = 'running';
    GET DIAGNOSTICS n = ROW_COUNT;
    RETURN n = 1;
END
$$;

-- Finished jobs whose results have expired and are not yet purged.
CREATE FUNCTION backfill_expired_jobs(p_limit integer)
RETURNS TABLE (job_id UUID)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT id FROM reprocess_jobs
     WHERE results_purged_at IS NULL AND expires_at IS NOT NULL AND expires_at <= now()
     ORDER BY expires_at, id
     LIMIT LEAST(GREATEST(COALESCE(p_limit, 0), 0), 1000);
$$;

-- Records that the metrics rows of these expired jobs were deleted.
CREATE FUNCTION backfill_mark_purged(p_jobs UUID[])
RETURNS integer
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    n integer;
BEGIN
    IF coalesce(cardinality(p_jobs), 0) > 1000 THEN
        RAISE EXCEPTION 'backfill_mark_purged: at most 1000 jobs' USING ERRCODE = '22023';
    END IF;
    UPDATE reprocess_jobs SET results_purged_at = now()
     WHERE id = ANY (p_jobs) AND results_purged_at IS NULL AND expires_at IS NOT NULL AND expires_at <= now();
    GET DIAGNOSTICS n = ROW_COUNT;
    RETURN n;
END
$$;

REVOKE ALL ON FUNCTION
    backfill_claim_jobs(integer),
    backfill_running_jobs(),
    backfill_job_inputs(UUID),
    backfill_job_progress(UUID, integer),
    backfill_job_finish(UUID, TEXT, TEXT, DATE, integer),
    backfill_expired_jobs(integer),
    backfill_mark_purged(UUID[]) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION
    backfill_claim_jobs(integer),
    backfill_running_jobs(),
    backfill_job_inputs(UUID),
    backfill_job_progress(UUID, integer),
    backfill_job_finish(UUID, TEXT, TEXT, DATE, integer),
    backfill_expired_jobs(integer),
    backfill_mark_purged(UUID[]) TO fddp_backfill;

COMMIT;
