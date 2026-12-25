# apps/baseline-service

**Status:** Implemented (Task 14; rolling baselines since Task 39B):
baseline registration and retrieval. No statistics are computed here (see
below).

**Rolling baselines (Task 39B,
[ADR-0030](../../docs/architecture/ADR-0030-rolling-baselines-and-regression-metrics.md);
complete, owner 2026-12-24):** `{"type": "rolling", "rolling_window_config":
{"days": N}}`, N from 7 to 90, is a window of the last N complete UTC days
that moves forward after every nightly batch. The response then carries
`rolling_window_config` and, once computed, `window` (`from`, `to`,
`days_with_data`), `refreshed_at` and, after a failed refresh, `refresh_error`
(the statistics shown stay in use). A failed first computation is tried again
after the next night. The newest baseline with statistics is the one in use,
whatever its type. A rolling baseline can miss very slow drift, because it
moves along with the data.

**Task 22 (database hardening, migration `0024`, ADR-0012):** this service logs in as its own
database login, `fddp_baseline`, with only the privileges its code uses (it no longer uses the
shared `fddp_app`, which stays only for the pinned verification kits). Since Task 25
(migration `0026`, [ADR-0015](../../docs/architecture/ADR-0015-tenant-assertions.md)) the password alone
opens no tenant's rows: the database also requires the tenant assertion that the API Gateway signs.

**Purpose (EDD §12, §15.2, FR-1, FR-3):** records, per model version,
the reference ("baseline") dataset that live traffic will later be
compared against. Each model version may have one or more baselines.

**Language:** Go (EDD §26, ADR-0001), `net/http` only. Structure and
conventions mirror `apps/model-registry-service` (Task 11).

## Endpoints (EDD §24, plus Task 32's list)

| Method | Path | RBAC | Success |
|---|---|---|---|
| POST | `/v1/models/{id}/versions/{version_id}/baselines` | `baseline:create` | 201 `Baseline` |
| GET | `/v1/models/{id}/versions/{version_id}/baselines/{baseline_id}` | `baseline:read` | 200 `Baseline` |
| GET | `/v1/models/{id}/versions/{version_id}/baselines` (Task 32, `listBaselines`) | `baseline:read` | 200 `BaselineList` |

There are no update, delete or reprocess operations — none exist in the
EDD or the contract.

**`listBaselines` (Task 32,
[ADR-0022](../../docs/architecture/ADR-0022-reprocess-jobs-screen.md);
complete, owner 2026-12-21):** the version's baselines newest first, without
`computed_stats` (`BaselineSummary`: `id`, `model_version_id`, `type`,
`stats_status`, `stats_error`, `created_at`); `limit` 1–100 (default 20) and
`cursor` (keyset on `created_at`, `id`); 400 for an invalid limit or cursor;
404 — the same body — when the version is not the tenant's, has another
parent model or does not exist. It runs in the same read-only tenant
transaction as the single read; no migration (the login already reads
`baselines`). Human credentials only (the gateway's route). It feeds the
dashboard's Reprocess jobs view. Deployment (approved, owner 2026-12-21,
T32-12): this service and the gateway's route first, then the dashboard;
no migration.

**Request (`BaselineCreateRequest`):** `type` (required) and, for
`static`, `reference_pointer` (required), or, for `rolling`,
`rolling_window_config` (required, exactly `days`). Any other
field — including the server-managed `computed_stats`, `id`,
`model_version_id`, `tenant_id`, `created_at`, and (r8) `stats_status`,
`stats_error`, `stats_skipped` — is rejected with 400, so
a client can never supply them. The body is limited to 64 KiB and must
be exactly one JSON object.

**Response (`Baseline`):** `id`, `model_version_id`, `type`,
`reference_pointer`, and `computed_stats` **only when it is non-NULL**.
The 3.0.3 contract does not declare `computed_stats` nullable, so an
absent property — never a fake value or `null` — represents "not
computed". `tenant_id` and `created_at` are stored but are not part of
the contract and are not returned.

**r8 (migration 0022, ADR-0010):** the response also carries
`stats_status` (`pending` on creation, then `ready` or `failed`),
`stats_error` (only when failed) and `stats_skipped` (features left out of
the statistics, with the reason), each omitted when empty. The statistics
are filled asynchronously by `workers/baseline-stats-worker`.

**Errors** (Task 11 shapes: 400 → `{"errors":[{"field","message"}]}`,
otherwise `{"error":"..."}`; never SQL text, stack traces, tokens or
tenant ids):

| Status | When |
|---|---|
| 400 | malformed/oversized JSON, invalid path UUID, unknown or server-managed field, missing/invalid `type`, missing/invalid `reference_pointer`, `rolling_window_config` with `static`, `reference_pointer` with `rolling`, missing/invalid `rolling_window_config` |
| 401 | missing/invalid/expired JWT, or a JWT whose role claim is missing or not one of the 5 roles (Task 10's fail-closed rule) |
| 403 | authenticated, but the role lacks the RBAC action |
| 404 | model version or baseline not found — **one identical body** for nonexistent, another tenant's, wrong parent model, or wrong parent version |
| 500 | unexpected internal failure (generic message only) |

## Authentication and RBAC

- **OIDC only** — `packages/auth-middleware`'s `OIDCAuthenticator` +
  `Middleware`, exactly as Task 11. No login flow, sessions or refresh
  tokens. API keys are not accepted here (an `X-Api-Key` header alone is
  a 401); an API-key-shaped Principal carries no role and is denied by
  RBAC.
- **RBAC** — `packages/rbac-policy` (embedded `policy.yaml`, unchanged),
  existing resource `baseline`, checked **before any database access**:

| Role | create | read |
|---|---|---|
| owner, admin, ml_engineer | ✅ | ✅ |
| viewer | ❌ | ✅ |
| billing_admin, no role | ❌ | ❌ |

## Tenant isolation, database and RLS

- The tenant is `Principal.TenantID` (the verified JWT claim) and nothing
  else — never the path, body, query or a header.
- Each request is **one** transaction that first runs
  `SET LOCAL app.tenant_id = '<Principal.TenantID>'` (UUID-validated),
  as the restricted `fddp_baseline` role, so migration 0013's RLS policies
  are the enforcement boundary. All other values are bind parameters.
- **Create:** reads the model version under RLS, requires its
  `model_id` to equal `{id}`, then inserts `tenant_id =
  Principal.TenantID`, `type = 'static'`, the pointer, and
  `computed_stats = NULL`. Because the parent was visible under the same
  tenant context, the denormalized `baselines.tenant_id` matches its
  parent chain (the consistency migration 0013 leaves to this service);
  the RLS `WITH CHECK` clause rejects any mismatch.
- **Get:** one query requires baseline → `{version_id}` → `{id}`; both
  tables are RLS-filtered.
- No migration: the existing `baselines` table (0006) is used as is.

## `reference_pointer` (S3 URI, metadata only)

Accepted form: `s3://<bucket>/<key>`. The pointer is **stored, never
dereferenced** — the service makes no S3, MinIO or HTTP calls, never
checks that the object exists, and never uses it as a filesystem path.

Rules:

- at most 1,024 bytes, valid UTF-8, scheme exactly `s3://` (`gs://` and
  others are rejected);
- no whitespace, control characters, or invisible formatting characters
  (e.g. zero-width space, bidi overrides);
- no `?` (query), `#` (fragment), `%` (percent-encoding could hide
  traversal), `\`, or S3 "characters to avoid" (`{}^`|<>"[]`);
- bucket follows S3 naming rules (3–63 chars, lowercase letters, digits,
  `.`, `-`; no `..`; not an IPv4 address) — so no `user:pass@`
  credentials and no `:port`;
- a non-empty key with no empty segments (`//`, leading `/`) and no `.`
  or `..` segments; a single trailing `/` is allowed so a pointer can
  name a dataset prefix.

- (r7) no `tenant_id=<uuid>` key segment naming another tenant: the raw
  prediction archive (Task 13) is laid out as
  `tenant_id=<tenant>/date=<day>/...`, so such a pointer would name
  another tenant's predictions (`400`). The caller's own `tenant_id=`
  prefix is allowed; the comparison ignores case.

**Note for future readers of this pointer** (out of scope here): a
component that later dereferences it with platform credentials must
still not let a tenant's pointer reach platform-internal buckets or
another tenant's data; the `tenant_id=` rule above covers only the
archive's own layout.

**Other r7 changes:** the parent-model check compares UUIDs ignoring case
(an upper-case model id in the URL used to give `404` on create); a
tenant that is missing or not `active` gets `401`; credential-like text
refused by the audit capability is a `400` (was `500`); the database URL
is built with `net/url`.

## Audit (ADR-0006)

Event: `baseline.created` (after = the created baseline as returned).
Every successful mutation writes one audit event to `audit_outbox` through
[`packages/audit`](../../packages/audit/README.md), inside the same
tenant transaction. The record commits if and only if the mutation does.
The actor (subject and `oidc`/`api_key`) and the tenant come from the
authenticated principal in the request context. If the audit write fails,
the mutation is rolled back and the request returns
`500 {"error":"internal error"}`. Rejected requests and reads are not
recorded. `apps/audit-service` delivers the events; this service never
calls it, so its availability never affects these endpoints.

Payloads are built from dedicated audit DTOs and checked against
`packages/audit`'s field allowlist (AUD-02). A payload with credential-like
content, such as `password=…` in a description or a nested `api_key` field
in a feature schema, cannot be recorded safely, so the request fails with
500 and nothing is stored.

## Not in this service (by design)

- **No statistics computed here:** `computed_stats` is always NULL on
  creation. Since r8 `workers/baseline-stats-worker` fills it later from
  the raw archive (ADR-0010); this service never reads object storage.
- **No Kafka, no Redis, no object storage.**
- No list/delete endpoints, active-baseline selection,
  backfill/reprocess, or rate limiting.

## Configuration

| Variable | Default |
|---|---|
| `POSTGRES_HOST` / `POSTGRES_PORT` / `POSTGRES_DB` | `localhost` / `5432` / `fddp` |
| `POSTGRES_USER` / `POSTGRES_PASSWORD` | `fddp_baseline` / — (never the migration owner) |
| `OIDC_ISSUER_URL`, `OIDC_CLIENT_ID` | — (required) |
| `OIDC_TENANT_CLAIM` / `OIDC_ROLE_CLAIM` / `OIDC_SCOPE_CLAIM` | `tenant_id` / `role` / `scope` |
| `PORT` | `8080` |

Server: read-header 10s, read/write 30s, idle 60s; each repository call
bounded to 10s; graceful shutdown (15s) on SIGINT/SIGTERM; startup
(database ping + OIDC discovery) bounded to 30s and fails with a clear
error.

## Testing

```bash
cd apps/baseline-service
go test ./...                                   # unit tests; integration tests skip without PostgreSQL
POSTGRES_PASSWORD=<fddp_baseline password> go test ./...   # + integration/E2E
```

- Unit tests (`handlers_test.go`, `validation_test.go`): the full RBAC
  matrix against the **real** `policy.yaml`, authentication through the
  real `Middleware`, validation, pointer and window rules, identical 404s,
  error-message hygiene.
- Integration/E2E (`integration_test.go`): **real PostgreSQL**
  (migrations 0001–0015, `fddp_baseline`, RLS) and a **simulated in-process
  OIDC issuer** (RSA-signed JWTs, as in Task 10's tests) feeding the
  real `OIDCAuthenticator`: create→get, cross-tenant and wrong-parent
  404s, tenant spoofing, `WITH CHECK`, no-tenant-context fail-closed,
  `SET LOCAL` non-leakage, NULL `computed_stats`, JWT rejections, no
  token logging. No real identity provider is used.
