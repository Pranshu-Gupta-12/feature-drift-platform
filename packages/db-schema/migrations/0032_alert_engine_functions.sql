-- 0032_alert_engine_functions.sql
--
-- Task 31 (ADR-0021; owner decisions A1-A3, 2026-12-20): narrow the alert
-- engine login. fddp_alert_engine, the last worker login scoped by the
-- caller-settable app.tenant_id (ADR-0015 A2, threat T2), loses every table
-- and sequence privilege and gets one SECURITY DEFINER function per step of
-- an evaluation (A1). Each function takes the tenant from the stored rule or
-- alert; none reads app.tenant_id. The engine keeps its decision logic and
-- its one transaction per measurement event, so the crash hooks between the
-- steps stay. A stolen password of the login can then only do the alert
-- engine's job, for any tenant.
--
--   alert_engine_rules           matching enabled rules, locked (FOR NO KEY UPDATE)
--   alert_engine_states          the rules' evaluation state
--   alert_engine_lock_open       the rule's open alert, locked (FOR UPDATE)
--   alert_engine_alert_new       a new alert (threshold and comparison from the rule)
--   alert_engine_alert_evidence  evidence on an open alert (stream or concept)
--   alert_engine_alert_reminder  a reminder on an open alert (stream or concept)
--   alert_engine_state_upsert    the rule's evaluation state (stream or concept)
--   alert_engine_outbox_add      the notification intent (alert_event_outbox)
--   alert_engine_audit_add       the engine's audit record (A2): alert.created or
--                                alert.reminder_issued about an existing alert of
--                                the given tenant; actor fixed to system alert-engine
--   alert_engine_quarantine_add  an unprocessable record (no tenant-owned table)
--
-- Errors match what the replaced statements raise: a missing rule or alert
-- is 23503 (as the foreign keys), a second open alert 23505, a CHECK 23514.
-- 42501 marks a refusal the replaced statements could not express: an alert
-- that is not open, or an audit record that is not the engine's.
--
-- fddp_app (test only, the pinned kits; ADR-0020 W3, scope note A3
-- correction) may execute all ten: the kits run the alert engine as fddp_app
-- and it writes its audit record through alert_engine_audit_add. fddp_app
-- keeps its own table grants; nothing widens.
--
-- Not changed: no table, column or policy (the policies naming
-- fddp_alert_engine stay and are inert); concept_queue_claim and
-- concept_queue_finish (0030); the relay login fddp_alert_relay.
--
-- Fail-closed: a missing login, or a fddp_alert_engine with an unsafe
-- attribute, a role membership or an owned table, stops the migration before
-- any change; at the end, any remaining table, column or sequence privilege
-- of fddp_alert_engine stops it too. Requires 0024 and 0030.
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

DO $$
DECLARE
    r pg_roles%ROWTYPE;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'fddp_app') THEN
        RAISE EXCEPTION 'fddp_app does not exist; apply 0013 first';
    END IF;
    SELECT * INTO r FROM pg_roles WHERE rolname = 'fddp_alert_engine';
    IF NOT FOUND THEN
        RAISE EXCEPTION 'fddp_alert_engine does not exist; apply 0024 and 0030 first';
    END IF;
    IF r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
        RAISE EXCEPTION 'fddp_alert_engine exists with an unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION); refusing to use it';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
        RAISE EXCEPTION 'fddp_alert_engine is a member of another role; refusing to use it';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relowner = r.oid) THEN
        RAISE EXCEPTION 'fddp_alert_engine owns a table; refusing to use it';
    END IF;
    IF to_regprocedure('concept_queue_claim(integer)') IS NULL THEN
        RAISE EXCEPTION 'concept_queue_claim(integer) does not exist; apply 0030 first';
    END IF;
END
$$;

-- ---- Read and lock ----

-- The event's version's enabled rules for the given features and metrics,
-- locked in id order. An event whose tenant does not own the rules matches
-- nothing (the rule's tenant must equal p_tenant), as with row-level
-- security before.
CREATE FUNCTION alert_engine_rules(p_version UUID, p_tenant UUID, p_features TEXT[], p_metrics TEXT[])
RETURNS TABLE (id TEXT, feature_name TEXT, metric_type TEXT, threshold DOUBLE PRECISION, comparison TEXT,
               suppression_window TEXT, model_id TEXT)
LANGUAGE sql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT r.id::text, r.feature_name, r.metric_type, r.threshold, r.comparison, r.suppression_window, mv.model_id::text
      FROM alert_rules r
      JOIN model_versions mv ON mv.id = r.model_version_id AND mv.tenant_id = r.tenant_id
     WHERE r.model_version_id = p_version AND r.tenant_id = p_tenant AND r.enabled
       AND (r.feature_name, r.metric_type) IN (SELECT f, m FROM unnest(p_features, p_metrics) AS u(f, m))
     ORDER BY r.id
       FOR NO KEY UPDATE OF r;
$$;

CREATE FUNCTION alert_engine_states(p_rules UUID[])
RETURNS TABLE (alert_rule_id TEXT, last_window_start TIMESTAMPTZ, consecutive_breaches INTEGER)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT e.alert_rule_id::text, e.last_window_start, e.consecutive_breaches
      FROM alert_rule_evaluations e
     WHERE e.alert_rule_id = ANY(p_rules);
$$;

CREATE FUNCTION alert_engine_lock_open(p_rule UUID)
RETURNS TABLE (id TEXT, status TEXT, suppressed_until TIMESTAMPTZ, last_notified_at TIMESTAMPTZ, breach_count INTEGER)
LANGUAGE sql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT a.id::text, a.status, a.suppressed_until, a.last_notified_at, a.breach_count
      FROM alerts a
     WHERE a.alert_rule_id = p_rule AND a.status IN ('new', 'escalated', 'acknowledged')
       FOR UPDATE;
$$;

-- ---- Alert writes ----

-- A new alert of the rule's tenant; threshold and comparison at trigger are
-- the rule's (the engine read the same locked row). A missing rule is 23503.
CREATE FUNCTION alert_engine_alert_new(p_rule UUID, p_window_start TIMESTAMPTZ, p_seen_at TIMESTAMPTZ,
                                       p_value DOUBLE PRECISION, p_suppressed_until TIMESTAMPTZ)
RETURNS TEXT
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    rule_tenant UUID;
    rule_threshold DOUBLE PRECISION;
    rule_comparison TEXT;
    new_id UUID;
BEGIN
    SELECT r.tenant_id, r.threshold, r.comparison INTO rule_tenant, rule_threshold, rule_comparison
      FROM alert_rules r WHERE r.id = p_rule;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'alert_engine_alert_new: rule % does not exist', p_rule USING ERRCODE = '23503';
    END IF;
    INSERT INTO alerts (alert_rule_id, tenant_id, severity, status, first_window_start, last_window_start, last_seen_at,
                        last_observed_value, breach_count, suppressed_until, last_notified_at, threshold_at_trigger,
                        comparison_at_trigger)
    VALUES (p_rule, rule_tenant, 'warning', 'new', p_window_start, p_window_start, p_seen_at, p_value, 1,
            p_suppressed_until, p_seen_at, rule_threshold, rule_comparison)
    RETURNING alerts.id INTO new_id;
    RETURN new_id::text;
END
$$;

-- Evidence on an open alert. A concept day (p_concept) never moves the
-- window columns back (Task 29, M4). An alert that is not open is 42501.
CREATE FUNCTION alert_engine_alert_evidence(p_alert UUID, p_window_start TIMESTAMPTZ, p_seen_at TIMESTAMPTZ,
                                            p_value DOUBLE PRECISION, p_concept BOOLEAN)
RETURNS VOID
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    n INTEGER;
BEGIN
    IF p_concept THEN
        UPDATE alerts SET last_window_start = GREATEST(last_window_start, p_window_start),
                          last_seen_at = GREATEST(last_seen_at, p_seen_at),
                          last_observed_value = p_value, breach_count = breach_count + 1
         WHERE id = p_alert AND status IN ('new', 'escalated', 'acknowledged');
    ELSE
        UPDATE alerts SET last_window_start = p_window_start, last_seen_at = p_seen_at,
                          last_observed_value = p_value, breach_count = breach_count + 1
         WHERE id = p_alert AND status IN ('new', 'escalated', 'acknowledged');
    END IF;
    GET DIAGNOSTICS n = ROW_COUNT;
    IF n <> 1 THEN
        RAISE EXCEPTION 'alert_engine_alert_evidence: alert % is not open', p_alert USING ERRCODE = '42501';
    END IF;
END
$$;

CREATE FUNCTION alert_engine_alert_reminder(p_alert UUID, p_window_start TIMESTAMPTZ, p_seen_at TIMESTAMPTZ,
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
    IF p_concept THEN
        UPDATE alerts SET last_window_start = GREATEST(last_window_start, p_window_start),
                          last_seen_at = GREATEST(last_seen_at, p_seen_at),
                          last_observed_value = p_value, breach_count = breach_count + 1,
                          suppressed_until = p_suppressed_until, last_notified_at = p_seen_at
         WHERE id = p_alert AND status IN ('new', 'escalated', 'acknowledged');
    ELSE
        UPDATE alerts SET last_window_start = p_window_start, last_seen_at = p_seen_at,
                          last_observed_value = p_value, breach_count = breach_count + 1,
                          suppressed_until = p_suppressed_until, last_notified_at = p_seen_at
         WHERE id = p_alert AND status IN ('new', 'escalated', 'acknowledged');
    END IF;
    GET DIAGNOSTICS n = ROW_COUNT;
    IF n <> 1 THEN
        RAISE EXCEPTION 'alert_engine_alert_reminder: alert % is not open', p_alert USING ERRCODE = '42501';
    END IF;
END
$$;

-- ---- Evaluation state ----

-- The rule's state, tenant from the rule. A concept day never moves the
-- watermark back (Task 29). A missing rule is 23503.
CREATE FUNCTION alert_engine_state_upsert(p_rule UUID, p_window_start TIMESTAMPTZ, p_value DOUBLE PRECISION,
                                          p_breached BOOLEAN, p_consecutive INTEGER, p_concept BOOLEAN)
RETURNS VOID
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    rule_tenant UUID;
BEGIN
    SELECT r.tenant_id INTO rule_tenant FROM alert_rules r WHERE r.id = p_rule;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'alert_engine_state_upsert: rule % does not exist', p_rule USING ERRCODE = '23503';
    END IF;
    IF p_concept THEN
        INSERT INTO alert_rule_evaluations (alert_rule_id, tenant_id, last_window_start, last_value, last_breached,
                                            consecutive_breaches)
        VALUES (p_rule, rule_tenant, p_window_start, p_value, p_breached, p_consecutive)
        ON CONFLICT (alert_rule_id) DO UPDATE
           SET last_window_start = GREATEST(alert_rule_evaluations.last_window_start, EXCLUDED.last_window_start),
               last_value = EXCLUDED.last_value, last_breached = EXCLUDED.last_breached,
               consecutive_breaches = EXCLUDED.consecutive_breaches, updated_at = now();
    ELSE
        INSERT INTO alert_rule_evaluations (alert_rule_id, tenant_id, last_window_start, last_value, last_breached,
                                            consecutive_breaches)
        VALUES (p_rule, rule_tenant, p_window_start, p_value, p_breached, p_consecutive)
        ON CONFLICT (alert_rule_id) DO UPDATE
           SET last_window_start = EXCLUDED.last_window_start, last_value = EXCLUDED.last_value,
               last_breached = EXCLUDED.last_breached, consecutive_breaches = EXCLUDED.consecutive_breaches,
               updated_at = now();
    END IF;
END
$$;

-- ---- Notification intent ----

-- One alert_event_outbox row, tenant from the alert. A missing alert is
-- 23503; a kind other than new or renotify fails the table's CHECK (23514).
CREATE FUNCTION alert_engine_outbox_add(p_event UUID, p_alert UUID, p_kind TEXT, p_payload BYTEA)
RETURNS VOID
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    alert_tenant UUID;
BEGIN
    SELECT a.tenant_id INTO alert_tenant FROM alerts a WHERE a.id = p_alert;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'alert_engine_outbox_add: alert % does not exist', p_alert USING ERRCODE = '23503';
    END IF;
    INSERT INTO alert_event_outbox (event_id, tenant_id, alert_id, kind, payload)
    VALUES (p_event, alert_tenant, p_alert, p_kind, p_payload);
END
$$;

-- ---- Audit (owner decision A2) ----

-- The engine's audit record: alert.created or alert.reminder_issued about an
-- existing alert of p_tenant, actor system alert-engine. The digest must be
-- the SHA-256 of the payload. Anything else is 42501.
CREATE FUNCTION alert_engine_audit_add(p_event UUID, p_tenant UUID, p_action TEXT, p_alert UUID, p_summary TEXT,
                                       p_payload BYTEA, p_payload_sha256 TEXT, p_trace TEXT)
RETURNS VOID
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
BEGIN
    IF p_action IS NULL OR p_action NOT IN ('alert.created', 'alert.reminder_issued') THEN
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

-- ---- Quarantine ----

-- An unprocessable record, once per position and bytes. The decoded ids are
-- untrusted and never used for access control.
CREATE FUNCTION alert_engine_quarantine_add(p_topic TEXT, p_partition INTEGER, p_offset BIGINT, p_reason TEXT,
                                            p_value BYTEA, p_sha256 TEXT, p_event_id TEXT, p_tenant_id TEXT)
RETURNS VOID
LANGUAGE sql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    INSERT INTO alert_engine_quarantine (topic, kafka_partition, kafka_offset, reason, record_value, record_sha256,
                                         event_id, tenant_id)
    VALUES (p_topic, p_partition, p_offset, p_reason, p_value, p_sha256, p_event_id, p_tenant_id)
    ON CONFLICT (topic, kafka_partition, kafka_offset, record_sha256) DO NOTHING;
$$;

-- ---- Execute rights ----

REVOKE ALL ON FUNCTION
    alert_engine_rules(UUID, UUID, TEXT[], TEXT[]),
    alert_engine_states(UUID[]),
    alert_engine_lock_open(UUID),
    alert_engine_alert_new(UUID, TIMESTAMPTZ, TIMESTAMPTZ, DOUBLE PRECISION, TIMESTAMPTZ),
    alert_engine_alert_evidence(UUID, TIMESTAMPTZ, TIMESTAMPTZ, DOUBLE PRECISION, BOOLEAN),
    alert_engine_alert_reminder(UUID, TIMESTAMPTZ, TIMESTAMPTZ, DOUBLE PRECISION, TIMESTAMPTZ, BOOLEAN),
    alert_engine_state_upsert(UUID, TIMESTAMPTZ, DOUBLE PRECISION, BOOLEAN, INTEGER, BOOLEAN),
    alert_engine_outbox_add(UUID, UUID, TEXT, BYTEA),
    alert_engine_audit_add(UUID, UUID, TEXT, UUID, TEXT, BYTEA, TEXT, TEXT),
    alert_engine_quarantine_add(TEXT, INTEGER, BIGINT, TEXT, BYTEA, TEXT, TEXT, TEXT) FROM PUBLIC;

GRANT EXECUTE ON FUNCTION
    alert_engine_rules(UUID, UUID, TEXT[], TEXT[]),
    alert_engine_states(UUID[]),
    alert_engine_lock_open(UUID),
    alert_engine_alert_new(UUID, TIMESTAMPTZ, TIMESTAMPTZ, DOUBLE PRECISION, TIMESTAMPTZ),
    alert_engine_alert_evidence(UUID, TIMESTAMPTZ, TIMESTAMPTZ, DOUBLE PRECISION, BOOLEAN),
    alert_engine_alert_reminder(UUID, TIMESTAMPTZ, TIMESTAMPTZ, DOUBLE PRECISION, TIMESTAMPTZ, BOOLEAN),
    alert_engine_state_upsert(UUID, TIMESTAMPTZ, DOUBLE PRECISION, BOOLEAN, INTEGER, BOOLEAN),
    alert_engine_outbox_add(UUID, UUID, TEXT, BYTEA),
    alert_engine_audit_add(UUID, UUID, TEXT, UUID, TEXT, BYTEA, TEXT, TEXT),
    alert_engine_quarantine_add(TEXT, INTEGER, BIGINT, TEXT, BYTEA, TEXT, TEXT, TEXT)
    TO fddp_alert_engine, fddp_app;

-- ---- Table and sequence privileges removed ----
-- REVOKE on a table also revokes the column privileges on it.

REVOKE ALL ON alert_rules, model_versions, alerts, alert_rule_evaluations, alert_event_outbox, audit_outbox,
              alert_engine_quarantine
    FROM fddp_alert_engine;
REVOKE ALL ON SEQUENCE alert_event_outbox_seq_seq, audit_outbox_seq_seq, alert_engine_quarantine_id_seq
    FROM fddp_alert_engine;

-- ---- Self-check: no table, column or sequence privilege remains ----
DO $$
DECLARE
    rel RECORD;
BEGIN
    FOR rel IN SELECT c.oid, c.relname, c.relkind FROM pg_class c
                WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'v', 'm', 'S') LOOP
        IF rel.relkind = 'S' THEN
            IF has_sequence_privilege('fddp_alert_engine', rel.oid, 'USAGE, SELECT, UPDATE') THEN
                RAISE EXCEPTION '0032: fddp_alert_engine still has a privilege on sequence %', rel.relname;
            END IF;
        ELSIF has_table_privilege('fddp_alert_engine', rel.oid, 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER')
              OR has_any_column_privilege('fddp_alert_engine', rel.oid, 'SELECT, INSERT, UPDATE, REFERENCES') THEN
            RAISE EXCEPTION '0032: fddp_alert_engine still has a privilege on %', rel.relname;
        END IF;
    END LOOP;
END
$$;

COMMIT;
