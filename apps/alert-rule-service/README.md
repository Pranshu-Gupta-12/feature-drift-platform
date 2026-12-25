# apps/alert-rule-service

**Task 22 (database hardening, migration `0024`, ADR-0012):** this service logs in as its own
database login, `fddp_alert_rules`, with only the privileges its code uses (it no longer uses the
shared `fddp_app`, which stays only for the pinned verification kits). Since Task 25
(migration `0026`, [ADR-0015](../../docs/architecture/ADR-0015-tenant-assertions.md)) the password alone
opens no tenant's rows: the database also requires the tenant assertion that the API Gateway signs.

Alert Rule Service (Task 18,
[ADR-0007](../../docs/architecture/ADR-0007-alert-rule-service.md),
Accepted). It provides CRUD for per-feature static alert thresholds
(EDD §12, §21, §24) on a model version. It does **not** evaluate rules,
raise alerts or notify anyone; that is the Alert Engine's job
(`workers/alert-engine`).

**Task 33 (alerts inbox, migration `0033`,
[ADR-0023](../../docs/architecture/ADR-0023-alerts-inbox.md); complete,
owner 2026-12-21).** This service also serves the tenant's alerts:
`GET /v1/alerts` (`alert_rule:read`; each alert with its rule's model,
version, feature and metric and the engine's evidence; newest first,
`limit`/`cursor`, filters `model_id`, `model_version_id`, `severity`,
`status`, `from`, `to`) and `PATCH /v1/alerts/{id}` (`alert_rule:update`;
body `{"status":"acknowledged"|"resolved"}`; new/escalated → acknowledged,
→ resolved with `resolved_at`; acknowledging twice is a no-op; a resolved
alert is 409; one 404 for another tenant's or a missing alert; the row is
locked as the alert engine locks it; `alert.acknowledged` /
`alert.resolved` audited in the same transaction). Its login reads `alerts`
and updates only `status` and `resolved_at` (`0033`). It still does not
evaluate rules or raise alerts.

**Task 39A (alert escalation, migration `0039`,
[ADR-0029](../../docs/architecture/ADR-0029-alert-escalation.md); complete,
owner 2026-12-23).** A rule may have `critical_threshold` and `critical_after`; the
alert engine turns its alert critical when a breach reaches either. Without
them a rule works as before.

## Endpoints

| Method | Path | RBAC action | Success |
|---|---|---|---|
| `POST` | `/v1/models/{id}/versions/{version_id}/alert-rules` | `alert_rule:create` | `201` + `AlertRule` |
| `GET` | `/v1/models/{id}/versions/{version_id}/alert-rules` | `alert_rule:read` | `200` + `AlertRule[]` |
| `PATCH` | `/v1/models/{id}/versions/{version_id}/alert-rules/{rule_id}` | `alert_rule:update` | `200` + `AlertRule` |
| `DELETE` | `/v1/models/{id}/versions/{version_id}/alert-rules/{rule_id}` | `alert_rule:delete` | `204`, no body |

`AlertRule` has exactly ten fields, always present: `id`,
`model_version_id`, `feature_name`, `metric_type`, `threshold`,
`comparison`, `suppression_window` (string or `null`),
`critical_threshold` and `critical_after` (number or `null`) and `enabled`. It
never includes `tenant_id`. The contract is in
`packages/schema-contracts/openapi/openapi.yaml`.

- **List** pages with `page` (≥ 1, default 1) and `page_size` (1–200,
  default 50), ordered bytewise by `feature_name`, `metric_type`, `id`.
  - A page whose offset `(page - 1) × page_size` would not fit a signed
    64-bit integer is rejected with `400 "page is too large"`, so the
    offset is never negative and never overflows.
  - A non-integer, out-of-range or repeated parameter is a `400`.
  - A page past the end returns `[]`.
- **Update** changes only the supplied fields (`threshold`, `comparison`,
  `suppression_window`, `critical_threshold`, `critical_after` — `null` clears
  these three — and `enabled`). The last write
  wins per field (no ETag or version column). `feature_name` and
  `metric_type` are immutable.
- **Delete** of a rule referenced by `alerts` returns `409` ("disable it
  instead"). It never cascades.
- Rules may be created on `deprecated` versions. Identical rules may
  coexist.

### Processing order

Every handler runs these steps in order:

1. Authentication (middleware).
2. RBAC → `403`, before any validation or database access.
3. Path UUIDs → `400`.
4. List only: query parameters → `400`.
5. Body (POST/PATCH only): at most 16 KiB; **valid UTF-8, checked on the
   raw bytes before JSON decoding** (`encoding/json` would otherwise
   replace invalid bytes with U+FFFD); exactly one JSON object with no
   unknown fields → `400`.
6. Static field validation → `400`.
7. A malformed (non-UUID) tenant claim → `500`, with no SQL issued.
8. One transaction as `fddp_alert_rules`, with a 10 s budget: `SET LOCAL
   app.tenant_id`, the parent-chain check (`404`), schema-dependent
   validation (`400`), the write, the audit record, and the commit.

Error bodies: `400` uses `{"errors":[{"field","message"}]}`; `403`, `404`,
`409` and `500` use `{"error":"<fixed text>"}`; `401` is the
middleware's `text/plain` `unauthorized`. Messages never echo submitted
values. The `404` body is identical for every cause within an operation
family.

## Validation

Defined once in `validation.go`:

| Field | Rule |
|---|---|
| `feature_name` | 1–256 bytes, no NUL; must be a key of the version's `feature_schema` |
| `metric_type` | `psi`, `ks`, `chi_squared` or `js_divergence`, suited to the feature type: `number` → `psi`/`ks`; `string`, `boolean` → `chi_squared`/`js_divergence`; `number-array` and any other type cannot be alerted on |
| `threshold` | finite number; `psi`, `chi_squared` ≥ 0; `ks`, `js_divergence` in [0, 1]. A number out of float64 range (e.g. `1e400`) is a `400` |
| `comparison` | `gt`, `gte`, `lt`, `lte` |
| `suppression_window` | `<n>m` with n 5–10080 and a multiple of 5, or `<n>h` with n 1–168; no leading zeros; stored verbatim; `null` or absent means none |
| `critical_threshold` | number in the metric's domain, strictly beyond `threshold`: above it for `gt`/`gte`, below it for `lt`/`lte` (also after a PATCH of either); `null` or absent means none (Task 39A) |
| `critical_after` | whole number of breaches in a row, 2–10000 (prediction days for concept-drift rules); `null` or absent means none (Task 39A) |
| `enabled` | boolean, default `true` |

The metric set mirrors what the drift engine computes (see
`packages/drift-engine/README.md` and `workers/stream-worker/README.md`).

**Concept-drift rules (Task 29, [ADR-0019](../../docs/architecture/ADR-0019-concept-drift-alerting.md); complete, owner 2026-12-19).**
`metric_type` may also be `accuracy`, `f1`, `auc`, `brier`, `ece`, `macro_f1`,
`label_count` or `cusum_<metric>`. Then `feature_name` must be a target label
of the version's `performance_spec` (else `400`), and the metric must suit the
target: binary `accuracy`, `f1`, `label_count`, and `auc`, `brier`, `ece`
only with a score; multiclass `accuracy`, `macro_f1`, `label_count`;
`cusum_<metric>` wherever the metric is allowed. Thresholds: [0, 1] for the
ratio metrics, ≥ 0 for `label_count` and `cusum_*`. `suppression_window` is
days, `1d`–`30d` (minutes or hours are `400`; PATCH is checked against the
stored metric); empty means the engine's concept default, 7 days. The
recommended concept-drift alert is `cusum_<metric> gte 5` (a change point).
Task 39B ([ADR-0030](../../docs/architecture/ADR-0030-rolling-baselines-and-regression-metrics.md)):
a regression target takes `mae`, `rmse`, `cusum_mae`, `cusum_rmse` (threshold
≥ 0), `bias` (any number) and `label_count`, and nothing else.

## Authentication and RBAC

The only credential accepted is an OIDC-issuer-signed bearer JWT,
described as an OIDC ID token in the contract. It is checked by the
unchanged `authmiddleware.OIDCAuthenticator` against the issuer's JWKS,
`iss`, `aud`, `exp` and `nbf`. The `sub`, tenant and role claims are
required. API keys are not accepted: `X-Api-Key` alone is a `401`, and
when a valid bearer is also present, the bearer alone authenticates.
Every authentication failure is the middleware's `401`. The RBAC grants in
`packages/rbac-policy/policy.yaml` are unchanged:

- owner, admin and ml_engineer have full CRUD;
- viewer can read;
- billing_admin has no access.

## Tenant isolation (application-level)

1. **Application ownership is the primary control.** Every operation
   proves the parent chain (rule → model version → model in the path) in
   its own transaction under the caller's tenant. This is what prevents
   cross-tenant parents. (Before r7 the foreign key alone would have
   accepted another tenant's version id; since r7 the database also
   rejects it, see item 5.)
2. **RLS (migration 0013)** protects against accidental query mistakes. It
   fails closed when the tenant is unset, and `WITH CHECK` keeps
   `tenant_id` correct on insert and update.
3. **`app.tenant_id`** is set only with `SET LOCAL`, after the UUID check.
   The database trusts it but does not prove it: any session can set it.
4. **The `fddp_alert_rules` credential** lets anyone who holds it run
   arbitrary SQL as any tenant. This service does not mitigate that.
5. **Tenant-consistent foreign keys** exist since r7 (migration `0021`,
   not added by this service): `alert_rules (tenant_id, model_version_id)`
   references `model_versions (tenant_id, id)`, so the database rejects a
   rule whose model version belongs to another tenant. Application
   ownership (item 1) is still checked first and remains the primary
   control.

Tenant identity comes only from the authenticated principal, never from a
body field (`tenant_id` in a body is a `400`), query parameter or header
(ignored).

## Audit (FR-11)

Every successful create, update and delete writes exactly one audit event
through [`packages/audit`](../../packages/audit/README.md), in the same
transaction as the change (ADR-0006):

- `alert_rule.created`: `after` is the full rule.
- `alert_rule.updated`: `before` and `after` hold the supplied fields.
- `alert_rule.deleted`: `before` is the rule as it was.

Each record carries the tenant, the actor (OIDC `sub`, type `oidc`) and
the rule id. Rejected or failed requests (4xx or 5xx) and lists write
none. If the audit write fails, the change is rolled back and the
response is `500 {"error":"internal error"}`. Audit records contain rule
configuration only, never tokens, headers or secrets. Payloads are built
from dedicated audit DTOs and checked against `packages/audit`'s
`alert_rule` field allowlist (AUD-02). A rule whose feature name is itself
credential-like content (for example `password=…`, possible only in a
version created before the allowlist existed) fails with 500 and is not
created. A feature named `token` is fine.
`apps/audit-service` later delivers the records to object storage, Kafka
and `audit_log_pointers`.

**Evidence.** The FR-11 claim for alert-rule changes rests on AC-36 to
AC-39, which run against a real PostgreSQL and the real audit capability
(`TestIntegration_CRUDAndAudit`, `TestIntegration_AuditAtomicity`,
`TestAPI_AuditFailureIs500`); it holds only while all four pass. The
delivery after commit is not part of those tests: it is covered by the
Platform Audit Capability's own checks (the AUD rows: relay and sink
tests in `apps/audit-service`) and by the AE-79 audit kit on real Kafka
and MinIO.

## Configuration

| Variable | Default |
|---|---|
| `POSTGRES_HOST` / `POSTGRES_PORT` / `POSTGRES_USER` / `POSTGRES_PASSWORD` / `POSTGRES_DB` | `localhost` / `5432` / `fddp_alert_rules` / — / `fddp` |
| `OIDC_ISSUER_URL`, `OIDC_CLIENT_ID` | required |
| `OIDC_TENANT_CLAIM` / `OIDC_ROLE_CLAIM` / `OIDC_SCOPE_CLAIM` | `tenant_id` / `role` / `scope` |
| `PORT` | `8080` |

Startup (database ping and OIDC discovery, 30 s) is fatal on failure.
Server timeouts: read header 10 s, read 30 s, write 30 s, idle 60 s.
SIGINT and SIGTERM shut down gracefully (15 s). Logs record failures only,
as the operation and an error class. They never contain tokens,
`Authorization` values, bodies, query strings, thresholds, feature names,
DSNs or passwords.

## Testing

```bash
go test -race ./...
```

- `validation_test.go`: validation rules, the UTF-8 check, the body
  limit and the pagination overflow guard.
- `handlers_test.go`: the production HTTP stack (real
  `OIDCAuthenticator` against an in-process, **simulated** OIDC issuer;
  real RBAC policy) over a fake repository and a fake audit recorder, to
  count repository and audit calls.
- `integration_test.go`: real PostgreSQL as `fddp_alert_rules` and the real audit
  capability. Audit rows are read as the table owner
  (`POSTGRES_ADMIN_USER` / `POSTGRES_ADMIN_PASSWORD`). These tests skip
  when no database is reachable, so they do not run in CI.

## Limitations

- Isolation is application-level (see above).
- Deferred: dynamic thresholds (FR-6), per-model (feature-less) rules and per-rule notification routing.
- Whether the bearer token is an ID token or a JWT access token is an
  open platform item (ADR-0007, O-1).
- No health, metrics or tracing endpoints; observability is failure logs
  only.
