# ADR-0037: Settings page (API keys and team)

**Status:** **Accepted** (owner, 2026-12-25, T45-01); Task 45 is **complete**
(owner, 2026-12-25, T45-10). Evidence: run #75 (660 rows, 0 FAIL). The owner approved the list of functions and the build on
2026-12-25 ("Yes, build it"); scope note `FDDP_Next\SETTINGS_PAGE_SCOPE.md`
(S1–S7).
**Date:** 2026-12-25
**Scope:** `apps/web-dashboard`, `apps/rbac-service` (two read operations),
`apps/api-gateway` (their routes) and the contract with the generated client. No
migration, permission, service, worker or topic is added.
**Amends:** ADR-0004 (the dashboard's operations), ADR-0013 (56 built operations),
ADR-0024 (the RBAC service lists the people), ADR-0025 (it lists the keys, and there
is a screen for them).
**Related:** ADR-0014 (sign-in), EDD §9, §22, §23.

## Context

API keys and invitations worked, but only through the API. A company could not get
a key on the dashboard, so it could upload files but not send live data, and an
owner could not add a colleague. The page also could not show the keys and people
there are: no operation listed them.

## Decision

**P1 — one view, Settings,** with two parts for the whole workspace: **API keys**
and **Team**. The model and version are not chosen there.

**P2 — listing keys:** `GET /v1/api-keys`, read on `api_key` (owner, admin, ML
engineer). It returns the id, the scopes, when the key was made, its status
(`active`, `rotating` until the end of its window, `revoked`) and when it stops or
stopped. It never returns a key or its hash.

**P3 — listing people:** `GET /v1/users`, read on `user/role_management` (owner). It
returns the same `User` as the three existing operations.

Both lists are newest first, 20 per page and at most 100, with an opaque cursor, and
never hold another workspace's rows (Row-Level Security). Reading them is not
audited, as for the other lists.

**P4 — a key is shown once.** The page keeps it in memory only, until **Done** or
until the page is closed or loaded again; it is never stored. The example request
next to it names the version chosen on the other pages and says `YOUR_API_KEY`, so
that a copied example holds no key.

**P5 — replace** is the existing rotation (the old key works 24 more hours), and
**revoke** the existing deletion. The gateway keeps a key it has seen for up to 5
minutes, so the page says that a revoked key stops within 5 minutes.

**P6 — an invitation sends no e-mail** (ADR-0024). The page says so, and that a
person uses one workspace at a time and moves to this one at the next sign-in.

**P7 — roles as before:** the owner manages both parts, an admin the keys only; an
ML engineer sees the keys only; a viewer and a billing admin have no Settings view.
The page hides what the service would refuse; the service decides.

## Limits

- Keys have no name and no last use: neither is stored.
- Not on the page: invitation e-mails, switching workspaces, the workspace's name
  and retention.

## Deployment

The RBAC service, then the gateway and Envoy (one route pattern changes), then the
dashboard.

## Verification

Checklist `Task_45_Settings_page.md`: both operations on a real database, the page's
tests, and in the demo the whole way through the real gateway and sign-in: a key
sends data, is replaced and revoked; an invited person joins, gets another role and
is removed.
