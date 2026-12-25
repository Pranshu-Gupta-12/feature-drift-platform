# apps/rbac-service

**Status:** Implemented for accounts (Task 34,
[ADR-0024](../../docs/architecture/ADR-0024-accounts-and-sign-up.md)).
The tenant's users and their roles. Authorization itself still runs in
each service and the gateway from the embedded policy
(`packages/rbac-policy/policy.yaml`); a central `authorize` call (EDD §23)
is not built.

**Purpose (EDD §12, §23):** the Tenant & RBAC Service. Keycloak keeps the
login and the password; this service keeps who belongs to which tenant with
which role (the `users` table, no password column), and copies the tenant
and role into the person's Keycloak attributes, so the tokens every service
checks carry them.

## Operations

| Operation | Who | What |
|---|---|---|
| `GET /v1/users?limit=&cursor=` | owner (OIDC) | Task 45 ([ADR-0037](../../docs/architecture/ADR-0037-settings-page.md)): 200 `{users, next_cursor}`, newest first, 20 per page (at most 100); 400 |
| `POST /v1/users/invite` | owner (OIDC) | `{email, role}` → 201 `User` with `status: invited`; 409 if the e-mail is already a user of the tenant; no e-mail is sent: the person signs up with that address |
| `PATCH /v1/users/{id}/role` | owner (OIDC) | `{role}` → 200 `User`; the same role changes nothing; the last owner cannot be demoted (409) |
| `DELETE /v1/users/{id}` | owner (OIDC) | 204; the last owner cannot be removed (409); the person's Keycloak sessions end when they are signed in to this tenant |
| `GET /v1/tenant`, `PATCH /v1/tenant` | owner (OIDC) | Task 35: the workspace's settings; `name` (1–200 characters) and/or `retention_policy` (`{}` or `{"version": 1, "raw_archive_days": 1–36500}`); tier, region and status are not changeable; audited `tenant.updated` |
| `GET /v1/api-keys?limit=&cursor=` | owner, admin, ML engineer (OIDC) | Task 45: 200 `{api_keys, next_cursor}`, as above: id, scopes, `created_at`, `status` (`active`, `rotating`, `revoked`) and `revoked_at`; never a key or its hash |
| `POST /v1/api-keys` | owner, admin (OIDC) | Task 35: `{scopes}` (`ingest` and/or `query:read`) → 201 with the key, once; stored only as its SHA-256; audited `api_key.created` |
| `POST /v1/api-keys/{id}/rotate` | owner, admin (OIDC) | Task 35: a new key with the same scopes; the old key works until `revokes_previous_at` (the rotation window, 24 hours by default); 409 for a revoked or rotating key; audited `api_key.created` and `api_key.rotated` |
| `DELETE /v1/api-keys/{id}` | owner, admin (OIDC) | Task 35: the key stops now (also inside a window); again: 204; audited `api_key.revoked` |
| `POST /internal/v1/sign-in` | the gateway (shared secret) | `{subject, email, email_verified, name}` → `{user_id, tenant_id, role, created}`: a pending invite for the verified e-mail, else the membership used last, else a new workspace with the person as owner; 403 `email_not_verified` / `no_access` |

Another tenant's or a missing user is one 404. Every change is audited
(`user.created`, `user.role_changed`, `user.deleted`; id, role and status,
never the e-mail) in the same transaction. A Keycloak failure rolls the
change back (503). Envoy routes only `/v1/users…` here; `/internal` is
never public.

## The operator's commands (Task 40)

Whoever runs the platform manages workspaces on the server
([ADR-0039](../../docs/architecture/ADR-0039-workspace-commands.md)); there is no
web address for it:

| Command | What |
|---|---|
| `rbac-service workspace check [workspace ID]` | status, people who have joined, predictions of this month (UTC; counted by the billing service's meter) and name; without an ID, of every workspace |
| `rbac-service workspace suspend <workspace ID>` | its people and API keys are refused within about 30 seconds; its data is kept; audited `tenant.suspended` |
| `rbac-service workspace resume <workspace ID>` | allowed again within about 30 seconds; audited `tenant.resumed` |

They need only the `POSTGRES_*` variables below, with the login that runs the
migrations; the service's own login is refused. A status that is already set
changes nothing. The command ends with 1 when it could not do what was asked.

## Configuration

| Variable | Meaning |
|---|---|
| `PORT` | default `8080` |
| `POSTGRES_HOST`, `_PORT`, `_DB`, `_USER`, `_PASSWORD` | the database; `POSTGRES_USER` defaults to `fddp_rbac` (migration `0034`) |
| `OIDC_ISSUER_URL`, `OIDC_CLIENT_ID` (+ `OIDC_*_CLAIM`) | the token check, as every service |
| `KEYCLOAK_URL`, `KEYCLOAK_REALM`, `KEYCLOAK_CLIENT_ID`, `KEYCLOAK_CLIENT_SECRET` | the accounts client (client credentials; its service account may only view and manage users; from Keycloak 26.8.2 it needs the built-in client scope `kc-admin-api` as a default scope, or the Admin REST API answers 401) |
| `INTERNAL_TOKEN` | at least 32 characters; the gateway's `ACCOUNTS_TOKEN` |
| `API_KEY_ROTATION_WINDOW` | how long a rotated key keeps working (Task 35, ADR-0025); default `24h`, from `1m` to `168h` |

## Tests

`go test ./...`: `TestR34_*`, `TestR35_*`, `TestR40_*` and `TestR45_*` (handlers, the shared
secret, the Keycloak client against a fake Keycloak, settings, keys, lists and the
commands' arguments) run anywhere; `TestIntegration_R34_*`, `_R35_*`, `_R40_*` and `_R45_*` run
against the real database as `fddp_rbac` (`_R40_*` also as the owner; skipped without one). The
gateway's `TestAccountsE2E_*` runs the whole life cycle with a real
Keycloak in the `accounts-e2e` CI step.

## Not here yet

Key names and expiry reminders, invite e-mails, switching between several
workspaces, changing a tenant's tier or region, a central `authorize`
endpoint.
