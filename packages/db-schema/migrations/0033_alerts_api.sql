-- 0033_alerts_api.sql
--
-- Task 33 (ADR-0023; owner decisions A1-A5, 2026-12-21): the alerts inbox.
-- The alert-rule service serves GET /v1/alerts and PATCH /v1/alerts/{id}
-- (acknowledge, resolve) as its own login, fddp_alert_rules.
--
-- 1. fddp_alert_rules gets SELECT on alerts and UPDATE of exactly two
--    columns, status and resolved_at. It already reads alert_rules and
--    model_versions (0024) for an alert's context, and writes audit_outbox.
--    alerts stays under row-level security and 0026's restrictive
--    tenant-assertion policy, so the login sees and changes only the
--    asserted tenant's alerts.
-- 2. One index for the inbox's newest-first keyset paging per tenant.
--
-- Additive: no table, column, policy or function changes; no new login.
-- Fails closed, before any change, when fddp_alert_rules is missing or
-- unsafe; a self-check at the end requires exactly these alerts privileges.
-- Requires 0019 (the evidence columns) and 0026.
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

DO $$
DECLARE
    r pg_roles%ROWTYPE;
BEGIN
    SELECT * INTO r FROM pg_roles WHERE rolname = 'fddp_alert_rules';
    IF NOT FOUND THEN
        RAISE EXCEPTION 'fddp_alert_rules does not exist; apply 0024 first';
    END IF;
    IF r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
        RAISE EXCEPTION 'fddp_alert_rules exists with an unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION); refusing to use it';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
        RAISE EXCEPTION 'fddp_alert_rules is a member of another role; refusing to use it';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relowner = r.oid) THEN
        RAISE EXCEPTION 'fddp_alert_rules owns a table; refusing to use it';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM information_schema.columns
                    WHERE table_schema = 'public' AND table_name = 'alerts' AND column_name = 'breach_count') THEN
        RAISE EXCEPTION 'alerts has no evidence columns; apply 0019 first';
    END IF;
    IF to_regnamespace('fddp_auth') IS NULL THEN
        RAISE EXCEPTION 'fddp_auth does not exist; apply 0026 first';
    END IF;
END
$$;

GRANT SELECT ON alerts TO fddp_alert_rules;
GRANT UPDATE (status, resolved_at) ON alerts TO fddp_alert_rules;

CREATE INDEX IF NOT EXISTS idx_alerts_tenant_triggered ON alerts (tenant_id, triggered_at DESC, id DESC);

-- ---- Self-check: exactly SELECT and UPDATE (status, resolved_at) on alerts ----
DO $$
DECLARE
    c TEXT;
BEGIN
    IF NOT has_table_privilege('fddp_alert_rules', 'alerts', 'SELECT') THEN
        RAISE EXCEPTION '0033: fddp_alert_rules cannot read alerts';
    END IF;
    IF has_table_privilege('fddp_alert_rules', 'alerts', 'INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER') THEN
        RAISE EXCEPTION '0033: fddp_alert_rules holds a table-wide write privilege on alerts';
    END IF;
    FOR c IN SELECT column_name FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'alerts' LOOP
        IF has_column_privilege('fddp_alert_rules', 'alerts', c, 'UPDATE') <> (c IN ('status', 'resolved_at')) THEN
            RAISE EXCEPTION '0033: fddp_alert_rules has the wrong UPDATE privilege on alerts.%', c;
        END IF;
        IF has_column_privilege('fddp_alert_rules', 'alerts', c, 'INSERT, REFERENCES') THEN
            RAISE EXCEPTION '0033: fddp_alert_rules has an INSERT or REFERENCES privilege on alerts.%', c;
        END IF;
    END LOOP;
END
$$;

COMMIT;
