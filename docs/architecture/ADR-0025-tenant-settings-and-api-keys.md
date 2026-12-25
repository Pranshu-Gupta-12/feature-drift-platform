# ADR-0025: Workspace settings and API keys

**Status:** **Accepted** (owner, 2026-12-22, Task 35 T35-01); Task 35 is
**complete** (owner, 2026-12-22, T35-15). Migration `0035` is approved for
deployment (T35-14). The owner chose the ticket on 2026-12-22, decided K1
(the rotation window: "24 hours") and kept the rule that everything else
follows what is already decided (EDD, ADR-0024, the RBAC policy); scope
note `FDDP_Next\TENANT_APIKEYS_SCOPE.md` (K1–K6). Evidence: run #59 (500
rows, 0 FAIL).
**Date:** 2026-12-22
**Scope:** `apps/rbac-service` (five operations); the contract
(`getTenant`, `updateTenant`, `createApiKey`, `rotateApiKey`,
`deleteApiKey`); `packages/auth-middleware` (a key works until its
`revoked_at`); `packages/rbac-policy` (resource `tenant`); `packages/audit`
(four actions); migration `0035`; the API Gateway's route table and Envoy
routes.
**Amends:** ADR-0012 (grant matrix: `fddp_rbac`), ADR-0013 (33 built
operations), ADR-0024 (the RBAC service also serves settings and keys).
**Related:** EDD §10 (self-serve onboarding), §15.2, §22 (API keys), §23,
§24; Task 9 (API-key authentication and cache).

## Context

Model services send predictions with API keys (EDD §22), but keys could
only be made by inserting rows by hand, and a workspace's name and
retention policy could not be changed. The contract had the five
operations; the gateway answered 501.

## Decision

**K1 — rotation window: 24 hours** (owner), configurable on the RBAC
service (`API_KEY_ROTATION_WINDOW`, 1 minute to 7 days). The EDD requires
"two active keys during rotation window" without a length.

**K2 — the Tenant & RBAC service** (EDD §12) serves all five, as
`fddp_rbac`, in the tenant transaction (assertion, then row-level
security), each change audited in the same transaction.

**K3 — who may do what.** API keys: the existing `api_key` resource,
unchanged (owner and admin create, rotate = update, revoke = delete; ML
engineer read only; viewer and billing admin nothing). Workspace settings:
a new resource `tenant`, owner read and update only — EDD §23 gives only
the Owner "CRUD all" and the policy denies everything it does not grant
(a second recorded deviation, after `notification_channel`). OIDC only:
a key never manages keys.

**K4 — behaviour.**

| Operation | Behaviour |
|---|---|
| `GET /v1/tenant` | id, name, tier, region, retention policy |
| `PATCH /v1/tenant` | `name` (1–200 characters, one line) and/or `retention_policy` (`{}` or `{"version": 1, "raw_archive_days": 1–36500}`, the 0022 format); tier, region and status are not changeable; the same values change nothing (no event); audited `tenant.updated` |
| `POST /v1/api-keys` | `scopes`: a non-empty subset of `ingest`, `query:read`; a 32-byte random key (`GenerateKey`), stored only as its SHA-256 (`HashKey`), returned once (`Cache-Control: no-store`); audited `api_key.created` |
| `POST /v1/api-keys/{id}/rotate` | a new key with the same scopes; the old key's `revoked_at` = now + the window, returned as `revokes_previous_at`; a revoked or rotating key is 409; audited `api_key.created` (with `rotated_from`) and `api_key.rotated` |
| `DELETE /v1/api-keys/{id}` | `revoked_at` = now (a key in its window too); an already revoked key: 204, nothing changes; audited `api_key.revoked` |

Another tenant's or a missing key is one 404. No audit payload holds a key,
its hash or any part of it.

**The auth middleware** treats a key as revoked only once its `revoked_at`
has passed. A cached valid result carries that time and is refused from
then on, so a rotated key stops on time even when cached. A revoked key
may still pass from the cache for up to its lifetime (5 minutes by
default; Task 9's accepted bounded staleness, EDD §22 "TTL-based
invalidation on revoke").

**Migration `0035`.** `fddp_rbac` gets `UPDATE (name, retention_policy)`
on `tenants`; `SELECT`, `INSERT` and `UPDATE (revoked_at)` on `api_keys`
(no `DELETE`: key rows stay for the audit trail); 0026's restrictive
tenant-assertion policy on `api_keys` for it. Fail-closed and self-checked.

**K5 — no dashboard screen:** the contract has no list operation.

> **Amended by [ADR-0037](ADR-0037-settings-page.md) (Task 45):** `GET /v1/api-keys`
> lists the keys, and the Settings page has an API keys part.

**K6 — naming and evidence:** Task 35, this ADR, migration `0035`, package
r58, checklist `Task_35_Tenant_API_keys.md`, check `db-0035-api-keys`, CI
step `apikeys-e2e` (window 1 minute and cache 5 s in CI).

## Consequences

- A workspace owner manages its settings; owners and admins make, rotate
  and revoke keys without touching the database.
- A rotation never breaks a running model service: the old key works for
  24 hours.
- Not included: listing keys, key names or expiry dates, reminders before
  a window ends (EDD §19 lists "API key expiry/rotation reminders" as a
  scheduled job), a dashboard screen, changing tier or region.

### Deployment order

1. The services that check API keys (the gateway, ingestion, query) with
   the new auth middleware: an older one would treat a rotated key as
   revoked at once.
2. Apply `0035` as a superuser after `0034`.
3. The RBAC service (`API_KEY_ROTATION_WINDOW` if not 24 hours) and
   Envoy with the two new routes.

## Alternatives considered

- **Expiry column instead of a future `revoked_at`:** clearer naming, but
  a new column and every key check changed; `revoked_at` already means
  "not valid from".
- **Reuse `user/role_management` for settings:** no policy change, but it
  would mix two meanings in one resource.

## Verification

Checklist `Task_35_Tenant_API_keys.md` (T35-01…T35-15).
