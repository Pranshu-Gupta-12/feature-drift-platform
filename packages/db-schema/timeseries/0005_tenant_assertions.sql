-- timeseries/0005_tenant_assertions.sql
--
-- Task 25 (ADR-0015; ADR-0005 candidate A; owner decisions A1-A6,
-- 2026-12-14), the metrics database's side of migration 0026: the same
-- verifier (fddp_auth), and the query service's reader cut over.
--
-- fddp_metrics_reader loses every privilege on drift_metrics and on each
-- of its chunks, and reads only through drift_metrics_reader_v: a
-- security_barrier view owned by the table owner that admits only the
-- transaction's verified tenant (H1 part P3). New chunks copy the
-- hypertable's grants, so they never carry a reader grant again: the
-- direct chunk reads and the chunk statistics of ADR-0005 are closed.
--
-- Not cut over (A2): fddp_metrics_app (the stream worker, no request); it
-- keeps the timeseries/0004 write functions and app.tenant_id.
--
-- The assertion key is never in a migration: an operator loads it with
-- fddp_auth.put_key after this migration (the same key as the OLTP
-- database and the gateway). Deployment order: the query service first
-- (it reads the view once it exists, the table before), then this
-- migration, then the key. Apply as a superuser (pgcrypto may need to be
-- created). drift_metrics is not compressed (timeseries/0002).
--
-- STATUS: NOT APPROVED FOR DEPLOYMENT (see the db-schema README's
-- "Deployment approval" table).

BEGIN;

CREATE EXTENSION IF NOT EXISTS pgcrypto;

-- 0. The reader must exist (0003) and must not own drift_metrics.
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'fddp_metrics_reader') THEN
        RAISE EXCEPTION 'fddp_metrics_reader does not exist (timeseries/0003 first)';
    END IF;
    IF (SELECT relowner FROM pg_class WHERE oid = 'public.drift_metrics'::regclass) = 'fddp_metrics_reader'::regrole THEN
        RAISE EXCEPTION 'fddp_metrics_reader owns drift_metrics; refusing';
    END IF;
END
$$;

-- ---- The verifier (identical in migrations/0026 and timeseries/0005) ----

-- V1. The owner role: NOLOGIN, safe attributes, and no login that is not a
--     superuser may be a member (a member could read the keys).
DO $$
DECLARE
    r pg_roles%ROWTYPE;
BEGIN
    SELECT * INTO r FROM pg_roles WHERE rolname = 'fddp_auth_owner';
    IF NOT FOUND THEN
        CREATE ROLE fddp_auth_owner NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    ELSE
        IF r.rolcanlogin OR r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication THEN
            RAISE EXCEPTION 'fddp_auth_owner exists with LOGIN or an unsafe attribute; refusing to use it as the verifier owner';
        END IF;
        IF EXISTS (SELECT 1 FROM pg_auth_members WHERE member = r.oid) THEN
            RAISE EXCEPTION 'fddp_auth_owner is a member of another role; refusing to use it as the verifier owner';
        END IF;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_auth_members m JOIN pg_roles mr ON mr.oid = m.member
                WHERE m.roleid = 'fddp_auth_owner'::regrole AND mr.rolcanlogin AND NOT mr.rolsuper) THEN
        RAISE EXCEPTION 'a login role is a member of fddp_auth_owner; refusing (it could read the assertion keys)';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'fddp_auth'
                AND nspowner <> 'fddp_auth_owner'::regrole) THEN
        RAISE EXCEPTION 'schema fddp_auth exists with another owner; refusing to use it';
    END IF;
    IF (SELECT extnamespace::regnamespace::text FROM pg_extension WHERE extname = 'pgcrypto') IS DISTINCT FROM 'public' THEN
        RAISE EXCEPTION 'pgcrypto must be installed in schema public';
    END IF;
END
$$;

CREATE SCHEMA IF NOT EXISTS fddp_auth AUTHORIZATION fddp_auth_owner;
REVOKE ALL ON SCHEMA fddp_auth FROM PUBLIC;

-- V2. Keys (HMAC-SHA256, owner decision A1). Loaded by an operator with
--     fddp_auth.put_key, never by a migration. Readable by the owner only.
CREATE TABLE fddp_auth.keys (
    kid        TEXT PRIMARY KEY CHECK (kid ~ '^[A-Za-z0-9_-]{1,32}$'),
    secret     BYTEA NOT NULL CHECK (octet_length(secret) >= 32),
    not_before TIMESTAMPTZ NOT NULL DEFAULT now(),
    not_after  TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- V3. Uses of each assertion (owner decision A4: at most 4, until exp).
CREATE TABLE fddp_auth.jti_uses (
    jti  TEXT PRIMARY KEY,
    aud  TEXT NOT NULL,
    tid  UUID NOT NULL,
    exp  TIMESTAMPTZ NOT NULL,
    uses INTEGER NOT NULL CHECK (uses BETWEEN 1 AND 4)
);
CREATE INDEX jti_uses_exp ON fddp_auth.jti_uses (exp);

-- V4. The verified tenant of a transaction (owner decision A5): keyed by
--     the backend and the 64-bit transaction ID, which never repeats.
CREATE UNLOGGED TABLE fddp_auth.bindings (
    pid INTEGER NOT NULL,
    xid XID8 NOT NULL,
    tid UUID NOT NULL,
    aud TEXT NOT NULL,
    at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (pid, xid)
);
CREATE INDEX bindings_at ON fddp_auth.bindings (at);

ALTER TABLE fddp_auth.keys OWNER TO fddp_auth_owner;
ALTER TABLE fddp_auth.jti_uses OWNER TO fddp_auth_owner;
ALTER TABLE fddp_auth.bindings OWNER TO fddp_auth_owner;
REVOKE ALL ON fddp_auth.keys, fddp_auth.jti_uses, fddp_auth.bindings FROM PUBLIC;

-- V5. base64url (RFC 4648 section 5, no padding) to bytes.
CREATE FUNCTION fddp_auth.b64url_decode(s TEXT) RETURNS BYTEA
LANGUAGE sql IMMUTABLE STRICT
SET search_path = pg_catalog, pg_temp
AS $$ SELECT pg_catalog.decode(pg_catalog.rpad(pg_catalog.translate(s, '-_', '+/'),
                                ((pg_catalog.length(s) + 3) / 4) * 4, '='), 'base64') $$;

-- V6. begin_tenant: verify, count the use, bind the tenant. Every refusal
--     is the same error (SQLSTATE 28000) without detail.
--     Format: v1.<kid>.<payload>.<mac>, mac = HMAC-SHA256(key, "v1.<kid>.<payload>").
CREATE FUNCTION fddp_auth.begin_tenant(assertion TEXT) RETURNS UUID
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    v_now   TIMESTAMPTZ := pg_catalog.statement_timestamp();
    v_parts TEXT[];
    v_key   BYTEA;
    v_claims JSONB;
    v_tid   UUID;
    v_aud   TEXT;
    v_iat   BIGINT;
    v_exp   BIGINT;
    v_jti   TEXT;
    v_uses  INTEGER;
    v_bound UUID;
BEGIN
    BEGIN
        IF assertion IS NULL OR pg_catalog.length(assertion) > 2048
           OR assertion !~ '^v1\.[A-Za-z0-9_-]{1,32}\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]{43}$' THEN
            RAISE EXCEPTION 'refused';
        END IF;
        v_parts := pg_catalog.string_to_array(assertion, '.');
        SELECT k.secret INTO v_key FROM fddp_auth.keys k
         WHERE k.kid = v_parts[2] AND k.not_before <= v_now AND (k.not_after IS NULL OR k.not_after > v_now);
        IF v_key IS NULL THEN
            RAISE EXCEPTION 'refused';
        END IF;
        -- Compare digests of both MACs, so the comparison time does not
        -- depend on how many leading bytes match.
        IF public.digest(fddp_auth.b64url_decode(v_parts[4]), 'sha256')
           <> public.digest(public.hmac(pg_catalog.convert_to(v_parts[1] || '.' || v_parts[2] || '.' || v_parts[3], 'UTF8'),
                                        v_key, 'sha256'), 'sha256') THEN
            RAISE EXCEPTION 'refused';
        END IF;
        v_claims := pg_catalog.convert_from(fddp_auth.b64url_decode(v_parts[3]), 'UTF8')::jsonb;
        IF pg_catalog.jsonb_typeof(v_claims) <> 'object' THEN
            RAISE EXCEPTION 'refused';
        END IF;
        v_tid := (v_claims ->> 'tid')::uuid;
        v_aud := v_claims ->> 'aud';
        v_iat := (v_claims ->> 'iat')::bigint;
        v_exp := (v_claims ->> 'exp')::bigint;
        v_jti := v_claims ->> 'jti';
        IF v_tid IS NULL OR v_aud IS NULL OR v_iat IS NULL OR v_exp IS NULL
           OR v_jti IS NULL OR v_jti !~ '^[A-Za-z0-9_-]{22,64}$'
           OR v_aud <> session_user::text
           OR v_exp <= v_iat OR v_exp - v_iat > 120
           OR pg_catalog.to_timestamp(v_exp) <= v_now
           OR pg_catalog.to_timestamp(v_iat) > v_now + interval '30 seconds' THEN
            RAISE EXCEPTION 'refused';
        END IF;
    EXCEPTION WHEN OTHERS THEN
        RAISE EXCEPTION 'tenant assertion refused' USING ERRCODE = '28000';
    END;

    INSERT INTO fddp_auth.jti_uses AS u (jti, aud, tid, exp, uses)
    VALUES (v_jti, v_aud, v_tid, pg_catalog.to_timestamp(v_exp), 1)
    ON CONFLICT (jti) DO UPDATE SET uses = u.uses + 1
     WHERE u.uses < 4 AND u.aud = EXCLUDED.aud AND u.tid = EXCLUDED.tid
    RETURNING u.uses INTO v_uses;
    IF v_uses IS NULL THEN
        RAISE EXCEPTION 'tenant assertion refused' USING ERRCODE = '28000';
    END IF;

    INSERT INTO fddp_auth.bindings (pid, xid, tid, aud)
    VALUES (pg_catalog.pg_backend_pid(), pg_catalog.pg_current_xact_id(), v_tid, v_aud)
    ON CONFLICT (pid, xid) DO NOTHING;
    SELECT b.tid INTO v_bound FROM fddp_auth.bindings b
     WHERE b.pid = pg_catalog.pg_backend_pid() AND b.xid = pg_catalog.pg_current_xact_id();
    IF v_bound IS DISTINCT FROM v_tid THEN
        RAISE EXCEPTION 'tenant assertion refused' USING ERRCODE = '28000';
    END IF;

    -- Purge a few old rows per call (no scheduler needed). An expired jti
    -- is refused by exp anyway, so deleting it allows nothing.
    DELETE FROM fddp_auth.jti_uses WHERE jti IN
        (SELECT j.jti FROM fddp_auth.jti_uses j WHERE j.exp < v_now - interval '5 minutes' LIMIT 50);
    DELETE FROM fddp_auth.bindings WHERE (pid, xid) IN
        (SELECT b.pid, b.xid FROM fddp_auth.bindings b WHERE b.at < v_now - interval '10 minutes' LIMIT 50);
    RETURN v_tid;
END
$$;

-- V7. current_tenant: this transaction's verified tenant, else NULL. The
--     policies and the reader view filter on it; it never reads app.tenant_id.
CREATE FUNCTION fddp_auth.current_tenant() RETURNS UUID
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$ SELECT b.tid FROM fddp_auth.bindings b
       WHERE b.pid = pg_catalog.pg_backend_pid()
         AND b.xid = pg_catalog.pg_current_xact_id_if_assigned()
         AND b.aud = session_user::text $$;

-- V8. put_key: the operator's step (as the owner or a superuser).
CREATE FUNCTION fddp_auth.put_key(p_kid TEXT, p_secret BYTEA,
                                  p_not_before TIMESTAMPTZ DEFAULT now(), p_not_after TIMESTAMPTZ DEFAULT NULL)
RETURNS VOID
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$ INSERT INTO fddp_auth.keys (kid, secret, not_before, not_after)
      VALUES (p_kid, p_secret, coalesce(p_not_before, now()), p_not_after)
      ON CONFLICT (kid) DO UPDATE SET secret = EXCLUDED.secret, not_before = EXCLUDED.not_before,
                                      not_after = EXCLUDED.not_after $$;

ALTER FUNCTION fddp_auth.b64url_decode(TEXT) OWNER TO fddp_auth_owner;
ALTER FUNCTION fddp_auth.begin_tenant(TEXT) OWNER TO fddp_auth_owner;
ALTER FUNCTION fddp_auth.current_tenant() OWNER TO fddp_auth_owner;
ALTER FUNCTION fddp_auth.put_key(TEXT, BYTEA, TIMESTAMPTZ, TIMESTAMPTZ) OWNER TO fddp_auth_owner;
REVOKE ALL ON FUNCTION fddp_auth.b64url_decode(TEXT), fddp_auth.begin_tenant(TEXT), fddp_auth.current_tenant(),
                       fddp_auth.put_key(TEXT, BYTEA, TIMESTAMPTZ, TIMESTAMPTZ) FROM PUBLIC;

GRANT USAGE ON SCHEMA fddp_auth TO fddp_metrics_reader;
GRANT EXECUTE ON FUNCTION fddp_auth.begin_tenant(TEXT), fddp_auth.current_tenant() TO fddp_metrics_reader;

-- ---- The reader view (owned by the migration owner, the table owner) ----
CREATE VIEW public.drift_metrics_reader_v WITH (security_barrier = true) AS
    SELECT * FROM public.drift_metrics
     WHERE tenant_id = (SELECT fddp_auth.current_tenant());
REVOKE ALL ON public.drift_metrics_reader_v FROM PUBLIC;
GRANT SELECT ON public.drift_metrics_reader_v TO fddp_metrics_reader;

-- ---- The reader loses the table and every existing chunk ----
REVOKE ALL ON public.drift_metrics FROM fddp_metrics_reader;
DO $$
DECLARE
    c REGCLASS;
BEGIN
    FOR c IN SELECT show_chunks('public.drift_metrics') LOOP
        EXECUTE format('REVOKE ALL ON %s FROM fddp_metrics_reader', c);
    END LOOP;
END
$$;

-- No restrictive policy on the hypertable itself: the reader has no
-- privilege on it, and a policy with a sub-SELECT there breaks UPDATE
-- planning on TimescaleDB (run #26: XX000 "variable not found in subplan
-- target list" instead of 42501).

COMMIT;
