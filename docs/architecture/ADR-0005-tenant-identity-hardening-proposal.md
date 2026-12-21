# ADR-0005: Database Tenant-Identity Hardening (Proposal)

**Implementation:** candidate A is implemented by
[ADR-0015](ADR-0015-tenant-assertions.md) (Accepted; Task 25 complete,
owner 2026-12-15; decisions A1–A6) for the request-path logins and the
metrics reader; the workers' logins keep `app.tenant_id` (a later ticket).

**Status:** Accepted as future work (owner, 2026-12-10, review pack T17-15 /
R-20 / R-03) — scheduled as its own security task after Tasks 0–20. Not
implemented. No candidate is chosen: the owner decides between A, B and C
before any work starts.
**Decision (owner, 2026-12-12, N-1):** **candidate A** (signed tenant
assertions verified in the database), implemented **after the API Gateway**
exists; B and C not chosen. The gateway-independent hardening was done first
as **Task 22** ([ADR-0012](ADR-0012-per-service-db-logins.md)): one database
login per service (migration `0024`) and the drift-metrics write functions
(`timeseries/0004`), which close the writer's chunk path. The caller-settable
`app.tenant_id` (T2) and the reader view remain for candidate A. The API
Gateway exists since Task 23 ([ADR-0013](ADR-0013-api-gateway.md)); its
issuer side (signed assertions, G-P4) is built together with candidate A.
**Date:** Task 17 closeout
**Scope:** A separate security task, to be scheduled on its own. Nothing
here is implemented by Task 17, and nothing here changes Tasks 1–17.

This document proposes how to close the database security limitations
recorded in
[ADR-0004](ADR-0004-query-service-minimal-dashboard.md#security-limitations-task-17-investigation).
It evaluates candidate designs; it does not select one. A design is
adopted only by a later ADR after review.

## Problem

1. **Caller-settable tenant identity.** Every service database role
   (`fddp_metrics_reader`, `fddp_metrics_app`, the shared OLTP role
   `fddp_app`) is scoped by RLS on the custom setting `app.tenant_id`,
   which any session can set. Anyone who can issue SQL with one of these
   credentials can act as any tenant (confirmed for the reader).
2. **TimescaleDB chunks.** Chunks of `drift_metrics` carry copies of the
   hypertable's grants but no RLS. The reader can read every tenant's rows
   and chunk `pg_stats` without any tenant context; the writer can insert
   and update other tenants' rows directly in chunks, bypassing
   `WITH CHECK` (both confirmed).

## Threat model

| Id | Threat | Target of this task |
|---|---|---|
| T1 | Bug in a service's own queries | Already covered by RLS through the hypertable; must stay covered |
| T2 | A service database credential is stolen or misused, without control of the running service process | **No access to any tenant's rows** through that credential alone |
| T3 | Full compromise of a running service process (it sees live requests, credentials and anything in memory) | Bounded: access only to tenants whose requests pass through the process during the compromise, for at most an assertion's lifetime; no access to other tenants |
| T4 | Table owner, superuser or migration role | Out of scope (they bypass RLS by design); covered by operational controls |

The invariant for T2: *a holder of a service database credential cannot
read or write another tenant's rows, even by issuing arbitrary SQL as that
role.* T3 cannot be fully prevented by any database design: a process that
legitimately handles tenant B's request must be able to read tenant B's
data during that request.

## Why the obvious fixes do not work

- **Any setting the session can change** (custom GUCs, `SET LOCAL`) is
  chosen by the credential holder. Confirmed by the Task 17 investigation.
- **`security_barrier` views** prevent leaky predicates from seeing
  filtered rows; they do not make a caller-chosen identity trustworthy.
- **Per-tenant roles reached by `SET ROLE`** need the service role to be a
  member of every tenant role, so the credential holder can switch to any.
- **Identity minted by the service itself:** the service is the credential
  holder. Any key it uses to sign tenant claims is available to whoever
  controls its credentials or process.

The tenant identity must therefore (a) originate from a party other than
the database-credential holder, (b) be verified inside the database by
code the credential holder cannot change, and (c) be stored for the
transaction where the credential holder cannot write.

## Candidate A: signed tenant assertions verified in the database

Evaluated as a candidate only. Each element below must hold, or the design
fails.

### Who issues them

- The **API Gateway** (EDD §11, §28), which does not exist yet. After it
  authenticates the request (OIDC token or API key), it issues a short-lived
  assertion for that request's tenant and passes it to the backend
  service.
- **Not** the Query Service or any service holding a database credential
  (see above). Consequence: API-key verification must happen in the
  issuer, not only in the services' frozen `APIKeyAuthenticator`.
- The signing key lives only with the issuer (secrets manager or KMS),
  never in a backend service or the database.

### What an assertion contains

`tenant_id`, principal id, `aud` (the exact database role allowed to use
it, e.g. `fddp_metrics_reader`), `iat`, `exp` (on the order of a minute),
a random `jti` of at least 128 bits, and a key id `kid`. Optionally a
digest of the request (method, path, query) so an assertion cannot be
reused for a different request.

### How the database verifies them

- **Preferred: asymmetric signatures (Ed25519).** The database holds only
  public keys, so reading them does not enable forgery. Verification in
  SQL needs an extension: `pgcrypto` cannot verify Ed25519 or RSA
  signatures. Candidates (for example, a JWT session-verification
  extension in the style of `pg_session_jwt`, or `pgsodium`) must be
  checked for availability on the target PostgreSQL/TimescaleDB
  deployment, licensing and maintenance before adoption.
- **Fallback: HMAC-SHA256 via `pgcrypto`.** The database then holds the
  shared secret; it must be readable only by the verifier's owner role.
  Anyone who obtains it (owner, superuser, backups) can forge assertions.
  Acceptable only if that trade-off is explicitly approved.
- Verification runs in a `SECURITY DEFINER` function (for example
  `fddp_auth.begin_tenant(assertion text)`) owned by a dedicated `NOLOGIN`
  role, with a pinned `search_path`. It checks the signature against the
  key for `kid`, `aud = session_user`, `exp`, `iat` within a bounded clock
  skew, and that `jti` was never used. Runtime roles get only `EXECUTE` on
  this function.

### How identity is bound to the transaction

- The verified tenant must **not** be stored in a custom GUC (the caller
  can overwrite it). Options to evaluate:
  1. An extension-provided setting that only the verifier can set (for
     example a superuser-only parameter). This needs an extension.
  2. A verifier-owned `UNLOGGED` table keyed by `(pg_backend_pid(),
     transaction id)`, written only by the definer function. Rows from
     other transactions never match. Caveat: the definer function writes,
     so the service's transactions could no longer be `BEGIN READ ONLY`;
     read-only would then rest on grants alone. Stale rows need purging.
- Policies and views filter on a definer function such as
  `fddp_auth.current_tenant()`, which returns NULL (no rows) when no
  verified tenant exists for the current transaction. They must never fall
  back to `app.tenant_id`.

### Why the caller cannot forge or substitute a tenant

- **Forge:** the signing key is not in the database (Ed25519) or not
  readable by runtime roles (HMAC), and not in any backend service.
- **Change after verification:** the verified tenant is in state the
  caller cannot write; `app.tenant_id` is no longer trusted.
- **Use another role's assertion:** `aud` must equal `session_user`.
- **Replay:** each `jti` is recorded in a verifier-owned table with a
  unique constraint, so an assertion works once, and only until `exp`.
- **Substitute another tenant's live assertion (T3):** a compromised
  process that sees tenant B's assertion can use it once before it
  expires; the legitimate request then fails on the reused `jti`, which is
  detectable. Tenants with no requests during the compromise are not
  reachable. This is the T3 bound, not full protection.

### Writer and OLTP roles under candidate A

- **Stream worker (`fddp_metrics_app`).** It has no live end-user request;
  its tenant comes from Kafka events. Assertions would have to be issued
  at ingestion, carried in each event and bound to the event id. They
  would need lifetimes long enough for consumer lag and replay
  (ADR-0003), which weakens the replay bound. This changes the frozen
  Task 13–16 event and worker design and is an open question. A smaller
  step that does not need assertions: remove the writer's direct grants
  and route writes through a definer function that rejects rows whose
  tenant differs from the verified one. That closes the chunk write path
  for T1, not T2.
- **OLTP (`fddp_app`).** It is shared by model-registry, ingestion,
  baseline and query. Splitting it into per-service roles with minimal
  grants reduces exposure regardless of the identity design. The API-key
  lookup function (migration 0015) runs before a tenant is known and must
  remain usable.

## Candidate B: per-tenant database credentials from a broker

A broker issues short-lived per-tenant database credentials to a service.
The broker must still verify end-user proof from the Gateway, otherwise
the service can request any tenant's credentials. It moves verification
out of the database at the cost of a connection pool per tenant and
credential churn. Evaluate against candidate A.

## Candidate C: physical separation

A database or schema per tenant. Strongest isolation, highest operational
cost (migrations, pooling, TimescaleDB jobs per tenant). Listed for
completeness.

## Compensating controls (needed with any candidate, insufficient alone)

Database credentials in a secrets manager with rotation; network policy
so only the owning service can reach each database; per-service roles;
audit logging of sessions and statements for runtime roles; alerting on
direct `_timescaledb_internal` access. These reduce T2 likelihood but do
not meet the invariant.

## TimescaleDB chunk access and metadata

- **Reader.** Give the reader no grant on the hypertable, only `SELECT` on
  an owner-owned `security_barrier` view filtering on the verified tenant.
  Chunks then never receive a reader grant. The Task 17 prototype
  confirmed this closes direct chunk reads and chunk `pg_stats`, and keeps
  chunk exclusion and the window index. With `app.tenant_id` as the filter
  it does **not** stop spoofing; it becomes a fix only together with a
  verified tenant.
- **Writer.** Give the writer no direct `INSERT`/`UPDATE` on the
  hypertable. Write through a definer function that checks the tenant;
  measure the cost of batched upserts.
- **Each TimescaleDB object type must be checked:** new chunks, compressed
  chunks, continuous aggregates and the future rollups (§13.2, §27.3)
  each carry their own grants and statistics.
- **Metadata still visible to runtime roles:** `approximate_row_count()`
  showed the total row count across tenants; `timescaledb_information`
  shows chunk names and time ranges. Decide whether this is acceptable.
  Revoking `EXECUTE` or `USAGE` from PUBLIC on extension objects affects
  every role and was shown to break hypertable access for `USAGE`.
- Check whether newer TimescaleDB versions change chunk privilege or RLS
  propagation; do not assume.

## Key protection and rotation

- Issuer keys in KMS or a secrets manager; public keys (or the HMAC
  secret) in a verifier-owned table with `kid`, `not_before` and
  `not_after`, readable only by the verifier role.
- Rotation: publish the new key, issue with it after an overlap at least as
  long as the maximum assertion lifetime plus clock skew, then retire the
  old `kid`. Revocation is removing a `kid`.
- Database credential rotation per role, without downtime (two login roles
  or rolling password changes), documented as a runbook.

## Failure behavior

Fail closed everywhere. A missing, malformed, expired, replayed or
wrong-audience assertion, an unknown `kid`, or a missing extension
produces no tenant, hence no rows or an explicit error — never a fallback
to `app.tenant_id`. The service maps these to a generic error without
detail. Clock skew is bounded. The `jti` table has a purge job, and a
failed purge must not allow reuse. The verification latency budget is
measured.

## Migration safety

- Additive migrations with the fail-closed role checks used by Task 17's
  0003; reject unsafe pre-existing roles before any change.
- No permanent dual mode: accepting either `app.tenant_id` or an
  assertion would keep the hole open. Cutover per role: deploy services
  that send assertions first, then a migration that removes the legacy
  path for that role.
- Decide whether `FORCE ROW LEVEL SECURITY` is needed so owner-run jobs
  are also checked, and how migrations then run.
- 0001/0002 and earlier migrations stay frozen unless an amendment ADR
  allows changing them.

## Regression tests required

- T2 for each role: with the credential only, `SET`/`SET LOCAL
  app.tenant_id`, `set_config`, direct hypertable, chunk and compressed
  chunk access, `pg_stats`, metadata functions, and writes — no
  cross-tenant row read or written.
- Assertions: valid; tampered signature; wrong `aud`; expired; future
  `iat` beyond skew; reused `jti`; unknown or retired `kid`; tenant B's
  assertion used in a transaction for tenant A; the verified tenant not
  surviving into the next transaction or another backend.
- New chunks and compressed chunks never gain a direct runtime grant.
- Migration: unsafe roles rejected before change; idempotent re-runs;
  unrelated roles and table ownership unchanged.
- All existing service suites (query, model-registry, ingestion, baseline,
  stream-worker) unchanged in behavior; performance of reads and batched
  writes measured.

## Prerequisites and open questions

- The API Gateway must exist as the issuer (candidate A or B).
- Extension availability and licensing on the target deployment.
- Writer assertions versus Kafka replay and consumer lag.
- An EDD amendment for in-database identity verification, and how API-key
  verification moves to the issuer.

## Non-goals

No change to Task 17's query behavior, API contract, dashboard or
authentication. No change to Tasks 1–16 until this proposal is accepted
and its own task is scheduled.
