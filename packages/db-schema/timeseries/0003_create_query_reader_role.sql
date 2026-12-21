-- timeseries/0003_create_query_reader_role.sql
--
-- Task 17 (ADR-0004): the read-only runtime role of apps/query-service.
--
-- fddp_metrics_reader may only SELECT drift_metrics. It is subject to the
-- existing tenant_isolation RLS policy from 0001 (that policy has no TO
-- clause, so it applies to every role that is not the table owner): the
-- query-service sets `SET LOCAL app.tenant_id` in every transaction and
-- sees nothing without it.
--
-- Additive only: 0001 and 0002 are not altered. Safe to re-run:
--   * the role is created only if missing;
--   * a pre-existing role with any attribute beyond LOGIN — SUPERUSER,
--     BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION — that is a member
--     of any other role (which would let it inherit e.g.
--     fddp_metrics_app's INSERT/UPDATE), or that OWNS drift_metrics (the
--     table owner is exempt from the non-FORCE tenant_isolation policy and
--     holds every privilege regardless of grants) makes this migration
--     FAIL. Such a role is never silently accepted or normalized, and
--     ownership is never transferred: it was configured by someone else
--     and needs an operator decision. All checks run before anything is
--     changed, so a failed run alters nothing;
--   * REVOKE ALL + GRANT SELECT leaves exactly SELECT on drift_metrics,
--     whatever was granted before (only this role's privileges on this
--     one table are touched).
--
-- No password is set here. Credentials are a deployment secret (EDD §28):
-- the operator sets one out of band, e.g.
--   ALTER ROLE fddp_metrics_reader PASSWORD '...';
-- and supplies it to the query-service as TIMESCALE_PASSWORD.
--
-- Run as the owner of drift_metrics (the role that applied 0001; fddp_dev
-- locally), which must also have CREATEROLE (or be a superuser).

DO $$
DECLARE
    r pg_roles%ROWTYPE;
BEGIN
    SELECT * INTO r FROM pg_roles WHERE rolname = 'fddp_metrics_reader';
    IF NOT FOUND THEN
        CREATE ROLE fddp_metrics_reader
            LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    ELSE
        IF r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
            RAISE EXCEPTION 'fddp_metrics_reader exists with an unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION); refusing to use it as the read-only query role';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
            RAISE EXCEPTION 'fddp_metrics_reader is a member of another role; refusing to use it as the read-only query role';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_class WHERE oid = 'drift_metrics'::regclass AND relowner = r.oid) THEN
            RAISE EXCEPTION 'fddp_metrics_reader owns drift_metrics (the owner bypasses row-level security); refusing to use it as the read-only query role';
        END IF;
        IF NOT r.rolcanlogin THEN
            ALTER ROLE fddp_metrics_reader LOGIN;
        END IF;
    END IF;
END
$$;

REVOKE ALL ON drift_metrics FROM fddp_metrics_reader;
GRANT SELECT ON drift_metrics TO fddp_metrics_reader;
