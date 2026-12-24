# workers/batch-worker

**Status:** Task 26 (EDD Phase 4, part 1), **complete** (owner, 2026-12-15).
Design and decisions:
[ADR-0016](../../docs/architecture/ADR-0016-batch-reconciliation.md)
(Accepted; owner decisions B1–B4 and B8, 2026-12-15).

**Task 27 (ADR-0017 Accepted; complete, owner 2026-12-19):** a `ConceptDay` step computes
concept drift from delayed and inline labels (see "Concept drift" below).

**Purpose (EDD §14, §18, §19, §27.3):** the batch half of the lambda
architecture. Under [Temporal](https://temporal.io), it recomputes each
tenant's day from the raw archive with the same drift engine as the stream
worker:

- authoritative 5-minute windows, stored as `computed_by = batch` beside the
  stream's rows;
- exact hourly and daily windows in `drift_metrics_rollups`;
- a daily purge of 5-minute rows older than 14 days and hourly rows older
  than 90 (daily rows are kept).

**Language:** Python, with Temporal's Python SDK (`temporalio`). It calls the
frozen `packages/drift-engine` directly and follows the stream worker's
bridge step by step, so batch and stream give the same numbers for the same
events. (The scaffold's earlier "planned language: Go" is superseded.)

## Layout

| Module | What it does |
|---|---|
| `windows.py` | Archived events → windows (5 min, 1 h, 1 d), with the stream worker's rules: value kinds, unsupported kinds dropped, mixed kinds excluded, each (partition, offset) once |
| `compute.py` | One window through the engine, as the stream's bridge does; rows for `ok` results of `psi`, `ks`, `chi_squared`, `js_divergence` |
| `archive.py` | Reads `tenant_id=<t>/date=<d>/` Parquet files (MinIO/S3), `occurred_at` as integer nanoseconds |
| `db.py` | OLTP as `fddp_batch` (the newest ready baseline, the target list); metrics as `fddp_metrics_batch` through the `timeseries/0006` functions |
| `job.py` | One tenant-day: read, recompute, write (no Temporal) |
| `activities.py`, `workflows.py`, `schedules.py` | Temporal: `NightlyBatch`, `TenantDay`, `Purge`, and the schedules `fddp-batch-nightly` (02:00 UTC) and `fddp-batch-purge` (03:30 UTC) |
| `concept.py`, `concept_job.py` | Task 27: concept metrics, the CUSUM and the label join (no Temporal) |
| `backfill_job.py` | Task 28: one day of a reprocess job with the job's baseline (no Temporal) |
| `repair.py`, `repair_job.py` | Task 43: training, the fair comparison and the model file (no input or output); one repair from claim to result |
| `__main__.py` | `python -m batch_worker worker \| run-day \| nightly \| purge \| concept-day \| backfill-worker \| backfill-purge \| repair-worker` |

## Configuration

| Variable | Default | |
|---|---|---|
| `POSTGRES_HOST` / `_PORT` / `_DB` / `_USER` / `_PASSWORD` / `_SSLMODE` | `localhost` / `5432` / `fddp` / `fddp_batch` / — / `prefer` | OLTP (migration `0027`) |
| `TIMESCALE_HOST` / `_PORT` / `_DB` / `_USER` / `_PASSWORD` / `_SSLMODE` | `localhost` / `5433` / `fddp_metrics` / `fddp_metrics_batch` / — / `prefer` | metrics (`timeseries/0006`) |
| `ARCHIVE_S3_ENDPOINT`, `ARCHIVE_S3_REGION`, `ARCHIVE_S3_ACCESS_KEY_ID`, `ARCHIVE_S3_SECRET_ACCESS_KEY`, `ARCHIVE_BUCKET` | — / `us-east-1` / — / — / `fddp-raw-predictions` | the raw archive |
| `TEMPORAL_ADDRESS`, `TEMPORAL_NAMESPACE`, `BATCH_TASK_QUEUE` | `localhost:7233`, `default`, `fddp-batch` | Temporal |
| `BATCH_SCHEDULE_CRON`, `BATCH_PURGE_CRON` | `0 2 * * *`, `30 3 * * *` | UTC |
| `BATCH_PURGE_5M_DAYS`, `BATCH_PURGE_1H_DAYS` | `14`, `90` | at least 7 and 30; hourly ≥ 5-minute |
| `BATCH_MAX_CONCURRENT` | `4` | activity slots |
| `BATCH_LABEL_LOOKBACK_DAYS` | `30` | Task 27: how far back a label may reach (7–90) |
| `BATCH_CONCEPT_MIN_LABELS` | `30` | Task 27: labelled predictions per day and target before metrics are written |
| `BACKFILL_TASK_QUEUE` | `fddp-backfill` | Task 28: the backfill pool's queue |
| `BACKFILL_MAX_CONCURRENT` | `2` | Task 28: jobs running at once (the poller claims only up to this) |
| `BACKFILL_POLL_SECONDS` | `10` | Task 28: how often pending jobs are picked up |
| `BACKFILL_RESULT_DAYS` | `90` | Task 28: a job's results are deleted this many days after it finishes |
| `BACKFILL_PURGE_CRON` | `45 3 * * *` | Task 28: the deletion of expired results (UTC) |
| `REPAIR_POLL_SECONDS` | `10` | Task 43: how often a waiting repair is picked up |
| `REPAIR_STALE_SECONDS` | `900` | Task 43: a repair without a sign of life for this long is taken over |

The `repair-worker` command needs PostgreSQL and the archive only (login
`fddp_repair`, no metrics database, no Temporal).
The `backfill-*` commands default to the logins `fddp_backfill` and
`fddp_metrics_backfill` (Task 28) instead of `fddp_batch` and
`fddp_metrics_batch`.

Passwords and keys are passed to the drivers only and never logged; logs
carry ids and counts, never feature values.

## Install and test

`fddp-drift-engine` is not on PyPI: install `packages/drift-engine` first,
then this package with `pip install ".[test]"`. `pytest` runs the unit tests
(windows, engine rules, the tenant-day job, configuration) without Temporal
or a database; the Temporal workflows, both databases, MinIO and the
schedules are exercised end to end by the acceptance harness (`batch-e2e`)
against a Temporal dev server.

## Concept drift (Task 27)

`ConceptDay` (workflow ID `concept/<tenant>/<day>`) runs in `NightlyBatch` for
every tenant with a `performance_spec` (migration `0028`,
`list_concept_targets()`), after its `TenantDay` children, and by hand with
`python -m batch_worker concept-day --tenant T --day D`. For the labels that
arrived on D (`ground_truth/tenant_id=<t>/date=<D>/`) it finds their
predictions by `event_id` in the archive of D−lookback…D, merges every label
of each affected prediction day (latest arrival wins; inline labels arrive
with the prediction), writes per target and day `label_count` and, from 30
labels on, `accuracy`, `f1`, `auc`, `brier`, `ece` (binary, the last three
with a score), `accuracy`, `macro_f1` (multiclass) or `mae`, `rmse`, `bias`
(regression, Task 39B), then recomputes the
CUSUM (`cusum_<metric>`) of each changed target over 90 days; all through
`timeseries/0007` in one transaction per tenant. Unit tests cover the
metrics against hand-computed values, the CUSUM and the join; `concept-e2e`
runs it on the real stack.

## Rolling baselines and regression targets (Task 39B)

[ADR-0030](../../docs/architecture/ADR-0030-rolling-baselines-and-regression-metrics.md);
complete, owner 2026-12-24. The last step of `NightlyBatch` for day D calls
`rolling_baselines_due(D)` (migration `0040`): the rolling baselines' windows
move to end with D, after D itself was compared. The baseline-stats worker
computes them; `rolling_due` in the result counts them, and a failure counts
in `failed` without failing the night. The day in progress never enters a
window. Regression targets: `mae`, `rmse` and `bias` in the label's unit
(`timeseries/0009`), `cusum_mae` and `cusum_rmse` with a smallest spread of 5%
of the reference mean.

## Backfill (Task 28, ADR-0018; complete, owner 2026-12-19)

`python -m batch_worker backfill-worker` is the backfill pool: its own
process and Temporal queue (`fddp-backfill`), logins `fddp_backfill`
(migration `0029`) and `fddp_metrics_backfill` (`timeseries/0008`). Every
`BACKFILL_POLL_SECONDS` it resumes the workflows of running jobs and claims
pending ones (one running job per tenant, at most `BACKFILL_MAX_CONCURRENT`
running). `ReprocessJob` (workflow ID `reprocess/<job>`) computes the job's
days one at a time from where it stopped, with the job's baseline: hourly
and daily windows for every day, 5-minute windows only inside the 5-minute
purge horizon; each job-day is replaced in `drift_metrics_reprocess` in one
transaction, apart from the live series. It records progress after each
day, stops between days when a cancel was requested, and fails the job with
an error code and the day when a day is refused. `BackfillPurge` (daily)
deletes the rows of expired jobs; `backfill-purge` runs it now. Unit tests
cover the day computation (equal to `TenantDay` with the same baseline), the
5-minute horizon and the refusals; `backfill-e2e` runs it on the real stack.

## Concept alerting (Task 29, ADR-0019; complete, owner 2026-12-19)

After `ConceptDay` commits, every target-day it wrote inside the label
lookback (metrics and CUSUM, new or revised) is queued for the alert engine
through `concept_enqueue` (migration `0030`, as `fddp_batch`); the same
values queued again are not new. The count is logged as `enqueued`.

## Model repair (Task 43, ADR-0035)

`python -m batch_worker repair-worker` takes the repairs people ask for, one per
workspace at a time (login `fddp_repair`, functions of migration `0042` only). It
reads the version's archived predictions of the chosen days inside the workspace's
retention, joins the true outcomes as `ConceptDay` does, trains on the oldest
60%, tunes on the next 20% and compares the current model, a quick fix and the new
model on the newest 20%. The new model is written as an ONNX file and run again:
if one answer differs, the repair fails. Every failure has a code; no value of the
data reaches a log, and `onnxruntime`'s usage reports to Microsoft are switched off
(`ORT_DISABLE_TELEMETRY=1`). The training tools are an optional extra:
`pip install ".[repair]"`, or `EXTRAS=[repair]` for the image; without them the
tests of `repair.py` are skipped.

## Not here

Alerting on batch data-drift results, per-tier purge horizons, regression
metrics, promotion of reprocess results into the live series.
