# apps/query-service

**Status:** Implemented (Task 17, Phase 2 per EDD §33) — the basic,
read-only Query Service. Design and decisions:
[ADR-0004](../../docs/architecture/ADR-0004-query-service-minimal-dashboard.md)
(Accepted 2026-12-10).

**Task 22 (database hardening, migration `0024`, ADR-0012):** this service logs in as its own
database login, `fddp_query`, with only the privileges its code uses (it no longer uses the
shared `fddp_app`, which stays only for the pinned verification kits). The tenant identity
(`app.tenant_id`) is still caller-settable: the holder of `fddp_query`'s password can act as any
tenant on this service's tables until ADR-0005 candidate A (after the API Gateway).

**Purpose (EDD §12, §13.2, §24):** read-only query API over the drift
metrics the stream worker writes (Task 16). It never writes drift results
(EDD §12: the write path is workers only).

**Language:** Go (EDD §26, ADR-0001), `net/http` only, conventions of
`apps/model-registry-service` and `apps/baseline-service`.

**Deployment boundary:** an **internal** service. The public ingress is
the API Gateway (EDD §11, §28), which does not exist yet; this service is
not meant to be exposed to the internet. It still authenticates and
authorizes every request itself (defense in depth). It has no CORS
handling: local dashboard development goes through the Vite dev proxy
(see `apps/web-dashboard`).

## Endpoints (`openapi.yaml`, Metrics/Query)

| Method | Path | Success |
|---|---|---|
| GET | `/v1/models/{id}/versions/{version_id}/drift` | 200 array of `DriftTimeSeries` |
| GET | `/v1/models/{id}/versions/{version_id}/features/{feature}/distribution` | **501** — deferred: window and baseline histograms are not stored yet |

| POST | `/v1/export/drift` | 202 `ExportJob` (Task 39C) |
| GET | `/v1/export/drift/{job_id}` | 200 `ExportJob` |
| GET | `/v1/export/drift/{job_id}/download` | 200 `text/csv` |

`HEAD` is served for both (Go 1.22 method patterns).

### Drift query

| Parameter | Rule |
|---|---|
| `window` | `1h`–`168h` or `1d`–`7d`; with `resolution=1d` also `8d`–`90d` (Task 39D, [ADR-0032](../../docs/architecture/ADR-0032-accuracy-view-and-results-download.md)); default `24h`, at most once. Range is `[now − window, now)` on `window_start`, server clock in UTC (microsecond precision) |
| `feature_name` | repeatable, exact match; ≤ 100 occurrences, ≤ 50 distinct; each 1–256 bytes of valid UTF-8, no NUL; duplicates ignored |
| `metric_type` | repeatable; `psi`, `ks`, `chi_squared`, `js_divergence`, and (Task 27, [ADR-0017](../../docs/architecture/ADR-0017-ground-truth-concept-drift.md), only with `resolution=1d`, else 400) the concept-drift metrics `accuracy`, `f1`, `auc`, `brier`, `ece`, `macro_f1`, `label_count`, (Task 39B) `mae`, `rmse`, `bias`, and `cusum_*`, whose `feature_name` is the label; ≤ 8 occurrences; duplicates ignored |
| `resolution` | `5m` (default): the 5-minute series of the stream and the nightly batch; `1h` or `1d`: the batch rollups (Task 26, [ADR-0016](../../docs/architecture/ADR-0016-batch-reconciliation.md)), one series per feature and metric, `computed_by` `batch`; at most once; anything else is 400 |
| `reprocess_job_id` | Task 28 ([ADR-0018](../../docs/architecture/ADR-0018-backfill-reprocessing.md)): a reprocess job of this version (404 otherwise, checked in `reprocess_jobs`); returns its results at `resolution` over the job's days from `drift_metrics_reprocess_reader_v`, every series `computed_by` `batch`; not with `window` or a concept-drift `metric_type` (400); at most once |
| anything else | ignored (no `from`/`to`, status or `computed_by` filters) |

- **Raw 5-minute points only, at most 7 days.** 7 days is the lowest raw
  retention EDD §27.3 guarantees; 30-day views need the future
  hourly/daily rollups. No aggregation, downsampling or cache.
- **One series per (`feature_name`, `metric_type`, `computed_by`).**
  Stream and batch measurements of the same window are separate series;
  nothing is reconciled at query time.
- **Order:** series by `feature_name`, `metric_type`, `computed_by`
  (`COLLATE "C"`, deterministic bytewise comparison); points by
  `window_start`. Repeated requests over the same data return identical
  bytes.
- **Cap:** at most 10,000 points. The query reads `LIMIT 10001`; more
  than 10,000 rows is a 400 with no data — never a partial response. No
  pagination.
- `model_version_id` in the response comes from the database (lower
  case), never from the path.

### Request sequence

1. Authenticate (auth middleware). Only identity lookups happen here
   (the API-key Redis/PostgreSQL lookup).
2. Authorize the principal → 403.
3. Tenant identity (non-UUID → 500) and path UUIDs → 400.
4. Count raw `feature_name` / `metric_type` occurrences (keys decoded,
   values not, so an encoded key cannot bypass the limit) → 400.
5. Parse the whole query with `url.ParseQuery` — malformed
   percent-encoding or a raw `;` is a 400, never a silently dropped
   parameter.
6. Validate decoded values → 400.
7. Domain access: OLTP version check (→ 404), then the TSDB query.

### Errors

| Status | Body | When |
|---|---|---|
| 400 | `{"errors":[{"field","message"}]}` | invalid path, query, or more than 10,000 points. Messages are fixed text and never echo submitted values |
| 401 | `unauthorized` (text, from the auth middleware) | missing/invalid/expired credentials; an OIDC token with a missing or unknown role (Task 10); **both** `X-Api-Key` and `Authorization`; either header repeated |
| 403 | `{"error":"forbidden"}` | role or scope not allowed |
| 404 | `{"error":"model version not found"}` | nonexistent version, version of another model, or another tenant's model/version — one identical body |
| 431 | (net/http) | request line + headers over Go's 1 MiB default, rejected before authentication |
| 500 | `{"error":"internal error"}` | database failure or timeout (10 s per transaction), or a non-UUID tenant claim; never partial data |
| 501 | `{"error":"feature distribution is not implemented"}` | distribution endpoint, after authentication and authorization |

## Drift results export (Task 39C)

[ADR-0031](../../docs/architecture/ADR-0031-drift-results-export.md);
complete, owner 2026-12-24. A person who may read the results asks for a CSV
file of one model version: `resolution` `1d` (default) or `1h`, `from` and
`to` in UTC days (at most 366, both included), optionally `feature_names` and
`metric_types`. Raw predictions, feature values and labels are never
included. API keys get 401.

- 400 invalid body, 404 unknown version or export (also another
  workspace's), 429 with 3 exports already waiting or running, 409 download
  before completion or after a failure, 410 after 7 days, 503 when exports are
  not enabled.
- Columns: `model_version_id`, `resolution`, `window_start`, `window_end`,
  `feature_name`, `metric_type`, `value`, `sample_count`; ordered by window,
  feature and metric. Times are in Indian Standard Time with their offset
  (`2026-10-01T05:30:00+05:30`), as on the dashboard. A name that a spreadsheet would run as a formula gets a
  leading apostrophe.
- An export with more than `DRIFT_EXPORT_MAX_ROWS` rows fails with
  `too_many_rows`; a file is never cut.
- The worker loop (`DRIFT_EXPORT_WORKER_ENABLED`) runs in the same binary,
  beside the API or alone (`QUERY_API_ENABLED=false`), with its own two
  logins. A job whose worker disappeared is taken again after the lease.

## Authentication and authorization

- **Humans:** `Authorization: Bearer <OIDC ID token>` → frozen
  `OIDCAuthenticator`; RBAC `model/model_version` **read** (owner, admin,
  ml_engineer, viewer; billing_admin → 403). `policy.yaml` is unchanged.
- **Machines:** `X-Api-Key` → frozen `APIKeyAuthenticator` (Redis cache,
  PostgreSQL source of truth). The key must carry the **`query:read`**
  scope, introduced by Task 17 (ADR-0004). Keys without it — empty scopes,
  ingest-only keys — get 403. API-key principals have no RBAC role.
- OIDC scopes grant nothing here.
- A revoked key, or a key whose `query:read` scope is removed, keeps
  working until its Redis cache entry expires (`API_KEY_CACHE_TTL`,
  default 5 min) — inherited Task 9 behavior.
- Tenant identity comes only from the authenticated principal; no path,
  query, header or body value can change it. This is an API-level
  guarantee: at the database level the tenant is the caller-settable
  `app.tenant_id` (see Security limitations).
- Uniform 404s control status/body disclosure; residual timing side
  channels are not guaranteed to be eliminated.

## Data access

| Store | Role | Mode |
|---|---|---|
| OLTP (`POSTGRES_*`) | `fddp_query` | `BEGIN READ ONLY`, `SET LOCAL app.tenant_id` — model/version check; API-key lookup |
| Rollups (`resolution=1h\|1d`, Task 26) | **`fddp_metrics_reader`** (only `drift_metrics_rollups_reader_v`, `timeseries/0006`) | as below — `drift_metrics_rollups_reader_v`, filtered by `resolution` |
| Export jobs (Task 39C) | `fddp_query` | read-write only here: `drift_exports` (create, read) and `audit_outbox` (write) |
| Export worker (Task 39C) | `fddp_drift_exporter`, `fddp_metrics_exporter` | definer functions only (`0041`, `timeseries/0010`) |
| Metrics (`TIMESCALE_*`) | **`fddp_metrics_reader`** (SELECT only, `timeseries/0003`; since `timeseries/0005` only on `drift_metrics_reader_v`) | `BEGIN`, `fddp_auth.begin_tenant` (Task 25), `READ ONLY`, `SET LOCAL app.tenant_id` — `drift_metrics_reader_v` once it exists, else `drift_metrics` |

Every value is a bind parameter; the tenant id is interpolated into
`SET LOCAL` only after UUID validation. No index was added: on
TimescaleDB, chunk exclusion bounds the 7-day query (see ADR-0004).

### Security limitations (open, not fixed by Task 17)

Confirmed by the Task 17 security investigation; details and evidence in
[ADR-0004](../../docs/architecture/ADR-0004-query-service-minimal-dashboard.md#security-limitations-task-17-investigation),
remediation proposed in
[ADR-0005](../../docs/architecture/ADR-0005-tenant-identity-hardening-proposal.md).

- **Database credentials are not tenant-scoped.** Any session can set
  `app.tenant_id` itself, so anyone able to run SQL with this service's
  `fddp_metrics_reader` credentials can read any tenant's metrics (tested).
  The OLTP role `fddp_query` uses the same pattern (not separately tested).
  Treat both credentials as all-tenant secrets. **Task 25 (ADR-0015,
  complete 2026-12-15)** closes this for both: their transactions present
  the gateway's tenant assertion, a self-set `app.tenant_id` opens nothing,
  and the reader has no privilege on `drift_metrics` or its chunks any more
  (it reads `drift_metrics_reader_v`).
- **TimescaleDB chunks bypass RLS.** The reader can `SELECT` hypertable
  chunks in `_timescaledb_internal` directly, which returns every tenant's
  rows, and chunk statistics in `pg_stats` reveal other tenants' feature
  names; no tenant context is needed. The service itself never queries
  chunks.
- RLS here protects against bugs in the service's own queries, not
  against misuse of its database credentials.

## Configuration

| Variable | Default |
|---|---|
| `POSTGRES_HOST` / `_PORT` / `_USER` / `_PASSWORD` / `_DB` | `localhost` / `5432` / `fddp_query` / — / `fddp` |
| `TIMESCALE_HOST` / `_PORT` / `_USER` / `_PASSWORD` / `_DB` | `localhost` / `5433` / `fddp_metrics_reader` / — / `fddp_metrics` |
| `REDIS_ADDR` / `REDIS_PASSWORD` / `REDIS_DB` | `localhost:6379` / — / `0` |
| `API_KEY_CACHE_TTL` | `5m` |
| `OIDC_ISSUER_URL`, `OIDC_CLIENT_ID` | — (required) |
| `OIDC_TENANT_CLAIM` / `_ROLE_CLAIM` / `_SCOPE_CLAIM` | `tenant_id` / `role` / `scope` |
| `PORT` | `8080` |
| `QUERY_API_ENABLED` | `true`; `false` runs the export worker alone |
| `DRIFT_EXPORT_ENABLED` / `DRIFT_EXPORT_WORKER_ENABLED` | `false` / `false` |
| `DRIFT_EXPORT_BUCKET` | `fddp-exports` |
| `S3_ENDPOINT`, `S3_REGION`, `S3_ACCESS_KEY_ID`, `S3_SECRET_ACCESS_KEY`, `S3_FORCE_PATH_STYLE` | keys required when either is enabled |
| `DRIFT_EXPORT_POSTGRES_USER` / `_PASSWORD` | `fddp_drift_exporter` / — (worker) |
| `DRIFT_EXPORT_TIMESCALE_USER` / `_PASSWORD` | `fddp_metrics_exporter` / — (worker) |
| `DRIFT_EXPORT_MAX_ROWS` | `250000` |
| `DRIFT_EXPORT_LEASE` | `10m` (10s to 1h) |
| `DRIFT_EXPORT_POLL_INTERVAL` | `2s` |

Database pings and OIDC discovery are fatal at startup. Redis is not
pinged (the API-key authenticator falls back to PostgreSQL when it is
down). Passwords and DSNs never appear in logs or errors. Only failures
are logged (stage and error class; never tokens, query strings or
feature values).

Provisioning the reader role (once per environment, as the TSDB owner):

```bash
bash packages/db-schema/timeseries/migrate.sh      # applies 0003
psql ... -c "ALTER ROLE fddp_metrics_reader PASSWORD '<secret>'"
```

See `packages/db-schema/README.md`.

## Tests

```bash
cd apps/query-service
go test ./...
```

Unit tests need nothing. Integration tests skip unless their dependencies
are reachable:

| Variable | Used for |
|---|---|
| `POSTGRES_*` (as `fddp_query`) | OLTP fixtures, version check, API-key lookup |
| `TIMESCALE_*` (as `fddp_metrics_reader`) | the service's metrics reads |
| `QUERY_TEST_TSDB_OWNER_USER` / `_PASSWORD` | seeding `drift_metrics` (since Task 22 the writer login has no table privilege) |
| `TEST_REDIS_ADDR`, `REDIS_PASSWORD` | API-key tests |
| `QUERY_TEST_TSDB_OWNER_USER` / `_PASSWORD` | migration 0003 tests (scratch databases); the runner test also needs the TimescaleDB extension |

OIDC is simulated by an in-process issuer, as in the other services.
