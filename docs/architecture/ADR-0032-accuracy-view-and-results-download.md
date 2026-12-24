# ADR-0032: Accuracy view and results download on the dashboard

**Status:** **Accepted** (owner, 2026-12-24, Task 39D T39D-01); Task 39D is
**complete** (owner, 2026-12-24, T39D-11). Evidence: run #69 (594 rows, 0 FAIL).
The owner asked for the charts, chose "Up to 90 days" (K1) and approved this
plan on 2026-12-24; its points follow the EDD and earlier decisions; scope
note `FDDP_Next\ACCURACY_CHARTS_SCOPE.md`.
**Date:** 2026-12-24
**Scope:** `apps/web-dashboard`, `apps/query-service` (the `window`
parameter) and the contract. No migration and no new operation.
**Amends:** ADR-0004 (`window` goes up to 90 days for daily results; the
dashboard's views and operations).
**Related:** ADR-0017 and ADR-0030 (the metrics shown), ADR-0031 (the export
operations used).

## Context

The metrics computed from true outcomes had an API and alerts, but no screen,
and the CSV export had no button. The drift endpoint returned at most 7 days:
seven points of a metric that exists once a day.

## Decision

**L1 — the window:** `window` also accepts `8d` to `90d`, with
`resolution=1d` only; with a finer resolution it is a 400 on `window`. The
limit of 10,000 points per answer is unchanged.

**L2 — the Accuracy view**, a tab after Drift: 7, 30 (default) or 90 days, one
chart per label and metric. The user says whether the model predicts a
category or a number: no operation returns it, and one request takes at most
eight metrics.

**L3 — the change signal:** a checkbox shows the `cusum_` statistics instead,
with a line at 5, the level at which a change counts (ADR-0017, C5).

**L4 — words:** each metric has a plain name and one line saying which
direction is worse; its own name stays visible, because alert rules use it.
An empty answer says what is needed: labels for at least 30 predictions a
day, and the nightly run.

**L5 — Download results**, on the Drift and Accuracy views: days (UTC, at most
366) and one row per day or per hour. The page asks every 3 seconds while a
file is being prepared, its view is shown and the page is visible. The job is
kept in memory only: a reload forgets it, and the file expires as usual.

**L6 — guards:** the dashboard calls exactly eleven generated operations; still
no storage, no hand-written HTTP, no inline style and no new dependency.

**L7 — tests:** unit and component tests, a database test of the 90 days, and
`TestLoginE2E_AccuracyScreenAPI` in `login-e2e`: the same requests through the
real gateway with a browser session.

**L8 — records:** checklist `Task_39D_Accuracy_charts.md`.

## Consequences

- The dashboard needs the query service of this version: an older one answers
  400 to 30 and 90 days. Without `DRIFT_EXPORT_ENABLED` the download part says
  that downloads are not switched on.
- Not included: comparing versions, alert limits on the charts, a list of past
  downloads, feature filters on the download, a test in a real browser in CI.

## Deployment order

1. Deploy the query service.
2. Deploy the dashboard.
