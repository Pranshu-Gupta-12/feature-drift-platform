# packages/rbac-policy

**Status:** Canonical policy definition implemented (Phase 0, Task 7).
A minimal Go runtime evaluator (`policy.go`) was added in Task 11 for
this package's first real consumer, `apps/model-registry-service` —
see "What Task 11 added" below. The full centralized `apps/rbac-service`
and a general-purpose client SDK are still not built — see "What's
deferred."

**Purpose (EDD §23, §25):** This package now contains the **canonical,
static RBAC policy definition** — `policy.yaml` — transcribed exactly
from EDD §23's role → resource-type → action diagram. It is the single
source of truth for "what is Owner/Admin/ML Engineer/Viewer/Billing
Admin allowed to do to which resource," so no service ever needs to
re-implement `if role == 'admin'`-style checks independently (the
inconsistency risk EDD §23 explicitly calls out).

Separately, this package is *also* planned (not yet built) to hold a
**Go client library** that services will use to call the centralized
RBAC service's (`apps/rbac-service`) policy-evaluation endpoint at
runtime. That client SDK, and `apps/rbac-service` itself, are future
work — see "What's deferred" below.

## What's here

- **`policy.yaml`** — the 5 roles × 10 resource types × granted actions
  matrix: the six resource types exactly as EDD §23 draws them, plus
  `notification_channel` (Task 20), `tenant` (Task 35), `audit_log`
  (Task 36) and `training_setting` (Task 43) — see "Recorded deviation" below. Any `(role, resource)` pair not
  listed is an implicit **deny** — there is no wildcard, and roles do
  **not** inherit from one another (Owner's grants are listed in full,
  independently, not as "Admin plus more").
- **`validate_policy.py`** — validates `policy.yaml`: correct parsing,
  exactly the right roles/resources present, the full grant matrix
  matches EDD §23 plus the Task 20 resource (35 cells, including default-deny on every unlisted cell), and
  `policy.yaml`'s role list stays consistent with the `users.role`
  `CHECK` constraint added in `packages/db-schema/migrations/0003_create_users.sql`
  (read from that file directly, not hand-copied, so this breaks loudly
  if the two ever diverge).
- **`policy.go`** (Task 11) — a minimal Go package, `rbacpolicy`,
  that embeds `policy.yaml` at build time (`go:embed`) and exposes
  `Authorize(role, resource, action) bool`. It is intentionally thin:
  it loads and queries `policy.yaml`, it does not hand-duplicate the
  grant matrix, and it implements nothing beyond what
  `apps/model-registry-service` needs. `policy_test.go` tests this
  evaluator against the 5 roles and the `model/model_version` resource.

## Tenant scoping

Every grant in `policy.yaml` is implicitly scoped to the principal's own
tenant — there is no cross-tenant grant anywhere in this file, and
nothing here expresses per-tenant variation because EDD §23 doesn't
describe any (all tenants get the same 5 roles with the same
permissions). This file does **not** implement the mechanism that
determines "the principal's own tenant" — that requires a trusted,
authenticated request context, which does not exist yet (authentication
is Task 8+). A future authenticated service layer is expected to resolve
`(principal, tenant_id)` from a verified credential and pass both into
whatever eventually evaluates this policy.

## RBAC and RLS are independent enforcement layers — do not conflate them

EDD §23 explicitly calls this "defense in depth": **RBAC** (this
package) is an **application-layer** concern — it decides whether a
given role may perform a given action on a given resource *type*.
**Row-Level Security** (`packages/db-schema`, Task 5) is a **database-layer**
concern — it decides which specific *rows* a given tenant's connection
can see or write, regardless of role. Neither replaces the other:

- RBAC has no concept of "which tenant" beyond what's handed to it — it
  answers "can an Admin update an Alert Rule," not "can this Admin
  update *this* Alert Rule." Tenant isolation for that comes from RLS.
- RLS has no concept of role — a `viewer`-role user's database
  connection (once authenticated) sees exactly the same rows a
  `billing_admin`-role user's connection would for that tenant; RLS
  filters by `tenant_id`, not by what the connecting principal is
  allowed to do once inside that tenant.

A real request needs **both** layers to be correctly enforced to be
safe: RBAC decides *what kind of thing* is allowed, RLS decides
*whose data* is being touched.

## What's deferred (not part of Task 7)

- **`apps/rbac-service`** — the actual running service that will load
  `policy.yaml` and expose `authorize(principal, action, resource)` at
  runtime. Not built here — see that package's own README.
- **A Go (or any language) client SDK** in this package for calling that
  service. Not built here.
- **A general-purpose Go (or any language) client SDK** in this
  package for calling that service. Not built here — `policy.go`
  (Task 11) is a local, embed-based evaluator for a direct in-process
  consumer (`apps/model-registry-service`), not an SDK for calling a
  remote `apps/rbac-service` over the network.
- Authentication, JWT/session handling, OAuth/OIDC, API-key auth, user
  invitation workflows — all separate concerns, all later tasks.

## Validating locally

```bash
pip install pyyaml   # not checked in as a dependency manifest — same
                      # ad hoc pattern Task 4 used for openapi-spec-validator
python3 packages/rbac-policy/validate_policy.py

cd packages/rbac-policy && go test ./...
```

**Planned language (for a future networked client SDK calling
`apps/rbac-service`): Go.** (`policy.go`'s in-process evaluator, added
in Task 11, is already Go — see "What's here" above.)

## Recorded deviation: `notification_channel` (Task 20, ADR-0009 OD-4)

EDD §23 draws six resource types. Task 20 adds a seventh,
`notification_channel`, because channels are outbound destinations for a
tenant's alert data (a webhook URL or an email address receives every
alert of the tenant — tenant-wide routing, ADR-0009 OD-5):

| Role | `notification_channel` |
|---|---|
| owner | create, read, update, delete |
| admin | create, read, update, delete |
| ml_engineer, viewer, billing_admin | none (implicit deny) |

`apps/notification-service` maps `POST /v1/notification-channels` →
`create`, `POST /v1/notification-channels/{id}/verify` → `update` and
`DELETE /v1/notification-channels/{id}` → `delete`; `read` is granted for
completeness but no read endpoint exists yet. Grants on the six existing
resources are unchanged (`TestAuthorize_ExistingGrantsUnchangedByTask20`).
The deviation is recorded in
[ADR-0009](../../docs/architecture/ADR-0009-notification-service.md)
(Accepted 2026-12-10).

## Recorded deviation: `tenant` (Task 35, ADR-0025)

Workspace settings (`GET` / `PATCH /v1/tenant`: the name and the retention
policy, EDD §24) have no node in EDD §23. Only the Owner has "CRUD all"
there, so only the Owner gets them; the Tenant & RBAC service maps
`GET /v1/tenant` → `read` and `PATCH /v1/tenant` → `update`:

| Role | `tenant` |
|---|---|
| owner | read, update |
| admin, ml_engineer, viewer, billing_admin | none (implicit deny) |

No create or delete (tenants are made at sign-up, Task 34). Grants on the
other seven resources are unchanged; see
[ADR-0025](../../docs/architecture/ADR-0025-tenant-settings-and-api-keys.md).

## Recorded deviation: `audit_log` (Task 36, ADR-0026)

The audit log (`GET /v1/audit-log`, the export `POST /v1/export/audit-log`
and its status and download) has no node in EDD §23. Only the Owner has
"CRUD all" there, so only the Owner gets it; the audit service maps the
list, the status and the download → `read` and the export request →
`create`:

| Role | `audit_log` |
|---|---|
| owner | create, read |
| admin, ml_engineer, viewer, billing_admin | none (implicit deny) |

Audit entries are never changed or deleted (append-only, ADR-0006). See
[ADR-0026](../../docs/architecture/ADR-0026-audit-log-api.md).

## Recorded deviation: `training_setting` (Task 43, ADR-0035)

Whether the workspace lets FDDP train a model on its stored data (`GET` /
`PATCH /v1/training-setting`) has no node in EDD §23. Owners and admins decide;
whoever may start or see a repair may read it:

| Role | `training_setting` |
|---|---|
| owner, admin | read, update |
| ml_engineer, viewer | read |
| billing_admin | none (implicit deny) |

Repairs themselves use `model/model_version` (read, and update to start, decide
and download). Grants on the other nine resources are unchanged; see
[ADR-0035](../../docs/architecture/ADR-0035-model-repair.md).
