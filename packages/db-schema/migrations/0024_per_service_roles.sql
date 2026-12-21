-- 0024_per_service_roles.sql
--
-- Task 22 (database hardening H-1, ADR-0012; owner decisions 2026-12-12).
-- One database login per service instead of the shared fddp_app, each with
-- exactly the privileges its own code uses (ADR-0012 "Grant matrix").
-- A leaked login then reaches only its own service's tables. It does NOT
-- close the caller-settable tenant identity (app.tenant_id): that is
-- ADR-0005 candidate A, after the API Gateway.
--
-- Additive: no table, column, policy or grant is dropped or narrowed.
-- fddp_app keeps every privilege (owner decision H2): only the pinned
-- verification kits use it; deployments never give it a password.
--
-- Roles are created without a password (set per environment, out of band)
-- and checked fail-closed, as in 0016, 0019 and 0022: an existing role with
-- an unsafe attribute, a role membership or a table it owns stops the
-- migration before any change.
--
-- Row locks (SELECT ... FOR KEY SHARE / FOR UPDATE) need UPDATE privilege
-- on at least one column. Where a service only locks rows it never updates
-- (model_versions for the baseline and alert-rule services; alert_rules
-- for the alert-engine evaluator), it gets UPDATE (tenant_id) only. Under the tenant_isolation policy (USING and
-- WITH CHECK on app.tenant_id) such an update can only set tenant_id to its
-- current value, so the grant allows the lock and no real change.
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

-- 0. Service roles, created or checked fail-closed.
DO $$
DECLARE
    rname TEXT;
    r pg_roles%ROWTYPE;
BEGIN
    FOREACH rname IN ARRAY ARRAY['fddp_registry', 'fddp_ingestion', 'fddp_baseline', 'fddp_query',
                                 'fddp_alert_rules', 'fddp_notification', 'fddp_alert_engine',
                                 'fddp_dispatch', 'fddp_stream'] LOOP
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

-- 1. Shared needs.
-- The tenant guard (packages/auth-middleware) reads the tenant's status.
GRANT SELECT ON tenants TO fddp_registry, fddp_ingestion, fddp_baseline, fddp_query,
                           fddp_alert_rules, fddp_notification;
-- API-key authentication (0015 lookup function).
GRANT EXECUTE ON FUNCTION lookup_api_key_by_hash(TEXT) TO fddp_registry, fddp_ingestion, fddp_query;
-- Audit producers (packages/audit): insert only, only for the transaction's tenant.
GRANT INSERT ON audit_outbox TO fddp_registry, fddp_baseline, fddp_alert_rules,
                                fddp_notification, fddp_alert_engine;
GRANT USAGE ON SEQUENCE audit_outbox_seq_seq TO fddp_registry, fddp_baseline, fddp_alert_rules,
                                                fddp_notification, fddp_alert_engine;
CREATE POLICY audit_outbox_insert_services ON audit_outbox FOR INSERT
    TO fddp_registry, fddp_baseline, fddp_alert_rules, fddp_notification, fddp_alert_engine
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

-- 2. model-registry-service.
GRANT SELECT, INSERT ON models TO fddp_registry;
GRANT SELECT, INSERT, UPDATE ON model_versions TO fddp_registry;

-- 3. ingestion-service.
GRANT SELECT ON model_versions TO fddp_ingestion;

-- 4. baseline-service (locks model_versions FOR KEY SHARE).
GRANT SELECT, INSERT ON baselines TO fddp_baseline;
GRANT SELECT, UPDATE (tenant_id) ON model_versions TO fddp_baseline;

-- 5. query-service (drift metrics stay with fddp_metrics_reader).
GRANT SELECT ON model_versions TO fddp_query;

-- 6. alert-rule-service (locks model_versions FOR KEY SHARE).
GRANT SELECT, INSERT, UPDATE, DELETE ON alert_rules TO fddp_alert_rules;
GRANT SELECT, UPDATE (tenant_id) ON model_versions TO fddp_alert_rules;

-- 7. notification-service API and router (its relay keeps fddp_notification_relay).
GRANT SELECT, INSERT, UPDATE ON notification_channels TO fddp_notification;
GRANT SELECT, INSERT, UPDATE ON notification_dispatches TO fddp_notification;
GRANT SELECT ON alerts TO fddp_notification;

-- 8. alert-engine evaluator (its relay keeps fddp_alert_relay).
GRANT SELECT ON alert_rules, model_versions TO fddp_alert_engine;
-- The rule query locks rules FOR NO KEY UPDATE OF r (lock-only, see the header).
GRANT UPDATE (tenant_id) ON alert_rules TO fddp_alert_engine;
GRANT SELECT, INSERT, UPDATE ON alerts, alert_rule_evaluations TO fddp_alert_engine;
GRANT INSERT ON alert_event_outbox TO fddp_alert_engine;
GRANT USAGE ON SEQUENCE alert_event_outbox_seq_seq TO fddp_alert_engine;
CREATE POLICY alert_event_outbox_insert_services ON alert_event_outbox FOR INSERT TO fddp_alert_engine
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
GRANT INSERT ON alert_engine_quarantine TO fddp_alert_engine;
GRANT SELECT (topic, kafka_partition, kafka_offset, record_sha256) ON alert_engine_quarantine TO fddp_alert_engine;
GRANT USAGE ON SEQUENCE alert_engine_quarantine_id_seq TO fddp_alert_engine;
CREATE POLICY alert_engine_quarantine_insert_services ON alert_engine_quarantine
    FOR INSERT TO fddp_alert_engine WITH CHECK (true);
CREATE POLICY alert_engine_quarantine_conflict_check_services ON alert_engine_quarantine
    FOR SELECT TO fddp_alert_engine USING (true);

-- 9. notification-dispatch-worker.
GRANT SELECT, UPDATE ON notification_dispatches TO fddp_dispatch;
GRANT SELECT ON notification_channels TO fddp_dispatch;

-- 10. Notification outbox and quarantine (notification-service and the dispatch worker).
GRANT INSERT ON notification_outbox TO fddp_notification, fddp_dispatch;
GRANT USAGE ON SEQUENCE notification_outbox_seq_seq TO fddp_notification, fddp_dispatch;
CREATE POLICY notification_outbox_insert_services ON notification_outbox FOR INSERT
    TO fddp_notification, fddp_dispatch
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
GRANT INSERT ON notification_quarantine TO fddp_notification, fddp_dispatch;
GRANT SELECT (topic, kafka_partition, kafka_offset, record_sha256) ON notification_quarantine TO fddp_notification, fddp_dispatch;
GRANT USAGE ON SEQUENCE notification_quarantine_id_seq TO fddp_notification, fddp_dispatch;
CREATE POLICY notification_quarantine_insert_services ON notification_quarantine
    FOR INSERT TO fddp_notification, fddp_dispatch WITH CHECK (true);
CREATE POLICY notification_quarantine_conflict_check_services ON notification_quarantine
    FOR SELECT TO fddp_notification, fddp_dispatch USING (true);

-- 11. stream-worker (OLTP side: the latest baseline with statistics).
GRANT SELECT ON baselines TO fddp_stream;

COMMIT;
