# ADR-0024: Accounts and sign-up

**Status:** **Accepted** (owner, 2026-12-22, Task 34 T34-01); Task 34 is
**complete** (owner, 2026-12-22, T34-15). Migration `0034` is approved for
deployment (T34-14). The owner chose the ticket and decision U1 ("own
workspace") on 2026-12-21 and set the rule that everything else follows
what is already decided (EDD, ADR-0014, the RBAC policy, the handoff);
scope note `FDDP_Next\ACCOUNTS_SIGNUP_SCOPE.md` (U1–U6). Evidence: run #57
(485 rows, 0 FAIL), after r56 gave the accounts client Keycloak's
`kc-admin-api` scope.
**Date:** 2026-12-22
**Scope:** `apps/rbac-service` (new: three operations and the gateway's
sign-in lookup); the contract (`inviteUser`, `updateUserRole`,
`deleteUser`); `packages/audit` (three actions); migration `0034`; the API
Gateway (sign-in lookup, route table, Envoy routes); `apps/web-dashboard`
(sign-in reasons); `tools/local-dev-stack/keycloak` (local Keycloak, realm
script, login theme, Mailpit).
**Amends:** ADR-0012 (a new login, `fddp_rbac`), ADR-0013 (28 built
operations), ADR-0014 (the callback asks the RBAC service; Keycloak also
runs locally), ADR-0015 (assertions for `fddp_rbac`).
**Related:** EDD §9 (Owner invites teammates), §10 (self-serve onboarding),
§12 (Tenant & RBAC Service), §15.2 (`users`), §22, §23, §24; ADR-0005,
ADR-0006.

## Context

People could sign in (ADR-0014), but only with a Keycloak account an
administrator had made by hand, with the tenant and role typed in as
attributes. Nobody could sign up, `users` was never read or written, and
the contract's three user operations answered 501. The EDD wants identity
delegated to an identity broker "rather than us reinventing password
security", an Owner who invites teammates with scoped roles, and
self-serve onboarding.

## Decision

**U1 — own workspace** (owner). A person who signs up and has no
membership and no pending invite gets a new tenant, named after them, with
themselves as its owner. They can then invite teammates.

**U2 — the users table is the record; Keycloak keeps the login.** Keycloak
holds the login and the password (no password column here). `users` says
who belongs to which tenant with which role. Because every service checks
the token itself (G3) and the token's tenant and role come from admin-only
Keycloak attributes (ADR-0014 L3), the RBAC service copies the chosen
membership into those attributes, and the gateway refreshes the session's
token once when its claims differ. Keycloak's own sign-up and e-mail
verification are used.

**U3 — local Keycloak.** `tools/local-dev-stack/keycloak`: Keycloak
26.8.2 (the CI version, by digest) and Mailpit (catches the verification
e-mails) in their own compose file, so the Task 3 stack is unchanged;
`setup_realm.py` sets up the realm (sign-up on, e-mail as username,
verification on, the ADR-0014 client settings, admin-only attributes, the
accounts client); a login theme with the dashboard's look.
`make dev-keycloak-up` starts both and runs the script. The CI step runs
the same script.

**U4 — the Tenant & RBAC service** (EDD §12) serves exactly the contract's
operations, OIDC only, owner only (`user/role_management`, policy
unchanged):

| Operation | Behaviour |
|---|---|
| `POST /v1/users/invite` | `{email, role}`; a user with `status: invited` (no SSO subject); 409 when the e-mail is already a user of the tenant; no e-mail is sent; audited `user.created` |
| `PATCH /v1/users/{id}/role` | same role: 200, no change; the last owner cannot be demoted (409); audited `user.role_changed`; when the person is signed in to this tenant, Keycloak's role attribute changes in the same transaction |
| `DELETE /v1/users/{id}` | the last owner cannot be removed (409); audited `user.deleted`; when the person is signed in to this tenant, their attributes are cleared and their Keycloak sessions ended, so the gateway's next refresh ends their session |

Another tenant's or a missing user is one 404. A Keycloak failure rolls the
database change back (503). Audit payloads hold the id, role and status,
never the e-mail or the subject. There is no list operation (the EDD names
none); a Team screen is later work.

> **Amended by [ADR-0037](ADR-0037-settings-page.md) (Task 45):** `GET /v1/users`
> lists the people, and the Settings page has a Team part.

**The sign-in lookup.** `POST /internal/v1/sign-in` on the RBAC service,
for the gateway only (shared secret `INTERNAL_TOKEN` = the gateway's
`ACCOUNTS_TOKEN`; Envoy never routes `/internal`). With the ID token's
verified subject and e-mail, the definer function `rbac_sign_in` (migration
`0034`) picks, in order: the oldest pending invite for that verified e-mail
(linking it), the membership the person used last, or a new workspace
(U1). An unverified e-mail is refused; a person whose only memberships are
in suspended tenants gets no access. The gateway sends the browser back to
`/?signin=verify-email` or `/?signin=no-access` without a session, and the
dashboard's sign-in screen says why. With `ACCOUNTS_URL` unset the gateway
behaves as in Task 24.

**Migration `0034`.** The login `fddp_rbac` (fail-closed like `0024`):
`SELECT` on `tenants`; `SELECT`, `INSERT`, `DELETE` and `UPDATE (role)` on
`users`; `INSERT` on `audit_outbox`; 0026's restrictive tenant-assertion
policy on those three tables for it. `users.last_sign_in_at`, two partial
indexes, and `rbac_sign_in` (`EXECUTE` for `fddp_rbac` only). A self-check
requires exactly these rights.

**U5 — dashboard.** The sign-in screen explains the two redirects and
tells people they can create an account on the sign-in page.

**U6 — naming and evidence.** Task 34, this ADR, migration `0034`,
package r53, checklist `Task_34_Accounts.md`, check `db-0034-users`, CI
step `accounts-e2e` (Keycloak's own sign-up form, Envoy, the gateway, the
RBAC service, Postgres; the repository's realm script; no secret, JWT or
e-mail in any log).

## Consequences

- Anyone can sign up and try the product in their own workspace; owners
  invite teammates by e-mail address and manage their roles.
- A role change or removal reaches the person's session at its next token
  refresh (at most one access-token lifetime: 5 minutes by default, 60 s
  in CI).
- One login belongs to one workspace at a time: the last one used, or the
  newest invite. Switching between several workspaces is later work.
- Not included: a list of users and a Team screen, invite e-mails, a
  workspace switcher, per-tenant SSO and MFA policy (the broker's
  configuration), deleting an account at Keycloak.

### Deployment order

1. Apply `0034` as a superuser (after `0021` and `0026`); set the
   `fddp_rbac` password out of band.
2. In Keycloak: the `fddp-accounts` client (client credentials, service
   account with `view-users` and `manage-users` only, and Keycloak's
   built-in client scope `kc-admin-api` as a default scope: from Keycloak
   26.8.2 the Admin REST API accepts only tokens that carry it, an audience
   check that adds no role), sign-up and e-mail verification on
   (`setup_realm.py` shows the settings).
3. Deploy the RBAC service (`KEYCLOAK_*`, `INTERNAL_TOKEN`, its login).
4. Deploy the gateway with `ACCOUNTS_URL` and `ACCOUNTS_TOKEN` and
   `ASSERTION_LOGINS` including `rbac-service=fddp_rbac` (the default),
   and Envoy with the `rbac-service` cluster; then the dashboard.

## Alternatives considered

- **Tenant and role only in Keycloak:** no table to keep in step, but the
  EDD's `users` table would stay unused and invites (a user before any
  login exists) would need Keycloak groups or custom code there.
- **Tenant and role only in our table, looked up by every service:** no
  attribute copying, but every service's token check (G3) would change.
- **Our own password sign-up:** against the EDD (§22) and more to secure.

## Verification

Checklist `Task_34_Accounts.md` (T34-01…T34-15).
