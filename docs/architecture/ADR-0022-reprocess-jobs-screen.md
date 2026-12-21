# ADR-0022: Reprocess jobs screen and baseline list

**Status:** **Accepted** (owner, 2026-12-21, Task 32 T32-01); Task 32 is
**complete** (owner, 2026-12-21, T32-13); the deployment order is approved
(T32-12). The owner decided the scope on 2026-12-20/21 (decisions R1–R3,
`FDDP_Next\REPROCESS_JOBS_SCREEN_SCOPE.md`; design
`FDDP_Next\REPROCESS_JOBS_SCREEN_HANDOFF.md`).
**Date:** 2026-12-21
**Scope:** `apps/web-dashboard` (a second view); the contract
(`listBaselines`); `apps/baseline-service`; the API Gateway's route table.
No migration.
**Amends:** ADR-0004 (the dashboard reaches the API through exactly six
generated operations, not one), ADR-0013 (23 built operations) and
ADR-0018 (the reprocess-job operations get a browser user interface).
**Related:** ADR-0014 (browser login), ADR-0015.

## Context

Task 28 (ADR-0018) let tenants queue reprocess jobs through the API:
recompute a model version's data-drift metrics over past days against a
chosen baseline, with the results kept apart from the live series. The
dashboard had one view (the drift query) and no way to start, watch or
cancel a job. A job needs a baseline ID, and the contract could create a
baseline or read one by ID but not list a version's baselines, so no screen
could show which baselines exist.

## Decision

**R1 — a baseline list.** New read-only operation `listBaselines`,
`GET /v1/models/{id}/versions/{version_id}/baselines`: newest first,
`limit` 1–100 (default 20), `cursor` (keyset on `created_at`, `id`, the same
encoding as the reprocess-job list). Each entry (`BaselineSummary`) has
`id`, `model_version_id`, `type`, `stats_status`, `stats_error` and
`created_at`, never `computed_stats`, which can be large. Human credentials
only (the gateway route is OIDC only, RBAC read on baselines). The baseline
service reads in its existing read-only tenant transaction (the gateway's
tenant assertion first, then row-level security); a version that is not the
tenant's, has another parent or does not exist is the same 404. Its login
already holds `SELECT` on `baselines` (0024), so there is no migration.

**R2 — results only.** "View results" switches to the drift view with the
job's `reprocess_job_id` and resolution `1d` (5m and 1h selectable), the
Window control off and a "Results of job … · Clear" chip; Clear returns to
live data. There is no side-by-side comparison with the live series.

**R3 — the view, as designed.** A tab bar switches between Drift and
Reprocess jobs (React state only: no router, no history, no storage). The
model and version IDs are shared. Load jobs reads the first 20 jobs and the
first 100 baselines; the start form offers only baselines whose statistics
are ready, two UTC days (yesterday by default) and enforces first ≤ last ≤
today and at most 92 days. The jobs table shows each state as text first
(pending, running with progress, cancelling, completed, failed with the
reason and day, cancelled, results deleted), Cancel with an inline
confirmation, View results, Load more; it refreshes the first page every
10 s while a job is pending or running, the tab is shown and the page is
visible, without overlapping polls, and announces changes in a polite live
region. Viewers see the jobs but no start form and no Cancel; the registry
enforces RBAC either way. Under 560 px the table becomes stacked cards
(stylesheet only: the gateway's CSP allows no inline styles).

**Source guards.** The dashboard still sends no hand-written API request:
`src/api/client.ts` imports exactly `getDriftTimeSeries`,
`triggerReprocess`, `listReprocessJobs`, `getReprocessJob`,
`cancelReprocessJob` and `listBaselines` from the generated SDK, once, and
no other file imports it; no API URL literal, storage, history, HTML
injection or inline style anywhere.

## Consequences

- The gateway routes 23 built operations (17 contract-only unchanged); the
  decision matrix covers 23 × 13 principals.
- The browser-login end-to-end suite starts the baseline service and proves
  the view's calls through Envoy with a session cookie, including the
  gateway's refusals (viewer start, cross-site start).
- **Deployment order:** the baseline service and the gateway (route table,
  Envoy configuration) first, then the dashboard. A dashboard deployed
  first shows "The baselines could not be loaded." until both are in.
- A baseline list is newest first and paged; the form reads the first 100.
  A version with more baselines than that shows only the newest 100.

## Alternatives considered

- **A typed baseline ID** (the handoff spec): smaller, but no screen showed
  baseline IDs (R1).
- **Live and job results side by side:** two queries and a combined chart;
  not asked for (R2).
- **A real-browser test (Playwright):** a new tool and a browser download in
  CI; the view is covered by Testing Library and the real-gateway path by
  the login suite (R3).

## Verification

Task 32 checklist (`Task_32_Reprocess_screen.md`): the contract and the
regenerated client; the baseline service's unit tests and a real-database
tenant test; the gateway's route, Envoy and decision-matrix tests; the
dashboard's source guards and view tests; typecheck and production build;
`login-e2e` with the baseline service; every earlier suite and Task 20.

**Run #50** (r48 with the r49 harness fix, 2026-12-21; run #49 failed only
because leftover test baselines filled the chain step's single
statistics-worker pass) passed every automated Task 32 row: the contract
validated and the client regenerated identical; the baseline list passed its
unit tests and the real-database tenant test; the gateway's tests and
`gateway-e2e` covered 23 operations; the dashboard's 73 tests, source guards,
typecheck and build passed; through Keycloak and Envoy with a session
cookie an ML engineer listed baselines and started, listed and cancelled a
job, while a viewer's start and a cross-site start were refused; every
earlier suite and Task 20 passed. **Limits:** no real-browser test; the
stacked narrow layout and the row highlight are checked in the stylesheet
only; the dropdown shows a version's newest 100 baselines; local
development needs `QUERY_SERVICE_URL` pointed at a gateway for the
Reprocess view.
