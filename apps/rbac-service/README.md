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
| `POST /v1/users/invite` | owner (OIDC) | `{email, role}` → 201 `User` with `status: invited`; 409 if the e-mail is already a user of the tenant; no e-mail is sent: the person signs up with that address |
| `PATCH /v1/users/{id}/role` | owner (OIDC) | `{role}` → 200 `User`; the same role changes nothing; the last owner cannot be demoted (409) |
| `DELETE /v1/users/{id}` | owner (OIDC) | 204; the last owner cannot be removed (409); the person's Keycloak sessions end when they are signed in to this tenant |
| `POST /internal/v1/sign-in` | the gateway (shared secret) | `{subject, email, email_verified, name}` → `{user_id, tenant_id, role, created}`: a pending invite for the verified e-mail, else the membership used last, else a new workspace with the person as owner; 403 `email_not_verified` / `no_access` |

Another tenant's or a missing user is one 404. Every change is audited
(`user.created`, `user.role_changed`, `user.deleted`; id, role and status,
never the e-mail) in the same transaction. A Keycloak failure rolls the
change back (503). Envoy routes only `/v1/users…` here; `/internal` is
never public.

## Configuration

| Variable | Meaning |
|---|---|
| `PORT` | default `8080` |
| `POSTGRES_HOST`, `_PORT`, `_DB`, `_USER`, `_PASSWORD` | the database; `POSTGRES_USER` defaults to `fddp_rbac` (migration `0034`) |
| `OIDC_ISSUER_URL`, `OIDC_CLIENT_ID` (+ `OIDC_*_CLAIM`) | the token check, as every service |
| `KEYCLOAK_URL`, `KEYCLOAK_REALM`, `KEYCLOAK_CLIENT_ID`, `KEYCLOAK_CLIENT_SECRET` | the accounts client (client credentials; its service account may only view and manage users; from Keycloak 26.8.2 it needs the built-in client scope `kc-admin-api` as a default scope, or the Admin REST API answers 401) |
| `INTERNAL_TOKEN` | at least 32 characters; the gateway's `ACCOUNTS_TOKEN` |

## Tests

`go test ./...`: `TestR34_*` (handlers, the shared secret, the Keycloak
client against a fake Keycloak) run anywhere; `TestIntegration_R34_*` run
against the real database as `fddp_rbac` (skipped without one). The
gateway's `TestAccountsE2E_*` runs the whole life cycle with a real
Keycloak in the `accounts-e2e` CI step.

## Not here yet

A list of a tenant's users (no operation in the EDD), invite e-mails,
switching between several workspaces, tenant settings and API keys (the
other contract-only operations), a central `authorize` endpoint.
