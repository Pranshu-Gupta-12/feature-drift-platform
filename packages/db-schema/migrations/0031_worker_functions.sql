-- 0031_worker_functions.sql
--
-- Task 30 (ADR-0020; owner decisions W1-W4, 2026-12-19): narrow worker
-- logins. Five worker logins still scoped by the caller-settable
-- app.tenant_id (ADR-0015 A2, threat T2) lose every table and sequence
-- privilege and get SECURITY DEFINER functions that do exactly their job.
-- Each function takes the tenant from the stored rows (or checks the given
-- tenant against them); none reads app.tenant_id. A stolen password of one
-- of these logins can then only do that worker's job, for any tenant.
--
--   fddp_notification_router  router_alert_known, router_alert_channels,
--                             router_create_dispatch, notification_quarantine_add
--   fddp_dispatch             dispatch_lock, dispatch_channel, dispatch_fail_unsent,
--                             dispatch_claim, dispatch_record, dispatch_enqueue,
--                             notification_quarantine_add
--   fddp_stream               stream_latest_baseline
--   fddp_audit_writer         audit_pointer_add, audit_sink_quarantine_add
--   fddp_baseline_stats       baseline_stats_schema, baseline_stats_done,
--                             baseline_stats_failed (list_baselines_pending_stats
--                             from 0022 stays)
--
-- fddp_app (test only, the pinned kits; owner decision W3) may execute the
-- router, dispatch, stream and baseline-stats functions too, so the kits run
-- the new code unchanged. It does not get the audit functions: 0017 took
-- pointer writes away from it on purpose. fddp_notification (the API login,
-- which keeps its own table grants) may execute notification_quarantine_add.
--
-- Not changed: no table, column or policy; the relay logins; fddp_alert_engine
-- (its own ticket); fddp_metrics_app and fddp_archive_retention (no table
-- privilege already). Policies naming the five logins stay and are inert.
--
-- Fail-closed: a missing login, or one with an unsafe attribute, a role
-- membership or an owned table, stops the migration before any change; at
-- the end, any remaining table, column or sequence privilege of the five
-- stops it too. Requires 0024 and 0026.
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

DO $$
DECLARE
    rname TEXT;
    r pg_roles%ROWTYPE;
BEGIN
    FOREACH rname IN ARRAY ARRAY['fddp_notification_router', 'fddp_dispatch', 'fddp_stream',
                                 'fddp_audit_writer', 'fddp_baseline_stats'] LOOP
        SELECT * INTO r FROM pg_roles WHERE rolname = rname;
        IF NOT FOUND THEN
            RAISE EXCEPTION '% does not exist; apply 0016, 0022, 0024 and 0026 first', rname;
        END IF;
        IF r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
            RAISE EXCEPTION '% exists with an unsafe attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB or REPLICATION); refusing to use it', rname;
        END IF;
        IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
            RAISE EXCEPTION '% is a member of another role; refusing to use it', rname;
        END IF;
        IF EXISTS (SELECT 1 FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relowner = r.oid) THEN
            RAISE EXCEPTION '% owns a table; refusing to use it', rname;
        END IF;
    END LOOP;
END
$$;

-- ---- Notification router ----

-- The alert is the tenant's (the router quarantines unknown_alert otherwise).
CREATE FUNCTION router_alert_known(p_tenant UUID, p_alert UUID)
RETURNS BOOLEAN
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT EXISTS (SELECT 1 FROM alerts WHERE id = p_alert AND tenant_id = p_tenant);
$$;

-- The tenant's routable channels (ids and types only), and only when the
-- alert is the tenant's.
CREATE FUNCTION router_alert_channels(p_tenant UUID, p_alert UUID)
RETURNS TABLE (id TEXT, type TEXT)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT c.id::text, c.type
      FROM notification_channels c
     WHERE c.tenant_id = p_tenant
       AND EXISTS (SELECT 1 FROM alerts a WHERE a.id = p_alert AND a.tenant_id = p_tenant)
       AND c.verified AND c.disabled_at IS NULL
       AND (c.type IN ('email', 'webhook')
            OR (c.type IN ('slack', 'pagerduty') AND c.secret_ciphertext IS NOT NULL AND c.secret_key_id IS NOT NULL))
     ORDER BY c.id;
$$;

-- One dispatch row for (alert event, channel) and, when it is new, its
-- attempt-1 outbox row. The alert and the channel must be the tenant's and
-- the channel routable and of the given type. Returns true when new.
CREATE FUNCTION router_create_dispatch(p_id UUID, p_tenant UUID, p_alert UUID, p_alert_event UUID,
                                       p_channel UUID, p_type TEXT, p_snapshot JSONB,
                                       p_outbox_event UUID, p_payload BYTEA)
RETURNS BOOLEAN
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    n INTEGER;
BEGIN
    IF p_id IS NULL OR p_tenant IS NULL OR p_alert IS NULL OR p_alert_event IS NULL OR p_channel IS NULL
       OR p_outbox_event IS NULL OR p_payload IS NULL THEN
        RAISE EXCEPTION 'router_create_dispatch: ids and payload are required' USING ERRCODE = '22023';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM alerts WHERE id = p_alert AND tenant_id = p_tenant) THEN
        RAISE EXCEPTION 'router_create_dispatch: the alert is not the tenant''s' USING ERRCODE = '42501';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM notification_channels c
                    WHERE c.id = p_channel AND c.tenant_id = p_tenant AND c.type = p_type
                      AND c.verified AND c.disabled_at IS NULL
                      AND (c.type IN ('email', 'webhook')
                           OR (c.secret_ciphertext IS NOT NULL AND c.secret_key_id IS NOT NULL))) THEN
        RAISE EXCEPTION 'router_create_dispatch: the channel is not a routable channel of the tenant' USING ERRCODE = '42501';
    END IF;
    INSERT INTO notification_dispatches (id, tenant_id, alert_id, alert_event_id, notification_channel_id, channel_type, alert_snapshot)
    VALUES (p_id, p_tenant, p_alert, p_alert_event, p_channel, p_type, p_snapshot)
    ON CONFLICT (alert_event_id, notification_channel_id) DO NOTHING;
    GET DIAGNOSTICS n = ROW_COUNT;
    IF n = 0 THEN
        RETURN false;
    END IF;
    INSERT INTO notification_outbox (event_id, tenant_id, notification_id, attempt_number, payload)
    VALUES (p_outbox_event, p_tenant, p_id, 1, p_payload);
    RETURN true;
END
$$;

-- ---- Notification dispatch worker ----

-- Tx A / Tx B: lock the tenant's dispatch row (no row: not the tenant's or
-- unknown). The lock lasts until the caller's transaction ends.
CREATE FUNCTION dispatch_lock(p_tenant UUID, p_id UUID)
RETURNS TABLE (alert_id TEXT, channel_id TEXT, channel_type TEXT, alert_snapshot JSONB, status TEXT,
               attempts INTEGER, live BOOLEAN, remaining_ms BIGINT, alert_event_id TEXT)
LANGUAGE sql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT d.alert_id::text, d.notification_channel_id::text, d.channel_type, d.alert_snapshot, d.status, d.attempts,
           coalesce(d.claimed_until > now(), false),
           coalesce(greatest(0, ceil(extract(epoch FROM d.claimed_until - now()) * 1000))::bigint, 0),
           d.alert_event_id::text
      FROM notification_dispatches d
     WHERE d.id = p_id AND d.tenant_id = p_tenant
       FOR NO KEY UPDATE;
$$;

-- The channel of this dispatch only, while the dispatch can still be sent.
CREATE FUNCTION dispatch_channel(p_tenant UUID, p_id UUID)
RETURNS TABLE (type TEXT, config JSONB, verified BOOLEAN, disabled BOOLEAN, secret_ciphertext BYTEA, secret_key_id TEXT)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT c.type, c.config, c.verified, c.disabled_at IS NOT NULL, c.secret_ciphertext, coalesce(c.secret_key_id, '')
      FROM notification_dispatches d
      JOIN notification_channels c ON c.id = d.notification_channel_id AND c.tenant_id = d.tenant_id
     WHERE d.id = p_id AND d.tenant_id = p_tenant AND d.status IN ('pending', 'in_flight');
$$;

-- Failed without sending (disabled, unverified, invalid config, no secret).
CREATE FUNCTION dispatch_fail_unsent(p_tenant UUID, p_id UUID, p_code TEXT)
RETURNS BOOLEAN
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    n INTEGER;
BEGIN
    UPDATE notification_dispatches
       SET status = 'failed_permanent', last_result_code = p_code, claimed_until = NULL, next_attempt_at = NULL
     WHERE id = p_id AND tenant_id = p_tenant AND status IN ('pending', 'in_flight');
    GET DIAGNOSTICS n = ROW_COUNT;
    RETURN n = 1;
END
$$;

-- Claim for one send: pending, or in flight with an expired claim.
CREATE FUNCTION dispatch_claim(p_tenant UUID, p_id UUID, p_ttl_ms BIGINT)
RETURNS BOOLEAN
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    n INTEGER;
BEGIN
    IF p_ttl_ms IS NULL OR p_ttl_ms < 1 OR p_ttl_ms > 600000 THEN
        RAISE EXCEPTION 'dispatch_claim: the claim lasts 1 ms to 10 minutes' USING ERRCODE = '22023';
    END IF;
    UPDATE notification_dispatches
       SET status = 'in_flight', claimed_until = now() + p_ttl_ms * interval '1 millisecond'
     WHERE id = p_id AND tenant_id = p_tenant
       AND (status = 'pending' OR (status = 'in_flight' AND NOT coalesce(claimed_until > now(), false)));
    GET DIAGNOSTICS n = ROW_COUNT;
    RETURN n = 1;
END
$$;

-- Tx B: the result of this worker's claim (in flight at attempt p_attempt).
-- Returns next_attempt_at for 'pending', NULL otherwise; refuses a row that
-- is not this claim.
CREATE FUNCTION dispatch_record(p_tenant UUID, p_id UUID, p_status TEXT, p_attempt INTEGER, p_code TEXT, p_retry_ms BIGINT)
RETURNS TIMESTAMPTZ
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    nxt TIMESTAMPTZ;
    n   INTEGER;
BEGIN
    IF p_status IS NULL OR p_status NOT IN ('delivered', 'failed_permanent', 'dead_lettered', 'pending') THEN
        RAISE EXCEPTION 'dispatch_record: status must be delivered, failed_permanent, dead_lettered or pending' USING ERRCODE = '22023';
    END IF;
    IF p_status = 'pending' AND (p_retry_ms IS NULL OR p_retry_ms < 0 OR p_retry_ms > 86400000) THEN
        RAISE EXCEPTION 'dispatch_record: a retry needs a delay of 0 to 24 hours' USING ERRCODE = '22023';
    END IF;
    IF p_status = 'pending' THEN
        nxt := now() + p_retry_ms * interval '1 millisecond';
    END IF;
    UPDATE notification_dispatches
       SET status = p_status, attempts = p_attempt, last_result_code = p_code, claimed_until = NULL,
           next_attempt_at = nxt,
           delivered_at = CASE WHEN p_status = 'delivered' THEN now() ELSE delivered_at END
     WHERE id = p_id AND tenant_id = p_tenant AND status = 'in_flight' AND attempts = p_attempt - 1;
    GET DIAGNOSTICS n = ROW_COUNT;
    IF n = 0 THEN
        RAISE EXCEPTION 'dispatch_record: the dispatch is not in flight at this attempt' USING ERRCODE = '42501';
    END IF;
    RETURN nxt;
END
$$;

-- The next attempt's outbox row of a pending dispatch of the tenant.
CREATE FUNCTION dispatch_enqueue(p_tenant UUID, p_id UUID, p_event UUID, p_attempt INTEGER, p_payload BYTEA, p_available_at TIMESTAMPTZ)
RETURNS VOID
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM notification_dispatches
                    WHERE id = p_id AND tenant_id = p_tenant AND status = 'pending' AND attempts = p_attempt - 1) THEN
        RAISE EXCEPTION 'dispatch_enqueue: the dispatch is not pending before this attempt' USING ERRCODE = '42501';
    END IF;
    INSERT INTO notification_outbox (event_id, tenant_id, notification_id, attempt_number, payload, available_at)
    VALUES (p_event, p_tenant, p_id, p_attempt, p_payload, p_available_at);
END
$$;

-- Router and dispatch worker: one append-only quarantine row (a redelivered
-- record is recorded once). The decoded ids are untrusted text.
CREATE FUNCTION notification_quarantine_add(p_source TEXT, p_topic TEXT, p_partition INTEGER, p_offset BIGINT,
                                            p_reason TEXT, p_value BYTEA, p_sha256 TEXT, p_event_id TEXT, p_tenant_id TEXT)
RETURNS VOID
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
BEGIN
    IF p_source IS NULL OR p_source NOT IN ('router', 'worker') THEN
        RAISE EXCEPTION 'notification_quarantine_add: source must be router or worker' USING ERRCODE = '22023';
    END IF;
    INSERT INTO notification_quarantine (source, topic, kafka_partition, kafka_offset, reason, record_value, record_sha256, event_id, tenant_id)
    VALUES (p_source, p_topic, p_partition, p_offset, p_reason, p_value, p_sha256, NULLIF(p_event_id, ''), NULLIF(p_tenant_id, ''))
    ON CONFLICT (topic, kafka_partition, kafka_offset, record_sha256) DO NOTHING;
END
$$;

-- ---- Stream worker ----

-- The contract's selection: the newest baseline of the tenant's model
-- version that has statistics, ties broken by id.
CREATE FUNCTION stream_latest_baseline(p_tenant UUID, p_version UUID)
RETURNS TABLE (id UUID, computed_stats JSONB)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT b.id, b.computed_stats
      FROM baselines b
     WHERE b.tenant_id = p_tenant AND b.model_version_id = p_version AND b.computed_stats IS NOT NULL
     ORDER BY b.created_at DESC, b.id DESC
     LIMIT 1;
$$;

-- ---- Audit sink ----

-- One pointer for a validated event (a re-delivered event_id is a no-op,
-- false). The OIDC actor is resolved inside, among the tenant's users.
CREATE FUNCTION audit_pointer_add(p_tenant UUID, p_event_ref TEXT, p_summary TEXT, p_event_id UUID, p_action TEXT,
                                  p_resource_type TEXT, p_resource_id TEXT, p_actor_subject TEXT, p_actor_type TEXT,
                                  p_payload_sha256 TEXT, p_occurred_at TIMESTAMPTZ)
RETURNS BOOLEAN
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    actor UUID;
    n     INTEGER;
BEGIN
    IF p_actor_type = 'oidc' THEN
        SELECT u.id INTO actor FROM users u WHERE u.sso_subject = p_actor_subject AND u.tenant_id = p_tenant LIMIT 1;
    END IF;
    INSERT INTO audit_log_pointers (tenant_id, event_ref, summary, actor_id, event_id, action, resource_type, resource_id,
                                    actor_subject, actor_type, payload_sha256, occurred_at)
    VALUES (p_tenant, p_event_ref, p_summary, actor, p_event_id, p_action, p_resource_type, p_resource_id,
            p_actor_subject, p_actor_type, p_payload_sha256, p_occurred_at)
    ON CONFLICT (event_id) DO NOTHING;
    GET DIAGNOSTICS n = ROW_COUNT;
    RETURN n = 1;
END
$$;

CREATE FUNCTION audit_sink_quarantine_add(p_topic TEXT, p_partition INTEGER, p_offset BIGINT, p_reason TEXT,
                                          p_value BYTEA, p_sha256 TEXT, p_event_id TEXT, p_tenant_id TEXT)
RETURNS VOID
LANGUAGE sql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    INSERT INTO audit_sink_quarantine (topic, kafka_partition, kafka_offset, reason, record_value, record_sha256, event_id, tenant_id)
    VALUES (p_topic, p_partition, p_offset, p_reason, p_value, p_sha256, p_event_id, p_tenant_id)
    ON CONFLICT (topic, kafka_partition, kafka_offset, record_sha256) DO NOTHING;
$$;

-- ---- Baseline-stats worker ----

-- The feature schema of a pending baseline of the tenant (NULL otherwise).
CREATE FUNCTION baseline_stats_schema(p_tenant UUID, p_baseline UUID)
RETURNS JSONB
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT mv.feature_schema
      FROM baselines b
      JOIN model_versions mv ON mv.id = b.model_version_id AND mv.tenant_id = b.tenant_id
     WHERE b.id = p_baseline AND b.tenant_id = p_tenant AND b.stats_status = 'pending';
$$;

CREATE FUNCTION baseline_stats_done(p_tenant UUID, p_baseline UUID, p_stats JSONB, p_skipped JSONB)
RETURNS BOOLEAN
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    n INTEGER;
BEGIN
    UPDATE baselines
       SET computed_stats = p_stats, stats_status = 'ready', stats_error = NULL, stats_skipped = p_skipped
     WHERE id = p_baseline AND tenant_id = p_tenant AND stats_status = 'pending';
    GET DIAGNOSTICS n = ROW_COUNT;
    RETURN n = 1;
END
$$;

CREATE FUNCTION baseline_stats_failed(p_tenant UUID, p_baseline UUID, p_error TEXT)
RETURNS BOOLEAN
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    n INTEGER;
BEGIN
    UPDATE baselines
       SET stats_status = 'failed', stats_error = p_error
     WHERE id = p_baseline AND tenant_id = p_tenant AND stats_status = 'pending';
    GET DIAGNOSTICS n = ROW_COUNT;
    RETURN n = 1;
END
$$;

-- ---- Execute rights ----

REVOKE ALL ON FUNCTION
    router_alert_known(UUID, UUID),
    router_alert_channels(UUID, UUID),
    router_create_dispatch(UUID, UUID, UUID, UUID, UUID, TEXT, JSONB, UUID, BYTEA),
    dispatch_lock(UUID, UUID),
    dispatch_channel(UUID, UUID),
    dispatch_fail_unsent(UUID, UUID, TEXT),
    dispatch_claim(UUID, UUID, BIGINT),
    dispatch_record(UUID, UUID, TEXT, INTEGER, TEXT, BIGINT),
    dispatch_enqueue(UUID, UUID, UUID, INTEGER, BYTEA, TIMESTAMPTZ),
    notification_quarantine_add(TEXT, TEXT, INTEGER, BIGINT, TEXT, BYTEA, TEXT, TEXT, TEXT),
    stream_latest_baseline(UUID, UUID),
    audit_pointer_add(UUID, TEXT, TEXT, UUID, TEXT, TEXT, TEXT, TEXT, TEXT, TEXT, TIMESTAMPTZ),
    audit_sink_quarantine_add(TEXT, INTEGER, BIGINT, TEXT, BYTEA, TEXT, TEXT, TEXT),
    baseline_stats_schema(UUID, UUID),
    baseline_stats_done(UUID, UUID, JSONB, JSONB),
    baseline_stats_failed(UUID, UUID, TEXT) FROM PUBLIC;

GRANT EXECUTE ON FUNCTION
    router_alert_known(UUID, UUID),
    router_alert_channels(UUID, UUID),
    router_create_dispatch(UUID, UUID, UUID, UUID, UUID, TEXT, JSONB, UUID, BYTEA)
    TO fddp_notification_router, fddp_app;
GRANT EXECUTE ON FUNCTION
    dispatch_lock(UUID, UUID),
    dispatch_channel(UUID, UUID),
    dispatch_fail_unsent(UUID, UUID, TEXT),
    dispatch_claim(UUID, UUID, BIGINT),
    dispatch_record(UUID, UUID, TEXT, INTEGER, TEXT, BIGINT),
    dispatch_enqueue(UUID, UUID, UUID, INTEGER, BYTEA, TIMESTAMPTZ)
    TO fddp_dispatch, fddp_app;
GRANT EXECUTE ON FUNCTION notification_quarantine_add(TEXT, TEXT, INTEGER, BIGINT, TEXT, BYTEA, TEXT, TEXT, TEXT)
    TO fddp_notification_router, fddp_dispatch, fddp_notification, fddp_app;
GRANT EXECUTE ON FUNCTION stream_latest_baseline(UUID, UUID) TO fddp_stream, fddp_app;
GRANT EXECUTE ON FUNCTION
    audit_pointer_add(UUID, TEXT, TEXT, UUID, TEXT, TEXT, TEXT, TEXT, TEXT, TEXT, TIMESTAMPTZ),
    audit_sink_quarantine_add(TEXT, INTEGER, BIGINT, TEXT, BYTEA, TEXT, TEXT, TEXT)
    TO fddp_audit_writer;
GRANT EXECUTE ON FUNCTION
    baseline_stats_schema(UUID, UUID),
    baseline_stats_done(UUID, UUID, JSONB, JSONB),
    baseline_stats_failed(UUID, UUID, TEXT)
    TO fddp_baseline_stats, fddp_app;

-- ---- Table and sequence privileges removed ----
-- REVOKE on a table also revokes the column privileges on it.

REVOKE ALL ON alerts, notification_channels, notification_dispatches, notification_outbox, notification_quarantine
    FROM fddp_notification_router, fddp_dispatch;
REVOKE ALL ON SEQUENCE notification_outbox_seq_seq, notification_quarantine_id_seq
    FROM fddp_notification_router, fddp_dispatch;
REVOKE ALL ON baselines FROM fddp_stream;
REVOKE ALL ON audit_log_pointers, users, audit_sink_quarantine FROM fddp_audit_writer;
REVOKE ALL ON SEQUENCE audit_sink_quarantine_id_seq FROM fddp_audit_writer;
REVOKE ALL ON baselines, model_versions FROM fddp_baseline_stats;

-- ---- Self-check: no table, column or sequence privilege remains ----
DO $$
DECLARE
    rname TEXT;
    rel   RECORD;
BEGIN
    FOREACH rname IN ARRAY ARRAY['fddp_notification_router', 'fddp_dispatch', 'fddp_stream',
                                 'fddp_audit_writer', 'fddp_baseline_stats'] LOOP
        FOR rel IN SELECT c.oid, c.relname, c.relkind FROM pg_class c
                    WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'v', 'm', 'S') LOOP
            IF rel.relkind = 'S' THEN
                IF has_sequence_privilege(rname, rel.oid, 'USAGE, SELECT, UPDATE') THEN
                    RAISE EXCEPTION '0031: % still has a privilege on sequence %', rname, rel.relname;
                END IF;
            ELSIF has_table_privilege(rname, rel.oid, 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER')
                  OR has_any_column_privilege(rname, rel.oid, 'SELECT, INSERT, UPDATE, REFERENCES') THEN
                RAISE EXCEPTION '0031: % still has a privilege on %', rname, rel.relname;
            END IF;
        END LOOP;
    END LOOP;
END
$$;

COMMIT;
