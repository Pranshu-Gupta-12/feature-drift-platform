-- 0037_usage_metering.sql
--
-- Task 37 (ADR-0027; owner decision U1 "Space used now", 2026-12-23; the
-- rest from the EDD and earlier decisions): usage metering for
-- GET /v1/usage. usage_counters (0012) had no writer until now.
--
-- 1. usage_counters.storage_measured_at: when storage_bytes was last
--    measured (null: predictions counted, storage not measured yet).
-- 2. usage_meter_offsets: how far the meter has counted each Kafka
--    partition. It moves in the same transaction as the counts, so an
--    event is counted once however often Kafka delivers it. No tenant
--    data; row-level security on with no policy (nobody but the owner's
--    functions reads or writes it).
-- 3. fddp_usage, the billing service's API login: reads usage_counters and
--    tenants (the tenant guard), under a restrictive tenant-assertion
--    policy: without the gateway's verified tenant it sees nothing.
-- 4. fddp_usage_meter, the meter's login: no table privilege; definer
--    functions only (the ADR-0020 worker pattern):
--      usage_meter_offset(topic, partition)       the next offset to count
--      usage_meter_record(topic, partition, from, next, counts)
--                                                 counts and offset together; false
--                                                 when `from` is not the stored offset
--      usage_storage_tenants()                    the tenants to measure
--      usage_storage_record(tenant, bytes)        a tenant's measured storage
--
-- Fails closed, before any change, on an unsafe pre-existing login; a
-- self-check at the end requires exactly these rights. Requires 0012, 0013
-- and 0026.
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

DO $$
DECLARE
    rname TEXT;
    r pg_roles%ROWTYPE;
BEGIN
    IF to_regnamespace('fddp_auth') IS NULL THEN
        RAISE EXCEPTION 'fddp_auth does not exist; apply 0026 first';
    END IF;
    IF NOT (SELECT relrowsecurity FROM pg_class WHERE oid = 'public.usage_counters'::regclass) THEN
        RAISE EXCEPTION 'usage_counters has row-level security off; apply 0013 first';
    END IF;
    FOREACH rname IN ARRAY ARRAY['fddp_usage', 'fddp_usage_meter'] LOOP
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
            IF EXISTS (SELECT 1 FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relowner = r.oid) THEN
                RAISE EXCEPTION '% owns a table; refusing to use it', rname;
            END IF;
            IF NOT r.rolcanlogin THEN
                EXECUTE format('ALTER ROLE %I LOGIN', rname);
            END IF;
        END IF;
    END LOOP;
END
$$;

-- 1, 2. Tables.
ALTER TABLE usage_counters ADD COLUMN storage_measured_at TIMESTAMPTZ;

CREATE TABLE usage_meter_offsets (
    topic            TEXT NOT NULL CHECK (length(topic) BETWEEN 1 AND 249),
    kafka_partition  INTEGER NOT NULL CHECK (kafka_partition >= 0),
    next_offset      BIGINT NOT NULL CHECK (next_offset >= 0),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (topic, kafka_partition)
);
ALTER TABLE usage_meter_offsets ENABLE ROW LEVEL SECURITY;

-- 3. The API login.
GRANT SELECT ON usage_counters, tenants TO fddp_usage;
GRANT USAGE ON SCHEMA fddp_auth TO fddp_usage;
GRANT EXECUTE ON FUNCTION fddp_auth.begin_tenant(TEXT), fddp_auth.current_tenant() TO fddp_usage;
CREATE POLICY tenant_assertion_usage ON usage_counters AS RESTRICTIVE FOR ALL TO fddp_usage
    USING (tenant_id = (SELECT fddp_auth.current_tenant()))
    WITH CHECK (tenant_id = (SELECT fddp_auth.current_tenant()));
CREATE POLICY tenant_assertion_usage ON tenants AS RESTRICTIVE FOR ALL TO fddp_usage
    USING (id = (SELECT fddp_auth.current_tenant()))
    WITH CHECK (id = (SELECT fddp_auth.current_tenant()));

-- 4. The meter: definer functions only.
CREATE FUNCTION usage_meter_offset(p_topic TEXT, p_partition INTEGER)
RETURNS BIGINT
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
    SELECT coalesce((SELECT o.next_offset FROM usage_meter_offsets o
                      WHERE o.topic = p_topic AND o.kafka_partition = p_partition), 0)
$$;

-- Adds a batch of one partition, [p_from, p_next), exactly once. p_counts:
-- [{"tenant_id": uuid, "period": "YYYY-MM", "predictions": n > 0}, ...].
-- Returns NULL, and changes nothing, when p_from is not the stored offset
-- (another meter counted meanwhile: read the offset again). Otherwise
-- returns how many events belonged to a tenant that does not exist; they
-- are not counted.
CREATE FUNCTION usage_meter_record(p_topic TEXT, p_partition INTEGER, p_from BIGINT, p_next BIGINT, p_counts JSONB)
RETURNS BIGINT
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_stored  BIGINT;
    v_unknown BIGINT;
BEGIN
    IF p_next <= p_from THEN
        RAISE EXCEPTION 'usage_meter_record: next offset % is not after %', p_next, p_from;
    END IF;
    IF EXISTS (SELECT 1 FROM jsonb_to_recordset(p_counts) AS c(tenant_id UUID, period TEXT, predictions BIGINT)
                WHERE c.tenant_id IS NULL OR c.period IS NULL OR c.period !~ '^[0-9]{4}-(0[1-9]|1[0-2])$'
                   OR c.predictions IS NULL OR c.predictions <= 0) THEN
        RAISE EXCEPTION 'usage_meter_record: invalid counts';
    END IF;
    IF (SELECT coalesce(sum(c.predictions), 0) FROM jsonb_to_recordset(p_counts) AS c(predictions BIGINT)) > p_next - p_from THEN
        RAISE EXCEPTION 'usage_meter_record: more events than offsets';
    END IF;
    INSERT INTO usage_meter_offsets (topic, kafka_partition, next_offset) VALUES (p_topic, p_partition, 0)
        ON CONFLICT (topic, kafka_partition) DO NOTHING;
    SELECT o.next_offset INTO v_stored FROM usage_meter_offsets o
     WHERE o.topic = p_topic AND o.kafka_partition = p_partition FOR UPDATE;
    IF v_stored <> p_from THEN
        RETURN NULL;
    END IF;
    INSERT INTO usage_counters AS u (tenant_id, period, predictions_ingested)
    SELECT c.tenant_id, c.period, sum(c.predictions)
      FROM jsonb_to_recordset(p_counts) AS c(tenant_id UUID, period TEXT, predictions BIGINT)
      JOIN tenants t ON t.id = c.tenant_id
     GROUP BY c.tenant_id, c.period
     ORDER BY c.tenant_id, c.period
    ON CONFLICT (tenant_id, period) DO UPDATE
       SET predictions_ingested = u.predictions_ingested + EXCLUDED.predictions_ingested;
    SELECT coalesce(sum(c.predictions), 0) INTO v_unknown
      FROM jsonb_to_recordset(p_counts) AS c(tenant_id UUID, predictions BIGINT)
     WHERE NOT EXISTS (SELECT 1 FROM tenants t WHERE t.id = c.tenant_id);
    UPDATE usage_meter_offsets SET next_offset = p_next, updated_at = now()
     WHERE topic = p_topic AND kafka_partition = p_partition;
    RETURN v_unknown;
END
$$;

CREATE FUNCTION usage_storage_tenants()
RETURNS SETOF UUID
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
    SELECT t.id FROM tenants t ORDER BY t.id
$$;

-- Records a tenant's measured storage on the current UTC month's row.
-- False: no such tenant.
CREATE FUNCTION usage_storage_record(p_tenant UUID, p_bytes BIGINT)
RETURNS BOOLEAN
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    IF p_bytes IS NULL OR p_bytes < 0 THEN
        RAISE EXCEPTION 'usage_storage_record: invalid size';
    END IF;
    INSERT INTO usage_counters (tenant_id, period, storage_bytes, storage_measured_at)
    SELECT t.id, to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM'), p_bytes, now() FROM tenants t WHERE t.id = p_tenant
    ON CONFLICT (tenant_id, period) DO UPDATE
       SET storage_bytes = EXCLUDED.storage_bytes, storage_measured_at = EXCLUDED.storage_measured_at;
    RETURN FOUND;
END
$$;

REVOKE ALL ON FUNCTION usage_meter_offset(TEXT, INTEGER), usage_meter_record(TEXT, INTEGER, BIGINT, BIGINT, JSONB),
                       usage_storage_tenants(), usage_storage_record(UUID, BIGINT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION usage_meter_offset(TEXT, INTEGER), usage_meter_record(TEXT, INTEGER, BIGINT, BIGINT, JSONB),
                          usage_storage_tenants(), usage_storage_record(UUID, BIGINT) TO fddp_usage_meter;

-- ---- Self-check ----
DO $$
DECLARE
    t TEXT;
    f TEXT;
BEGIN
    FOR t IN SELECT c.relname FROM pg_class c
              WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'v', 'S')
                AND CASE WHEN c.relkind = 'S' THEN has_sequence_privilege('fddp_usage_meter', c.oid, 'USAGE, SELECT, UPDATE')
                         ELSE has_table_privilege('fddp_usage_meter', c.oid, 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER') END LOOP
        RAISE EXCEPTION '0037: fddp_usage_meter holds a privilege on %', t;
    END LOOP;
    FOR t IN SELECT c.relname FROM pg_class c
              WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'v')
                AND has_table_privilege('fddp_usage', c.oid, 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER') LOOP
        IF t NOT IN ('usage_counters', 'tenants') THEN
            RAISE EXCEPTION '0037: fddp_usage holds a privilege on %', t;
        END IF;
    END LOOP;
    FOREACH t IN ARRAY ARRAY['usage_counters', 'tenants'] LOOP
        IF has_table_privilege('fddp_usage', t, 'INSERT, UPDATE, DELETE, TRUNCATE') OR has_any_column_privilege('fddp_usage', t, 'INSERT, UPDATE') THEN
            RAISE EXCEPTION '0037: fddp_usage may write %', t;
        END IF;
    END LOOP;
    FOREACH f IN ARRAY ARRAY['usage_meter_offset(text,integer)', 'usage_meter_record(text,integer,bigint,bigint,jsonb)',
                             'usage_storage_tenants()', 'usage_storage_record(uuid,bigint)'] LOOP
        IF has_function_privilege('public', f, 'EXECUTE') OR has_function_privilege('fddp_usage', f, 'EXECUTE') THEN
            RAISE EXCEPTION '0037: % is executable by more than fddp_usage_meter', f;
        END IF;
    END LOOP;
END
$$;

COMMIT;
