# ADR-0030: Rolling baselines and regression metrics

**Status:** **Accepted** (owner, 2026-12-24, Task 39B T39B-01); Task 39B is
**complete** (owner, 2026-12-24, T39B-15). Migrations `0040` and
`timeseries/0009` are approved for deployment (T39B-14). Evidence: run #66
(569 rows, 0 FAIL).
The owner split Task 39 into three (G1) and approved this plan on
2026-12-23; its points follow the EDD (FR-3, §19, §20) and earlier decisions;
scope note `FDDP_Next\DRIFT_GAPS_SCOPE.md`.
**Date:** 2026-12-23
**Scope:** `apps/baseline-service`, `workers/baseline-stats-worker`,
`workers/batch-worker`, `apps/model-registry-service`,
`apps/alert-rule-service`, `apps/query-service`,
`workers/notification-dispatch-worker` (e-mail text), `packages/audit`, the
contract, the dashboard's reprocess form, migrations `0040` and
`timeseries/0009`.
**Amends:** ADR-0010 (static baselines only), ADR-0016 (a last step in the
nightly batch), ADR-0017 (binary and multiclass targets only), ADR-0018
(which baselines a job takes), ADR-0019 (the metrics of a rule).
**Related:** ADR-0020 (functions only for worker logins), ADR-0029.

## Context

The contract has had `type: rolling` since Phase 1, but the service answered
501: data that changes slowly, such as with the seasons, could only be
compared with one fixed snapshot. And accuracy was measured only for models
that pick a class, not for models that predict a number.

## Decision

**H1 — a rolling baseline** is created with
`{"type": "rolling", "rolling_window_config": {"days": N}}`, N a whole number
from 7 to 90. It is required: there is no hidden default. A pointer or any
other key is refused.

**H2 — one comparison at a time.** Nothing changes in how a baseline is
chosen: the newest one with statistics, of either type. A rolling baseline
therefore replaces a static one, and a new static one replaces it again. A
refresh updates the same row and keeps `created_at`.

**H3 — the window** is the N complete UTC days before the refresh, never the
day in progress. The nightly batch computes day D first and moves the window
to end with D afterwards, so no day is compared with itself.

**H4 — the refresh.** The last step of `NightlyBatch` marks the rolling
baselines due (`rolling_baselines_due`); the baseline-stats worker, which
already reads the archive and builds statistics, computes them. The new
statistics replace the old ones in one update; until then, and after a
failure, the old ones stay in use. A failure is recorded
(`refresh_error`) and tried again after the next night. A new baseline does
not wait for the night. If marking fails, the night reports a failure and
the windows stay as they are.

**H5 — which rows.** The tenant's own archive, this model version only. Over
the cap of 1,000,000 rows every day with data gets the same share, spread
evenly over that day's rows. Days without data are left out and
`days_with_data` says how many had some. With no data at all a new baseline
fails (and is tried again the next night) and a refresh keeps the old
statistics.

**H6 — reprocess jobs take static baselines only** (409 otherwise): a rolling
one changes every night, so a job's days would not share one reference.

**H7 — regression targets.** `performance_spec` takes
`{"label": …, "task": "regression"}` with a number output as the label. Per
prediction day, from 30 labels on (as for the other tasks): `mae` (mean
absolute error), `rmse` (root mean squared error, which weighs large mistakes
more) and `bias` (mean of prediction minus truth: above 0 the model guesses
too high); `label_count` always. All in the label's own unit. Values that are
not finite numbers do not count.

**H8 — change points.** `cusum_mae` and `cusum_rmse`, upwards, as in ADR-0017.
Their smallest spread is 5% of the reference mean instead of 0.01, because an
error has no fixed scale; the statistic does not depend on the unit and is
capped at 1,000,000. `bias` has no worse direction, so it has no CUSUM.

**H9 — alerts.** Rules may use the new metrics on regression targets:
thresholds ≥ 0, any number for `bias`. Critical settings (ADR-0029), days of
suppression and the e-mail's "Label" and "Day" apply as they are. Accuracy
metrics are refused for a regression target, and the other way round.

**H10 — migrations.** `0040`: columns with CHECKs on `baselines`, one definer
function for `fddp_batch`, four for `fddp_baseline_stats`, and
`concept_enqueue` with the new names. A result is stored only for the window
that is due, so two workers cannot put an older window over a newer one.
`timeseries/0009`: the two concept functions with the new names. No login,
table grant or policy changes; older workers keep working.

**H11 — dashboard.** The reprocess form shows a rolling baseline with its
length and offers only static ones.

**H12 — tests and records:** Task 39B, checklist
`Task_39B_Rolling_baselines_and_regression.md`, database checks
`db-0040-rolling-baselines` and `ts-0009-regression`, CI step
`rolling-regression-e2e`.

## Consequences

- **A rolling baseline can miss very slow drift,** because the reference
  moves along with the data. Use a static baseline to notice it.
- Drift that lasts longer than the window becomes the new normal.
- The stream worker reads the baseline at every window, so it compares with
  the new statistics as soon as they are stored.
- Running an old day again by hand compares it with today's window, which
  may contain that day. Reprocess jobs with a static baseline are the exact
  way to look back.
- Not included: both comparisons at once, leaving out unusual days,
  percentage errors and R², a dashboard form for baselines.

## Deployment order

1. Apply `0040` (after `0031`) and `timeseries/0009` (after
   `timeseries/0007`) as a superuser.
2. Deploy the baseline-stats worker and the batch worker.
3. Deploy the model registry, the alert-rule service, the query service and
   the dispatch worker.
4. Deploy the baseline service, then the dashboard. (The gateway and Envoy do
   not change.)
