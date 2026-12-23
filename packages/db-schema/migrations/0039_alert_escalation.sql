-- 0039_alert_escalation.sql
--
-- Task 39A (ADR-0029; owner decision G2 "Customer sets it", 2026-12-23): an
-- alert rule may say when its alert becomes critical. Two optional settings:
-- a critical threshold, further out than the threshold in the rule's
-- direction, and a number of breaches in a row. A rule with neither works
-- exactly as before.
--
--   alert_rules                     critical_threshold, critical_after (nullable)
--   alert_event_outbox.kind         also 'escalated'
--   alert_engine_critical_settings  the two settings of locked rules
--   alert_engine_open_alert         the rule's open alert with its severity, locked
--   alert_engine_alert_new_critical a new alert that is critical from the start
--   alert_engine_alert_escalate     an open warning becomes critical, once
--   alert_engine_audit_add          (0032, replaced) also accepts alert.escalated
--
-- The other functions of 0032 are unchanged, so an alert engine from before
-- Task 39A keeps working. The new functions follow ADR-0021: the tenant comes
-- from the stored rule or alert, execute for fddp_alert_engine and (test only,
-- the pinned kits) fddp_app. No login, grant or policy changes: the table
-- grants of fddp_alert_rules cover the new columns.
--
-- Requires 0032. STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema
-- README's "Deployment approval" table).

BEGIN;

DO $$
BEGIN
    IF to_regprocedure('alert_engine_audit_add(uuid,uuid,text,uuid,text,bytea,text,text)') IS NULL THEN
        RAISE EXCEPTION '0039: alert_engine_audit_add does not exist; apply 0032 first';
    END IF;
    IF (SELECT count(*) FROM pg_constraint
         WHERE conrelid = 'public.alert_event_outbox'::regclass AND conname = 'alert_event_outbox_kind_check') <> 1 THEN
        RAISE EXCEPTION '0039: alert_event_outbox_kind_check does not exist; apply 0019 first';
    END IF;
END
$$;

-- ---- Rule settings ----

ALTER TABLE alert_rules
    ADD COLUMN critical_threshold DOUBLE PRECISION,
    ADD COLUMN critical_after     INTEGER,
    -- 'NaN' sorts above every number, so the upper bound excludes it too.
    ADD CONSTRAINT alert_rules_critical_threshold_valid CHECK (critical_threshold IS NULL OR (
        critical_threshold > '-Infinity'::double precision AND critical_threshold < 'Infinity'::double precision
        AND CASE WHEN comparison IN ('gt', 'gte') THEN critical_threshold > threshold
                 WHEN comparison IN ('lt', 'lte') THEN critical_threshold < threshold
                 ELSE false END)),
    ADD CONSTRAINT alert_rules_critical_after_valid CHECK (critical_after IS NULL OR critical_after BETWEEN 2 AND 10000);

-- ---- Notification intent ----

ALTER TABLE alert_event_outbox
    DROP CONSTRAINT alert_event_outbox_kind_check,
    ADD CONSTRAINT alert_event_outbox_kind_check CHECK (kind IN ('new', 'renotify', 'escalated'));

-- ---- Read and lock ----

-- Called after alert_engine_rules locked the rules, in the same transaction:
-- a concurrent change of a rule waits, so the settings belong to that row.
CREATE FUNCTION alert_engine_critical_settings(p_rules UUID[])
RETURNS TABLE (alert_rule_id TEXT, critical_threshold DOUBLE PRECISION, critical_after INTEGER)
LANGUAGE sql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT r.id::text, r.critical_threshold, r.critical_after
      FROM alert_rules r
     WHERE r.id = ANY(p_rules) AND (r.critical_threshold IS NOT NULL OR r.critical_after IS NOT NULL);
$$;

CREATE FUNCTION alert_engine_open_alert(p_rule UUID)
RETURNS TABLE (id TEXT, status TEXT, severity TEXT, suppressed_until TIMESTAMPTZ, last_notified_at TIMESTAMPTZ,
               breach_count INTEGER)
LANGUAGE sql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT a.id::text, a.status, a.severity, a.suppressed_until, a.last_notified_at, a.breach_count
      FROM alerts a
     WHERE a.alert_rule_id = p_rule AND a.status IN ('new', 'escalated', 'acknowledged')
       FOR UPDATE;
$$;

-- ---- Alert writes ----

CREATE FUNCTION alert_engine_alert_new_critical(p_rule UUID, p_window_start TIMESTAMPTZ, p_seen_at TIMESTAMPTZ,
                                                p_value DOUBLE PRECISION, p_suppressed_until TIMESTAMPTZ)
RETURNS TEXT
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    new_id TEXT;
BEGIN
    new_id := public.alert_engine_alert_new(p_rule, p_window_start, p_seen_at, p_value, p_suppressed_until);
    UPDATE alerts SET severity = 'critical' WHERE id = new_id::uuid;
    RETURN new_id;
END
$$;

-- An open warning alert (acknowledged or not) becomes critical and escalated.
-- Anything else, a critical alert included, is 42501: an alert escalates at
-- most once. A concept day (p_concept) never moves a time back (Task 29, M4).
CREATE FUNCTION alert_engine_alert_escalate(p_alert UUID, p_window_start TIMESTAMPTZ, p_seen_at TIMESTAMPTZ,
                                            p_value DOUBLE PRECISION, p_suppressed_until TIMESTAMPTZ,
                                            p_concept BOOLEAN)
RETURNS VOID
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    n INTEGER;
BEGIN
    UPDATE alerts
       SET severity = 'critical', status = 'escalated', last_observed_value = p_value, breach_count = breach_count + 1,
           last_window_start = CASE WHEN p_concept THEN GREATEST(last_window_start, p_window_start) ELSE p_window_start END,
           last_seen_at      = CASE WHEN p_concept THEN GREATEST(last_seen_at, p_seen_at) ELSE p_seen_at END,
           suppressed_until  = CASE WHEN p_concept THEN GREATEST(suppressed_until, p_suppressed_until) ELSE p_suppressed_until END,
           last_notified_at  = CASE WHEN p_concept THEN GREATEST(last_notified_at, p_seen_at) ELSE p_seen_at END
     WHERE id = p_alert AND severity = 'warning' AND status IN ('new', 'escalated', 'acknowledged');
    GET DIAGNOSTICS n = ROW_COUNT;
    IF n <> 1 THEN
        RAISE EXCEPTION 'alert_engine_alert_escalate: alert % is not an open warning', p_alert USING ERRCODE = '42501';
    END IF;
END
$$;

-- ---- Audit: 0032's function with one more action (grants are kept) ----

CREATE OR REPLACE FUNCTION alert_engine_audit_add(p_event UUID, p_tenant UUID, p_action TEXT, p_alert UUID, p_summary TEXT,
                                                  p_payload BYTEA, p_payload_sha256 TEXT, p_trace TEXT)
RETURNS VOID
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
BEGIN
    IF p_action IS NULL OR p_action NOT IN ('alert.created', 'alert.reminder_issued', 'alert.escalated') THEN
        RAISE EXCEPTION 'alert_engine_audit_add: action % is not the alert engine''s', p_action USING ERRCODE = '42501';
    END IF;
    IF p_payload IS NULL OR p_payload_sha256 IS NULL OR encode(sha256(p_payload), 'hex') <> p_payload_sha256 THEN
        RAISE EXCEPTION 'alert_engine_audit_add: the digest does not match the payload' USING ERRCODE = '42501';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM alerts a WHERE a.id = p_alert AND a.tenant_id = p_tenant) THEN
        RAISE EXCEPTION 'alert_engine_audit_add: alert % is not the tenant''s', p_alert USING ERRCODE = '42501';
    END IF;
    INSERT INTO audit_outbox (event_id, tenant_id, action, resource_type, resource_id, actor_subject, actor_type,
                              summary, payload, payload_sha256, trace_id)
    VALUES (p_event, p_tenant, p_action, 'alert', p_alert::text, 'alert-engine', 'system',
            p_summary, p_payload, p_payload_sha256, coalesce(p_trace, ''));
END
$$;

-- ---- Execute rights ----

REVOKE ALL ON FUNCTION
    alert_engine_critical_settings(UUID[]),
    alert_engine_open_alert(UUID),
    alert_engine_alert_new_critical(UUID, TIMESTAMPTZ, TIMESTAMPTZ, DOUBLE PRECISION, TIMESTAMPTZ),
    alert_engine_alert_escalate(UUID, TIMESTAMPTZ, TIMESTAMPTZ, DOUBLE PRECISION, TIMESTAMPTZ, BOOLEAN) FROM PUBLIC;

GRANT EXECUTE ON FUNCTION
    alert_engine_critical_settings(UUID[]),
    alert_engine_open_alert(UUID),
    alert_engine_alert_new_critical(UUID, TIMESTAMPTZ, TIMESTAMPTZ, DOUBLE PRECISION, TIMESTAMPTZ),
    alert_engine_alert_escalate(UUID, TIMESTAMPTZ, TIMESTAMPTZ, DOUBLE PRECISION, TIMESTAMPTZ, BOOLEAN)
    TO fddp_alert_engine, fddp_app;

-- ---- Self-check: only those two logins, besides the owner, may run them ----
DO $$
DECLARE
    f REGPROCEDURE;
    bad TEXT;
BEGIN
    FOREACH f IN ARRAY ARRAY[
        'alert_engine_critical_settings(uuid[])',
        'alert_engine_open_alert(uuid)',
        'alert_engine_alert_new_critical(uuid,timestamptz,timestamptz,double precision,timestamptz)',
        'alert_engine_alert_escalate(uuid,timestamptz,timestamptz,double precision,timestamptz,boolean)',
        'alert_engine_audit_add(uuid,uuid,text,uuid,text,bytea,text,text)']::regprocedure[] LOOP
        SELECT string_agg(coalesce(r.rolname, 'PUBLIC'), ', ') INTO bad
          FROM pg_proc p, aclexplode(p.proacl) a LEFT JOIN pg_roles r ON r.oid = a.grantee
         WHERE p.oid = f AND a.grantee <> p.proowner AND coalesce(r.rolname, 'PUBLIC') NOT IN ('fddp_alert_engine', 'fddp_app');
        IF bad IS NOT NULL THEN
            RAISE EXCEPTION '0039: % may be executed by %', f, bad;
        END IF;
        IF NOT has_function_privilege('fddp_alert_engine', f, 'EXECUTE') THEN
            RAISE EXCEPTION '0039: fddp_alert_engine may not execute %', f;
        END IF;
    END LOOP;
END
$$;

COMMIT;
