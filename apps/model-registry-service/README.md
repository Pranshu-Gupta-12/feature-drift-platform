# apps/model-registry-service

**Status:** Implemented (Task 11) — owns model and model-version
metadata and feature schema definitions. Has no knowledge of drift
math — that is the drift-engine's responsibility (out of scope here).

**Task 22 (database hardening, migration `0024`, ADR-0012):** this service logs in as its own
database login, `fddp_registry`, with only the privileges its code uses (it no longer uses the
shared `fddp_app`, which stays only for the pinned verification kits). Since Task 25
(migration `0026`, [ADR-0015](../../docs/architecture/ADR-0015-tenant-assertions.md)) the password alone
opens no tenant's rows: the database also requires the tenant assertion that the API Gateway signs.

**Purpose (EDD §12, §15.2, §24):** the model and model-version
registry.

**Language:** Go (per EDD §26 and ADR-0001), `net/http` only — no
third-party router.

## Endpoints

| Method | Path                                    | RBAC action |
|--------|------------------------------------------|-------------|
| POST   | `/v1/models`                              | create      |
| GET    | `/v1/models`                              | read        |
| GET    | `/v1/models/{id}`                         | read        |
| POST   | `/v1/models/{id}/versions`                | create      |
| GET    | `/v1/models/{id}/versions`                | read (Task 39E; by label, 404 for an unknown model) |
| PATCH  | `/v1/models/{id}/versions/{version_id}`   | update      |
| POST   | `/v1/models/{id}/versions/{version_id}/reprocess` | update (Task 28) |
| GET    | `/v1/models/{id}/versions/{version_id}/reprocess-jobs` | read (Task 28) |
| GET    | `/v1/reprocess-jobs/{id}`                 | read (Task 28) |
| POST   | `/v1/reprocess-jobs/{id}/cancel`          | update (Task 28) |

All match `packages/schema-contracts/openapi/openapi.yaml` exactly (Task
11 did not modify that contract; Tasks 27, 28 and 39E did).

## Authentication and authorization

- Authentication is `packages/auth-middleware`'s `Middleware`, wired
  in `main.go` with an `OIDCAuthenticator` — the RBAC roles this
  service checks (`packages/rbac-policy/policy.yaml`'s 5 roles) are
  only ever populated on an OIDC-authenticated `Principal`; an
  API-key-authenticated `Principal` carries no `Role` and is denied by
  every RBAC check as a result (see `rbac.go`).
- `Principal.TenantID` is the **only** source of tenant scope. No
  handler reads a tenant id from a request body, path, or query
  parameter.
- Authorization is `packages/rbac-policy`'s new minimal evaluator
  (`policy.go`, added by this task — see that package's own README for
  why it didn't exist before Task 11), checked against the single
  `model/model_version` resource `policy.yaml` already defines.

## Tenant isolation

Every repository method (`repository_pgx.go`) runs inside a
PostgreSQL transaction that issues `SET LOCAL app.tenant_id = '<uuid>'`
before any query — scoped to that transaction only, so it can never
leak onto a later transaction on a pooled connection. This service
connects as the restricted `fddp_registry` role
(`packages/db-schema/migrations/0013_enable_rls.sql`), so the
database's own row-level security policies are what actually enforce
isolation; this service does not additionally filter by tenant in
application code, by design (defense in depth would just be two
places that could disagree).

## r7 hardening

- **Schema shape.** `feature_schema` (required) and `prediction_schema`
  (optional) must map each non-empty field name to one of `number`,
  `string`, `boolean`, `number-array` — the format the ingestion service
  (Task 12) and the alert-rule service (Task 18) read. Any other shape is a
  `400`; before r7 it was stored and then every prediction for that
  version was refused. `{}` is still accepted (no features declared). The
  OpenAPI contract is unchanged (`type: object`).
- **Request size.** Every JSON body is read through a 1 MiB limit; a larger
  body is a `400`.
- **Server.** Explicit read/write/idle timeouts and graceful shutdown on
  SIGINT/SIGTERM (15 s), like the other services.
- **Tenant status.** Requests from a tenant that is missing or not
  `active` (`tenants.status`, Task 6) are refused with `401`
  (`authmiddleware.RequireActiveTenant`, status cached for 30 s).
- **Database URL.** Built with `net/url`, so passwords with URL-special
  characters work.
- **Credential-like text** in a name, description or schema is refused
  with `400` (it used to be a `500`); see "Audit" below.

## Running locally

```sh
POSTGRES_HOST=localhost POSTGRES_USER=fddp_registry POSTGRES_PASSWORD=<...> POSTGRES_DB=fddp \
OIDC_ISSUER_URL=<...> OIDC_CLIENT_ID=<...> \
go run .
```

## Testing

- `handlers_test.go` — unit tests against a fake `Repository` and fake
  `authorizer`: all 5 endpoints, validation, authentication, all 5
  RBAC roles, viewer read-only, billing_admin denial, not-found cases,
  status updates.
- `integration_test.go` — tests against a **real** PostgreSQL instance
  with migrations applied through `0015` and RLS enabled: cross-tenant
  isolation, tenant spoofing via the full HTTP stack, and that
  `app.tenant_id` is genuinely transaction-local (does not leak across
  transactions on the same pooled connection). These tests skip
  automatically if no database is reachable via the `POSTGRES_*`
  environment variables.

## Audit (ADR-0006)

Events: `model.created` (after = the created model), `model_version.created` (after = the created version), `model_version.status_updated` (before/after = `{"status": …}`) and (Task 27) `model_version.performance_spec_updated` (before/after = `{"performance_spec": … or null}`); (Task 28) `reprocess_job.created` (after = the job as requested) and `reprocess_job.cancelled` (before/after = `{"status": …}`).

## Reprocess jobs (Task 28, ADR-0018; complete, owner 2026-12-19)

`POST …/reprocess` takes `baseline_id` (a baseline of this version whose
statistics are ready; else 404 / 409; a rolling baseline is 409 too, Task 39B), `from` and `to` (UTC days, inclusive,
not in the future, at most `REPROCESS_MAX_DAYS` = 92 days, not older than the
tenant's raw-archive retention) and an optional `detector_version` (only the
drift engine's, `0.1.0`), and answers 202 with a `pending` job (table
`reprocess_jobs`, migration `0029`); a tenant may have at most
`REPROCESS_MAX_WAITING` = 3 waiting jobs (a 4th is 429; creations of one
tenant are serialized in the database). Nothing is computed here: the batch
worker's backfill pool picks pending jobs up. `GET …/reprocess-jobs` lists a
version's jobs newest first (`limit` ≤ 100, opaque `cursor`); `POST
/v1/reprocess-jobs/{id}/cancel` cancels a pending job at once and asks a
running one to stop after its current day (a finished job is 409).

## Model repairs (Task 43, ADR-0035)

| Operation | What |
|---|---|
| `GET`, `PATCH /v1/training-setting` | whether the workspace allows training on its stored data; off by default; owner and admin change it |
| `POST …/versions/{version_id}/repairs` | asks for a repair: `from`, `to` (UTC days, at most `REPAIR_MAX_DAYS` = 92), `target` (needed when the version has several), optional `costs`; 202 with a `pending` repair; 409 when training is off or the version has no `performance_spec`; 429 when `REPAIR_MAX_WAITING` = 3 are waiting |
| `GET …/repairs`, `GET /v1/repairs/{id}` | a version's repairs, newest first; one with its result |
| `POST /v1/repairs/{id}/approve` | `candidate` (`quick_fix` or `new_model`, only one that is better) and `version_label`: adds the next version, once |
| `POST /v1/repairs/{id}/reject` | closes it; the file is deleted |
| `GET /v1/repairs/{id}/model` | the approved new model's ONNX file; 410 after 30 days |

Nothing is trained here: the repair worker of `workers/batch-worker` does that.
Audit events: `repair.created`, `repair.approved`, `repair.rejected` and
`training_setting.updated`. Tables and rights: migration `0042`.

## performance_spec (Task 27, ADR-0017; complete, owner 2026-12-19)

A model version may carry an optional `performance_spec` (`targets`: `label`, `task` `binary` or
`multiclass`, `score`, `positive`, `threshold`), set at creation or by `PATCH` (a PATCH changes
either `status` or `performance_spec`, never both; `null` removes the spec). It is validated
against the version's `prediction_schema` (binary: a boolean or string label, `positive` of its
type, defaulting to `true` for a boolean label; a number `score`; `threshold` 0–1, default 0.5;
multiclass: a string label; unique labels, 1–16 targets) and stored normalized
(`model_versions.performance_spec`, migration `0028`). The nightly batch worker computes concept
drift only for versions with a spec. Task 39B (ADR-0030): `task` may also be `regression`: a number
label compared with its predicted value; it takes only `label` and `task`.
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

## Explicitly out of scope for this task

No Redis, no Kafka, no ingestion, no drift/alerting/billing/dashboard,
no API Gateway. Task 11 added no database migration (history was at
`0015`). Later migrations run up to `0023`; of those, only `0021` (r7)
changes this service's tables: `UNIQUE (tenant_id, id)` on `models` and
`model_versions`, and a tenant-consistent foreign key from
`model_versions` to `models`.
