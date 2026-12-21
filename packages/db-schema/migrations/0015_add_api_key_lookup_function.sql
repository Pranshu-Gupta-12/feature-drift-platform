-- 0015_add_api_key_lookup_function.sql
--
-- Task 9 — API-key authentication. Adds a single, narrowly-scoped
-- PostgreSQL function that performs ONLY the api_keys hash lookup
-- needed to bootstrap tenant context during authentication.
--
-- WHY THIS IS NEEDED (the RLS chicken-and-egg problem):
-- api_keys already has Row-Level Security enabled
-- (0013_enable_rls.sql) with policy
-- `tenant_id = current_setting('app.tenant_id')`. But at the moment of
-- authenticating an incoming request, the caller's tenant_id is not yet
-- known — discovering it IS the purpose of this lookup. Under RLS, a
-- query with no app.tenant_id set returns zero rows (by design, per
-- packages/db-schema/README.md's documented fail-closed behavior), so
-- the normal `fddp_app` role can never find ANY api_keys row this way,
-- for any tenant.
--
-- This function resolves that by running as SECURITY DEFINER (i.e. as
-- its owner, which bypasses RLS the same way the migration-owning role
-- already does per 0013's documented assumption #3), but its scope is
-- deliberately as narrow as possible:
--
--   - Accepts ONLY a single text parameter: the caller-computed
--     deterministic SHA-256 hash of a presented API key. No other
--     input is accepted — nothing resembling a SQL fragment, a tenant
--     ID, or an arbitrary filter is ever taken as a parameter.
--   - Returns ONLY the five columns needed to authenticate a key: id,
--     tenant_id, scopes, hashed_key (so the caller can perform a final
--     constant-time comparison), and revoked_at (so the caller can
--     reject revoked keys). It never returns any other tenant's data,
--     any other table's data, or any column not needed for
--     authentication.
--   - Performs exactly one operation: `SELECT ... FROM api_keys WHERE
--     hashed_key = p_hashed_key`. It runs no other query, accepts no
--     dynamic SQL, and cannot be parameterized into doing anything
--     else — there is no way to pass it a different WHERE clause, a
--     different table, or a different tenant filter.
--   - Does NOT set app.tenant_id itself — that remains the CALLER's
--     responsibility, after this function returns a result, using the
--     tenant_id this function returns. This function only answers
--     "does a key with this hash exist, and if so, what tenant/scopes
--     does it belong to" — it makes no authorization decision and
--     establishes no session state.
--   - Does NOT become a general RLS bypass: it has exactly one
--     parameter, returns a fixed narrow column set from exactly one
--     table, and cannot be used to read any row not matching the exact
--     hash supplied.
--
-- After this function returns, ALL further database access for the
-- request must continue through the existing RLS-protected path (the
-- caller sets `SET LOCAL app.tenant_id` from this function's result,
-- then queries normally as `fddp_app`, fully subject to RLS exactly as
-- before). This function is the one deliberate, narrow exception
-- documented here — it changes nothing about how any other query is
-- authorized, and no existing RLS policy is altered, weakened, or
-- removed by this migration.

CREATE OR REPLACE FUNCTION lookup_api_key_by_hash(p_hashed_key TEXT)
RETURNS TABLE (
    id          UUID,
    tenant_id   UUID,
    scopes      TEXT[],
    hashed_key  TEXT,
    revoked_at  TIMESTAMPTZ
)
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT api_keys.id, api_keys.tenant_id, api_keys.scopes, api_keys.hashed_key, api_keys.revoked_at
    FROM api_keys
    WHERE api_keys.hashed_key = p_hashed_key;
$$;

-- Only fddp_app (the restricted runtime role, 0013_enable_rls.sql) may
-- execute this function — not PUBLIC, and not any other role. This
-- keeps the RLS-bypass capability confined to exactly the role that
-- already needs to authenticate incoming requests, rather than opening
-- it up repo-wide.
REVOKE ALL ON FUNCTION lookup_api_key_by_hash(TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION lookup_api_key_by_hash(TEXT) TO fddp_app;
