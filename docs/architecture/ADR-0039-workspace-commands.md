# ADR-0039: Workspace commands for the operator

**Status:** **Accepted** (owner, 2026-12-25, T40-01); Task 40 is **complete**
(owner, 2026-12-25, T40-10). Evidence: run #79 (682 rows, 0 FAIL). The owner approved the list of changes and the
build on 2026-12-25 ("Yes, build it"), including commands on the server in place of web
addresses; scope note `FDDP_Next\CLEANUP_SCOPE.md` (C1–C8).
**Date:** 2026-12-25
**Scope:** `apps/rbac-service` (the commands), `packages/audit` (two actions),
`packages/schema-contracts` and `apps/api-gateway` (two operations removed), the
demo's compose file. No migration, service login, permission, worker or page changes.
**Amends:** EDD §23 and §24 (the internal Platform operations; the EDD file is
unchanged), ADR-0006 (audit actions), ADR-0013 (the gateway's route table).
**Related:** ADR-0012 (one login per service), ADR-0024 and ADR-0025 (accounts and
workspace settings).

## Context

EDD §24 lists `GET /internal/tenants/{id}/health` and
`POST /internal/tenants/{id}/suspend` for a platform "superadmin". They were in the
contract and answered 501. Every service, the API-key lookup and sign-in already
refuse a suspended workspace, but nothing could suspend one except SQL typed by hand,
which leaves no trace in the activity log.

## Decision

**W1 — commands on the server, not web operations.** `rbac-service workspace check`,
`suspend` and `resume`. On the web they would need a sign-in that reaches every
workspace; there is none today, and a stolen one would open them all. Whoever can run
the command already holds the database, so it adds no new way in.

**W2 — part of the accounts service's program,** which owns workspaces, so no new
program has to be built or shipped. The running service offers none of it.

**W3 — the login that runs the migrations.** `fddp_rbac` may change a workspace's name
and retention only, and stays that way. A login that row-level security limits is
refused with a message instead of seeing no workspace.

**W4 — resume** is not in the EDD. Without it a suspended workspace could only come
back through SQL.

**W5 — the activity log.** The change and its audit record (`tenant.suspended`,
`tenant.resumed`; before and after `{"status"}`) are one transaction. The actor is the
system principal `workspace-command`: the command cannot know who typed it.

**W6 — check** shows the status, the people who have joined, the predictions of the
month as the usage page counts them, and the name, for one workspace or all of them
(otherwise the operator could not find an ID). Names are printed quoted, because a
person typed them.

**W7 — the two operations leave the contract** and the gateway's table; their paths
answer 404 like any unknown one.

## Limits

- A change takes up to about 30 seconds, because the services remember a workspace's
  status that long.
- Suspending refuses people and keys. Predictions that were already accepted are still
  processed, and may still raise an alert.
- The delay of a workspace's processing (EDD §24) is not shown: nothing measures it per
  workspace. It belongs to monitoring (Task 42).

## Verification

Checklist `Task_40_Cleanup.md`: tests of the commands on the real database, the audit
actions, the gateway's route table; and in the demo a new person's workspace is
suspended and resumed while its session and its API key are tried.
