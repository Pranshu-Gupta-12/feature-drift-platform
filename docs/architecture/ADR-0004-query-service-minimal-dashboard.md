# ADR-0004: Phase 2 Query Service and Minimal Dashboard

**Status:** Accepted (owner, 2026-12-10, review pack T17-01 / R-02, after
run #9: all Task 17 checks and the regression job pass). The security
limitations below remain open (T17-15, ADR-0005).
**Date:** Phase 2, Task 17
**Deciders:** Platform owner (approved the Task 17 architecture contract
and its hardening review), Lead Architect (proposed options)

This ADR stays **Proposed** until Task 17's implementation succeeds, every
required test and the regression suites pass, the scope diff is clean and a
final review confirms the architecture below was implemented as specified.
Only then may it be marked Accepted.

> **Amended by [ADR-0031](ADR-0031-drift-results-export.md)
> (Task 39C):** the service also
> stores export jobs with their audit events, and an export worker runs in
> the same binary with its own two logins.
>
> **Amended by [ADR-0032](ADR-0032-accuracy-view-and-results-download.md)
> (Task 39D):** `window` goes up to 90 days for daily results; the dashboard
> has an Accuracy view and a results download.

**Open security limitation.** The Task 17 security investigation confirmed
that database-level tenant isolation does not protect tenants against
anyone who can issue SQL with a service database credential, and that
TimescaleDB chunks expose cross-tenant data and allow cross-tenant writes
(see [Security limitations](#security-limitations-task-17-investigation)).
These limitations are **not fixed** by Task 17. Their remediation is a
separate security task, proposed in
[ADR-0005](ADR-0005-tenant-identity-hardening-proposal.md).

## Context

EDD §33 Phase 2 ends with a "basic Query Service + minimal dashboard
(read-only, no alerting yet)". Tasks 15 and 16 delivered the drift engine
and the stream worker, which writes raw 5-minute rows to `drift_metrics`.
The EDD leaves several points open or in tension:

- §13.2 shows `GET /v1/models/{id}/drift?window=30d`, a Redis
  pre-aggregated cache and "downsampled" queries; §24 lists
  `GET /v1/models/{id}/versions/{version_id}/drift` and a distribution
  endpoint. No rollups exist, and §27.3 keeps raw 5-minute data only
  7–14 days.
- The OpenAPI response (`DriftTimeSeries`) described one series, while a
  model version has many features and metrics, and both stream and batch
  rows may exist for the same window.
- §22 gives machines API keys "(predictions, queries)" with per-key
  scopes, but no scope vocabulary existed; §23 has no metrics resource.
- §11/§28 make the API Gateway the sole public ingress; it does not exist.
- §26 specifies a React + TypeScript SPA "against the OpenAPI-generated
  client", while the structure check forbade `package.json` as a stage
  guard.

## Decision

**Query Service boundary.** `apps/query-service` is an internal, read-only
Go service (`net/http`). It is reached through the API Gateway in
production and is not documented as a public endpoint. It authenticates and
authorizes every request itself (defense in depth) and has **no CORS**:
CORS belongs to the real public-ingress topology. Local dashboard
development uses a Vite dev-server proxy for `/v1`. No gateway is
implemented.

**API surface (§24 over §13.2).** The §24 paths are kept. The §13.2 path
is treated as illustrative.

- `GET /v1/models/{id}/versions/{version_id}/drift` returns an array of
  `DriftTimeSeries`, one per (`feature_name`, `metric_type`,
  `computed_by`); `computed_by` is a series attribute only.
- `GET …/features/{feature}/distribution` is **deferred**: window and
  baseline histograms are not stored. After authentication and
  authorization it returns **501** without touching any data, and the
  contract documents 401/403/501 only — no false 200.

**Raw only, no cache, no downsampling.** Phase 2 serves the stored raw
5-minute points. `window` is `1h`–`168h` or `1d`–`7d` (default `24h`),
the half-open range `[now − window, now)` on `window_start`. **7 days** is
the lowest raw retention §27.3 guarantees; the 30-day view of the §9 user
story depends on future hourly/daily rollups. No Redis query cache.
At most 10,000 points per response: `LIMIT 10001`, more → 400 with no
data, never a partial response; no pagination. Filters: repeatable
`feature_name` (≤ 100 occurrences, ≤ 50 distinct, 1–256 bytes of UTF-8,
no NUL) and `metric_type` (enum, ≤ 8 occurrences). No status or
`computed_by` filter. Unknown parameters are ignored; malformed query
strings are rejected (`url.ParseQuery`), never silently dropped.
Series are ordered bytewise (`COLLATE "C"`).

**Stream and batch stay separate.** Stream and batch rows of the same
window are separate series and are never drawn as one line. There is no
read-time reconciliation and batch is not made authoritative at query
time; that is the later batch-reconciliation work (§31).

**Authentication: OIDC and API keys.** The frozen authenticators are used
unchanged through a service-local composite: `X-Api-Key` only → API-key
authenticator; `Authorization` only → OIDC; both headers, neither, or a
repeated header → 401.

**Scope convention `query:read` (introduced by this task).** `query:read`
is the canonical machine-credential scope for reading Query Service
metrics. API keys without it — including empty-scope and ingest-only keys
— get 403. OIDC scopes grant nothing here. No other scope is defined. The
frozen API-key authenticator is not modified.

**RBAC mapping.** No new RBAC resource. OIDC principals need
`model/model_version: read` (owner, admin, ml_engineer, viewer;
billing_admin → 403); `policy.yaml` is unchanged. Unknown or empty OIDC
roles are already rejected at authentication (401) by Task 10. API-key
principals carry no role and are authorized only by `query:read`.

**Request order.** Authenticate (identity lookups only) → authorize →
tenant and path validation → raw parameter counting → full query parsing
→ value validation → domain access. No domain data is read before
authorization. Cross-tenant, nonexistent and mismatched model/version all
return the identical 404 `{"error":"model version not found"}`;
status/body disclosure is controlled, but residual timing side channels
are not claimed to be eliminated.

**Read-only database access.** A dedicated SELECT-only TSDB role,
`fddp_metrics_reader`, created idempotently by
`timeseries/0003_create_query_reader_role.sql`. It fails closed, changing
nothing, if a role of that name already exists with SUPERUSER, BYPASSRLS,
CREATEROLE, CREATEDB or REPLICATION, as a member of any role, or as the
owner of `drift_metrics` (an owner bypasses RLS). Its password is
set out of band (secrets-manager boundary, EDD §28). OLTP access keeps
`fddp_app` with `BEGIN READ ONLY`; no OLTP reader role is added. Every
transaction sets `SET LOCAL app.tenant_id` from the principal. This
isolates tenants for the service's own queries; it is not a boundary
against a holder of the database credentials, and on TimescaleDB the
reader can reach chunks directly (see Security limitations).

**Dashboard: React + TypeScript.** `apps/web-dashboard` uses React,
strict TypeScript and Vite, with Vitest for tests and a hand-built SVG
chart — the minimum needed; no router or state library. The
`verify-structure.sh` ban on `package.json` was a stage guard and now
allows exactly `apps/web-dashboard/package.json` (ignoring
`node_modules/`).

**OpenAPI-generated client.** §26's "OpenAPI-generated client" is read
as a generated *client*, not only types: `@hey-api/openapi-ts` generates
types and the callable `getDriftTimeSeries` into `src/api/generated/`
(committed, checked for drift in CI). The dashboard calls only that
generated operation, with base URL `/v1` on its own origin and an auth
hook that answers only the bearer scheme, so exactly one credential is
sent. The generator configuration lives in the dashboard package rather
than in the still-empty `tools/schema-codegen` scaffold.

**Dashboard authentication.** Production: browser → API Gateway (OIDC
login) → Query Service, deferred until the Gateway exists. A production
build shows that notice and makes no API calls. Development only: a
pasted bearer token held in React state (never stored, logged or put in
the URL), visibly labelled DEVELOPMENT ONLY. API keys are not a dashboard
login mode.

## Alternatives considered

- **OIDC-only queries** — rejected: §22 assigns API keys to queries.
- **Accepting any valid API key** — rejected: an ingest-only key could
  read data, which §22 forbids.
- **A new RBAC resource for metrics** — rejected: §23 has none;
  `model/model_version` read matches §8 and §16.
- **30-day raw window** — rejected: it would silently become incomplete
  once §27.3 retention is enforced.
- **One series per (feature, metric) with per-point `computed_by`, or
  batch-preferred reads** — rejected: ambiguous lines and premature
  reconciliation.
- **Implementing distribution or not routing it** — rejected: no data
  exists; an unrouted path would contradict the documented contract.
- **Reusing `fddp_metrics_app` in read-only transactions** — rejected:
  least privilege (§28).
- **CORS in the Query Service** — rejected: an ingress concern.
- **Build-free JavaScript, or types-only generation** — rejected: §26
  specifies React + TypeScript and a generated client.
- **A tenant-filtered `security_barrier` view as the reader's only
  object** — not adopted as a fix. A prototype closed the tested
  direct-chunk and chunk-`pg_stats` paths, but its filter reads the same
  caller-settable `app.tenant_id`, so it does not prevent tenant-setting
  spoofing. It may be reconsidered as one part of ADR-0005.

## Consequences

- New: `apps/query-service`, `apps/web-dashboard`,
  `timeseries/0003_create_query_reader_role.sql`,
  `.github/workflows/web-dashboard.yml`; `verify-structure.sh` allows the
  query-service `go.mod` and the dashboard `package.json`.
- OpenAPI changes are limited to `getDriftTimeSeries`,
  `getFeatureDistribution`, `DriftTimeSeries`, the `FeatureDistribution`
  description, `Error` and `BearerAuth`.
- Until a baseline-statistics producer exists the stream worker writes no
  metrics, so production queries return `[]`.
- API-key revocation or scope removal takes effect when the key's Redis
  cache entry expires (inherited Task 9 behavior).
- The dashboard is development-grade until the Gateway's login exists.
- The database security limitations below remain open; ADR-0005 proposes
  a separate task for them.

## Security limitations (Task 17 investigation)

> **Owner decision (2026-12-10, T17-15):** these limitations are not fixed
> in Tasks 0–20. Their remediation is scheduled as its own security task
> after Tasks 0–20, per [ADR-0005](ADR-0005-tenant-identity-hardening-proposal.md)
> (accepted as future work; design not yet chosen). Until then every
> service database credential must be protected as a secret (EDD §28).
> The r8 worker roles `fddp_baseline_stats` and `fddp_archive_retention`
> follow the same caller-set `app.tenant_id` pattern (with narrower grants).

Evidence comes from the Task 17 security investigation (Phase 1),
performed on 2026-10-10 against disposable PostgreSQL 16.15 databases with
TimescaleDB 2.15.2 (Apache-only build), migrated with the repository's
`timeseries/migrate.sh` and queried as the real `fddp_metrics_reader` and
`fddp_metrics_app` roles. The experiments were not rerun for this
closeout; the scratch databases were dropped afterwards.

### 1. Application-level tenant isolation (what holds)

The Query Service takes the tenant only from the authenticated principal,
never from the path, query or headers. Each database transaction is
`BEGIN READ ONLY` with `SET LOCAL app.tenant_id` set to that tenant, and
every query goes through the `drift_metrics` hypertable, where the
`tenant_isolation` RLS policy applies. Through that path a tenant sees only
its own rows, and no rows without tenant context. This protects against
bugs in the service's own queries. It assumes the service code and its
database credentials are not compromised.

### 2. Database-credential threat (not protected)

`app.tenant_id` is an ordinary custom setting, and any session can set it.
The investigation confirmed that a connection with the reader's
credentials can read another tenant's rows simply by setting the other
tenant's UUID itself, with `SET LOCAL` in a transaction or a session-level
`SET`. Anyone who can issue arbitrary SQL with a service database
credential can therefore act as any tenant. The current design does
**not** protect tenants against compromise or misuse of those
credentials. The same pattern is used by every service database role:
`fddp_metrics_reader`, `fddp_metrics_app` and the shared OLTP role
`fddp_app` (OLTP was not separately tested in the investigation). Until
this is remediated, each such credential must be treated as granting
access to every tenant's data its grants reach, and protected as a secret
(EDD §28).

### 3. TimescaleDB direct-chunk read exposure (reader)

Chunks of the `drift_metrics` hypertable live in `_timescaledb_internal`,
where TimescaleDB grants PUBLIC `USAGE`. Each chunk receives a copy of the
hypertable's grants, including the reader's SELECT, but has row-level
security disabled and no policy. The investigation confirmed:

- `SELECT` from a chunk as `fddp_metrics_reader`, with no tenant context,
  returned every tenant's rows;
- `pg_stats` exposed chunk statistics, including other tenants' feature
  names among `feature_name`'s most common values, without tenant context;
- the reader could not write to the hypertable or a chunk.

This exposure is reachable only with the reader's database credentials:
the Query Service's SQL is fixed, names only `drift_metrics` and binds
every value. Plain PostgreSQL without TimescaleDB has no chunks and is not
affected by this item, but is affected by item 2. Durable fixes within
Task 17 were ruled out experimentally: revoking the reader's grants on
existing chunks is undone for new chunks and by 0003's own re-grant;
enabling RLS on a chunk is not inherited by new chunks; and removing
PUBLIC's `USAGE` on `_timescaledb_internal` broke ordinary hypertable
reads and writes for both runtime roles.

### 4. TimescaleDB direct-chunk write bypass (writer, Task 16)

The frozen Task 16 writer role `fddp_metrics_app` holds INSERT and UPDATE
on every chunk. Through the hypertable, an insert of another tenant's row
was rejected by the policy's `WITH CHECK`. Writing to a chunk directly,
under one tenant's context, inserted another tenant's row and updated
another tenant's rows. The stream worker's own SQL writes only through the
hypertable, but this path is open to anyone holding the writer's
credentials. The writer is **not** fixed by Task 17 and remains
vulnerable; ADR-0005 proposes the follow-up.

### Not affected

No PUBLIC privilege exists on `drift_metrics` or its chunks. Column-level
grants do not survive 0003: `REVOKE ALL` also removed them on the
hypertable and its chunks. Role memberships, SUPERUSER, BYPASSRLS,
CREATEROLE, CREATEDB, REPLICATION and ownership of `drift_metrics` are
rejected by 0003 before any change. A role without superuser rights
could not make the tenant setting persistent: `ALTER ROLE CURRENT_USER SET
app.tenant_id` was denied (tested on a disposable role holding the
reader's grants, not on the real reader). This does not limit item 2,
which needs only a per-session or per-transaction setting.
