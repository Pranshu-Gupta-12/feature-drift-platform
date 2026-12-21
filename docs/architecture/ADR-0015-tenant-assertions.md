# ADR-0015: Tenant assertions verified in the database

**Status:** Accepted (owner, 2026-12-15), after run #27 (all Task 25 checks
PASS). **Task 25 is complete** (owner, 2026-12-15). The owner decided the
scope on 2026-12-14 (decisions A1–A6,
`FDDP_Next\GP4_TENANT_ASSERTIONS_SCOPE.md`), accepted the deployment needs
below (T25-16) and approved migrations `0026` and `timeseries/0005` for
deployment with the order below (T25-15; approval only).
**Date:** 2026-12-14 (accepted 2026-12-15)
**Scope:** `packages/auth-middleware` (the assertion format, the services'
tenant transactions), `apps/api-gateway` (the issuer), the six request-path
services, migrations `0026_tenant_assertions.sql` and
`timeseries/0005_tenant_assertions.sql`.
**Related:** ADR-0005 (this ADR implements its candidate A, decision N-1);
ADR-0012 (one login per service, which this builds on); ADR-0013 (the API
Gateway, G-P4); ADR-0014 (browser login: a session request gets assertions
like any other).

## Context

Every runtime database login is scoped by row-level security on the custom
setting `app.tenant_id`, which any session can set (ADR-0005 problem 1). A
holder of a service's database password can therefore act as any tenant
(threat T2). ADR-0005 chose candidate A: the tenant comes from a party other
than the credential holder, is verified inside the database by code the
holder cannot change, and is stored where the holder cannot write. The API
Gateway (ADR-0013) authenticates every public request, so it can be that
party. ADR-0005 also lists an EDD amendment for in-database identity
verification; this ADR is that amendment (the EDD file is unchanged).

## Decision

**A1 — HMAC-SHA256 via `pgcrypto`.** Neither pinned database image has an
extension that verifies Ed25519 or RSA signatures. The shared key is held by
the gateway and stored in each database's `fddp_auth.keys`, readable only by
the verifier's `NOLOGIN` owner. Accepted trade-off (owner, explicitly):
whoever can read the key (a superuser, the owner, database backups, the
gateway) can forge an assertion for any tenant. Keys rotate by `kid`.

**A2 — the request path is cut over.** The six request-path logins
(`fddp_registry`, `fddp_ingestion`, `fddp_baseline`, `fddp_query`,
`fddp_alert_rules`, `fddp_notification`) and the metrics reader
(`fddp_metrics_reader`) need a verified tenant. The notification router,
which has no request, moves to its own new login `fddp_notification_router`.
The workers' logins (`fddp_alert_engine`, `fddp_dispatch`, `fddp_stream`,
`fddp_metrics_app`, `fddp_baseline_stats`, `fddp_audit_writer`,
`fddp_archive_retention`) and the router keep `app.tenant_id`: **T2 stays
open for their passwords.** A worker design (their tenant comes from Kafka
or from database rows) is a later ticket.

**A3 — the pinned kits stay as they are.** `fddp_app` keeps the old
`app.tenant_id` path. It has no deployment password (ADR-0012, H2) and is
the one login on the old path among those the request-path services can use.
A service verifies an assertion whenever the request carries the header;
without it, it only sets `app.tenant_id` as before, which a cut-over login
cannot use.

**A4 — one assertion per login and request, up to 4 uses, 60 s.** The
database counts each assertion's uses and refuses a fifth, or any use after
`exp`. The gateway does not need to know how many transactions a route runs
(the cached active-tenant check makes it vary).

**A5 — a verifier-owned table binds the tenant.** `fddp_auth.bindings`
(`UNLOGGED`) is keyed by the backend ID and the 64-bit transaction ID, which
never repeats; `begin_tenant` writes it and `current_tenant()` reads it.

**A6 — naming.** Task 25, this ADR, migrations `0026` and
`timeseries/0005`, package revision r26, checklist `Task_25`, CI step
`db-assertions`.

### The assertion

`v1.<kid>.<payload>.<mac>`: `payload` is base64url (no padding) of the JSON
`{"tid","sub","aud","iat","exp","jti"}`, `mac` is base64url HMAC-SHA256 with
the key `kid` over `v1.<kid>.<payload>`. There is no algorithm field, so a
verifier cannot be talked into another algorithm. `aud` is one database
login; `exp - iat` is 60 s (at most 120 s); `jti` has 128 random bits. One
implementation in `packages/auth-middleware/tenant_assertion.go` serves the
gateway and the tests; a shared test vector holds the Go signer, the harness
and the database verifier to the same bytes.

### The gateway

With `ASSERTION_KEYS` (`kid:base64`, at least 32 bytes, the first signs) the
auth service signs, after an allowed `/v1` request to a built operation, one
assertion per database login of the routed service (`ASSERTION_LOGINS`,
default the `0024` names; the query service gets two) for the principal's
tenant, and returns them in `X-Fddp-Tenant-Assertion`. Envoy copies the
header upstream (`allowed_upstream_headers`) and never logs it. Clients
cannot send it: every `x-fddp-*` request header is refused (ADR-0013). No
assertion on a refusal or a 501 route. Without keys nothing changes.

### The database (`fddp_auth`, in both databases)

- `begin_tenant(assertion)`, `SECURITY DEFINER`, pinned `search_path`:
  checks the format, a `kid` valid now, the MAC (comparing digests),
  `aud = session_user`, `exp` in the future, `iat` at most 30 s ahead,
  `exp - iat` at most 120 s; counts the use (at most 4, same tenant and
  `aud`); binds the tenant to the transaction (a second, different tenant in
  the same transaction is refused). Every refusal is the same error,
  SQLSTATE 28000, without detail. It purges a few expired rows per call; an
  expired `jti` is refused by `exp`, so a missed purge allows nothing.
- `current_tenant()`: this transaction's verified tenant, else NULL. It
  never reads `app.tenant_id`.
- `put_key(kid, secret, not_before, not_after)`: the operator's step, for
  the owner or a superuser only.
- **Restrictive policies** `tenant_assertion` (`TO` the six OLTP logins) on
  every table with a tenant column that has row-level security:
  `tenant_id = current_tenant()` for reads and writes (`id` on `tenants`).
  They are AND-ed with the unchanged `tenant_isolation` policies, so a
  service still sets `app.tenant_id` and both must agree.
- **The reader** loses every privilege on `drift_metrics` and on each
  existing chunk, and reads only `drift_metrics_reader_v`, a
  `security_barrier` view owned by the table owner that admits the verified
  tenant. New chunks copy the hypertable's grants, so they never carry a
  reader grant again: the direct chunk reads and chunk statistics of
  ADR-0005 are closed for it.

### The services

`authmiddleware.Middleware` puts the header into the request context;
`authmiddleware.BeginTx` (used by the six services' tenant transactions and
the active-tenant check) picks the assertion whose `aud` is the pool's login,
refuses one for another tenant, calls `begin_tenant` first, and only then
makes a read-only transaction read-only (counting the use is a write). The
query service reads the view once it exists. The notification router runs as
`NOTIFICATION_ROUTER_POSTGRES_USER` and refuses to start as a cut-over login
(it would see no alert and quarantine every event).

## Consequences

- **T2 is closed for the cut-over logins and the reader:** with the password
  alone, setting `app.tenant_id` opens no row and allows no write.
- **T3 is bounded and slightly widened:** a compromised service process can
  use an assertion it sees up to 4 times within its 60 s, for the tenant of
  that request; a reuse no longer always makes the legitimate request fail.
- **A switched-over service works only behind the gateway.** Called
  directly, it cannot even see its own tenant (its active-tenant check
  fails), so it answers 401. Tests mint assertions with a test key
  (`EnableTestAssertionMinting`, test code only).
- One HMAC and one or two small writes per transaction; the purge runs
  inline.
- **Not done here:** the workers' and the router's logins (T2 open for
  them), `fddp_app` (kits only), API-key management (G-P5), metadata still
  visible to the reader (`approximate_row_count()`, `timescaledb_information`,
  ADR-0005), the quarantine tables (no tenant column; a cut-over login can
  still insert evidence rows and read their four conflict columns), Envoy
  limits and TLS (Deployment, N-4).

### What a deployment needs

- One HMAC key (at least 32 random bytes) with a key ID: in the gateway's
  `ASSERTION_KEYS`, and in each database through `fddp_auth.put_key`, run by
  a superuser. Rotation: add the new key everywhere, then list it first at
  the gateway, then retire the old one with `not_after` after at least the
  assertion lifetime.
- Clocks of the gateway and both databases in sync (the checks allow 30 s
  of skew for `iat`).
- A password for `fddp_notification_router`, given to the notification
  service as `NOTIFICATION_ROUTER_POSTGRES_USER` / `_PASSWORD`.
- Order (owner-approved, T25-15): the r26/r27 services and the gateway
  **without** `ASSERTION_KEYS` (nothing changes yet); then `0026` and
  `timeseries/0005` (as a superuser; `pgcrypto` in `public`); then the key in
  both databases (`fddp_auth.put_key`); then the gateway with
  `ASSERTION_KEYS`. Requests to the six request-path services fail from the
  migrations until the gateway signs; the workers are not affected. (A
  gateway that already signs before the migrations makes every request to
  those services fail, because `fddp_auth.begin_tenant` does not exist yet.)

## Alternatives considered

- **Ed25519 through an extension:** the database would hold public keys
  only, but no pinned image has such an extension; custom images and a
  re-pin of every kit (not chosen, A1).
- **A worker design now** (per-event assertions issued at ingestion):
  changes the frozen event design and needs lifetimes as long as consumer
  lag and replay (not chosen, A2).
- **Moving the kits behind the gateway:** reworks three pinned kits for a
  test-only login (not chosen, A3).
- **One assertion per transaction:** strictly one use, but the gateway
  would have to know each route's transaction count (not chosen, A4).
- **A signed setting instead of the binding table:** no row per
  transaction, but an HMAC on every query and a construction of our own
  (not chosen, A5).

## Verification

Task 25 checklist (`Task_25_Tenant_assertions.md`, T25-01…T25-17): the
format and the shared test vector; the services' and the gateway's handling;
Envoy; the migrations on both real databases; T2 for every cut-over login
and the reader; every refusal of `begin_tenant`; the binding's scope; the
read-only switch; the logins left on `app.tenant_id`; policy coverage and
fail-closed role checks (`db-assertions`); and every existing suite, the
gateway, login and chain suites running through the gateway with
assertions.

**Run #27** (2026-12-14, r27): T25-02…T25-14 PASS, 348 rows with 0 FAIL and
0 NOT RUN, every earlier task's rows unchanged. `db-assertions` on both real
databases: 58 checks, 0 failed (T2 for each cut-over login and the reader,
13 refusal cases, the binding's scope, the read-only switch, the logins left
on `app.tenant_id`, policy coverage, fail-closed). Run #26 found one change
to this design: no restrictive policy on the `drift_metrics` hypertable
itself, because a policy with a sub-SELECT there breaks UPDATE planning on
TimescaleDB; the reader has no privilege on it anyway.
