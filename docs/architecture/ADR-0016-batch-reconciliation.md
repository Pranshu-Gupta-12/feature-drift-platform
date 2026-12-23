# ADR-0016: Batch reconciliation with Temporal

**Status:** **Accepted** (owner, 2026-12-15, Task 26 T26-01); Task 26 is
**complete** (owner, 2026-12-15, T26-16). The owner decided the scope on
2026-12-15 (decisions B1–B4 and B8, `FDDP_Next\P4_BATCH_CONCEPT_DRIFT_SCOPE.md`)
and accepted the defaults below (T26-14). Migrations `0027` and
`timeseries/0006` are approved for deployment (T26-15).
**Date:** 2026-12-15
**Scope:** `workers/batch-worker` (new), migrations
`0027_batch_worker.sql` and `timeseries/0006_batch_rollups.sql`, the query
service's `resolution` parameter, the API contract and the dashboard's
generated client.
**Related:** EDD §14 (lambda architecture), §18 (worker pools, one drift
library), §19 (background jobs, a workflow orchestrator), §27.3
(downsampling), §33 Phase 4; ADR-0003 (stream worker); ADR-0012 (one login
per worker); ADR-0015 (tenant assertions: the reader view pattern; workers
stay on `app.tenant_id`).

> **Amended by [ADR-0030](ADR-0030-rolling-baselines-and-regression-metrics.md)
> (Task 39B):** the nightly batch ends by marking rolling
> baselines due.

## Context

The stream worker writes a fast, approximate 5-minute drift signal. The EDD
selects a lambda architecture: a nightly batch job recomputes exact metrics
from the raw archive and reconciles them into the same store (§14), under a
Temporal/Airflow-class orchestrator rather than cron (§19, §26), with one
drift-computation library for stream and batch (§18). Phase 4 was split into
three tasks (B1): this one (orchestration, nightly recompute, rollups,
downsampling), Task 27 (ground truth and concept drift) and Task 28
(backfill).

## Decision

**B2 — Temporal.** Workflows as code with retries, step history, timeouts
and per-tenant concurrency. In CI the `temporalio/temporal` CLI image (pinned
by digest) runs a dev server; a deployment needs a Temporal cluster or
Temporal Cloud.

**B3 — Python.** The worker uses Temporal's Python SDK (`temporalio`,
pinned), calls the frozen drift engine directly (`packages/drift-engine`),
reads the archive with `pyarrow` and writes with `psycopg`, like the
baseline-stats worker. Each window goes through the same steps as the stream
worker's bridge: the same value kinds, mixed-kind features excluded, features
without a baseline or of the wrong type dropped, `drift_engine.compute(...,
DetectorConfig())`, rows only for `ok` results of the four stored metrics,
`sample_count` = the usable window count. So batch and stream give the same
numbers for the same events.

**B4 — recompute, rollups and downsampling.**

- **5-min windows** are recomputed from the archive and stored as
  `computed_by = batch` beside the stream's rows. The EDD's "overwrite" (§14)
  is therefore a second, authoritative series: `computed_by` is part of the
  window key, and the query service already returns one series per
  `computed_by`.
- **Hourly and daily windows** are computed exactly from the archive
  against the baseline (a drift value over an hour is not the average of
  twelve 5-minute values) and stored in `drift_metrics_rollups`
  (`resolution` `1h` or `1d`).
- **Purge** (§27.3): 5-minute rows older than 14 days and hourly rows older
  than 90 are deleted daily; daily rows are kept. One setting for all tenants
  until tenant tiers exist. The horizons cannot be set below 7 and 30 days
  (the function refuses), so a holder of the batch password cannot erase
  recent metrics. Deleted rows are derived: they can be recomputed from the
  archive (Task 28) while raw-archive retention keeps the day.

**B8 — naming.** Task 26, this ADR, migrations `0027` and `timeseries/0006`,
package revision r29, checklist `Task_26`, CI steps `batch-e2e`,
`db-0027-batch-role` and `ts-0006-batch`.

### Workflows

| Workflow | Started by | What it does |
|---|---|---|
| `NightlyBatch` | Schedule `fddp-batch-nightly`, 02:00 UTC (`BATCH_SCHEDULE_CRON`) | Recomputes yesterday (or a given day): lists the targets (`list_batch_targets()`: active tenants' model versions with a ready baseline), then one `TenantDay` child per target. A tenant's children run one after the other, so at most one job per tenant runs at a time; tenants run side by side. A failed day does not stop the others; the result counts failures |
| `TenantDay` | `NightlyBatch`, or `python -m batch_worker run-day` | One tenant, model version and UTC day (workflow ID `batch/<tenant>/<version>/<day>`, so a day never runs twice at once): read `tenant_id=<t>/date=<d>/`, de-duplicate by Kafka partition and offset, recompute 5-min, 1 h and 1 d windows, write them in one transaction. Retries with backoff (6 attempts) on outages; none on invalid data |
| `Purge` | Schedule `fddp-batch-purge`, 03:30 UTC | `metrics_purge(14, 90)` (`BATCH_PURGE_5M_DAYS`, `BATCH_PURGE_1H_DAYS`) |

- **Late events:** the archive files each event under the day it occurred,
  so a late event lands in its own day. Day D runs once, at 02:00 on D+1;
  later arrivals are caught by a manual re-run or by backfill (Task 28).
- **Baseline:** the newest ready baseline of the model version at job time,
  the stream worker's own selection. `drift_metrics` does not record which
  baseline the stream used, so a baseline replaced during the day makes the
  stream's earlier windows and the batch differ.
- **Memory:** one tenant-day of one model version is held in memory; a day
  over 2,000,000 archived events is refused as invalid data.

### Databases

- **`0027` (OLTP):** the login `fddp_batch` (fail-closed as in `0024`) with
  `SELECT` on five `baselines` columns under the tenant policy, and
  `list_batch_targets()` (a definer function, the `0022` pattern).
- **`timeseries/0006`:** the login `fddp_metrics_batch` with no table
  privilege; `drift_metrics_rollups` (hypertable, RLS as `drift_metrics`);
  definer functions `metrics_batch_upsert` (`batch` rows only),
  `metrics_rollup_upsert` (tenant-checked against `app.tenant_id`, the
  `timeseries/0004` pattern) and `metrics_purge`; the reader reads rollups
  only through `drift_metrics_rollups_reader_v`, which admits the verified
  tenant (ADR-0015). The worker's logins are not cut over to tenant
  assertions (ADR-0015): T2 stays open for their passwords, as for the other
  workers.

### Query service and contract

`GET …/drift` gains `resolution`: `5m` (default) reads the 5-minute series as
before; `1h` and `1d` read the rollups (one series per feature and metric,
`computed_by` `batch`). The `window` limit (at most 7 days) is unchanged, so a
daily resolution shows at most 7 points; longer ranges for rollups are a
later contract change. The dashboard's generated client is regenerated; its
UI is unchanged.

## Consequences

- A second, authoritative series per window; the dashboard can show both.
- Alerting still evaluates only the stream (the alert engine ignores
  `computed_by = batch`); alerting on batch results is not part of Task 26.
- Temporal is a new piece of infrastructure to run in deployment.
- **Not done here:** ground truth and concept drift (Task 27), backfill and
  reprocessing (Task 28), per-tier purge horizons, longer query ranges for
  rollups, alerting on batch results.

### What a deployment needs

- A Temporal cluster (or Temporal Cloud) reachable as `TEMPORAL_ADDRESS`,
  namespace `TEMPORAL_NAMESPACE`.
- Passwords for `fddp_batch` (OLTP) and `fddp_metrics_batch` (metrics), and
  archive read access (`ARCHIVE_S3_*`).
- Order: apply `0027` and `timeseries/0006` (after `0026` and
  `timeseries/0005`), deploy the query service and the batch worker; the
  worker creates its schedules on start.
- **The first purge** (03:30 UTC after the worker starts) deletes every
  5-minute row older than 14 days, stream and batch, for all tenants, in one
  `DELETE`. The batch computes only from the day before its first run
  onward, so those older days have no hourly or daily rollups unless they
  are backfilled (Task 28) while the raw archive still holds them. The owner
  approved the migrations with this stated (T26-15).

## Alternatives considered

- **Airflow:** EDD-named too, but heavier (scheduler, webserver, metadata
  database) and built around fixed DAGs (not chosen, B2).
- **A job runner of our own on PostgreSQL:** no new infrastructure, but it
  rebuilds part of a workflow engine and departs from the EDD (not chosen,
  B2).
- **A Go batch worker through the stream's bridge:** the repository's earlier
  plan; more code between the archive and the engine (not chosen, B3).
- **Recompute only, or rollups without a purge:** smaller, but leaves the
  store growing without bound (not chosen, B4).

## Verification

Task 26 checklist (`Task_26_Batch_reconciliation.md`, T26-01…T26-16): the
windowing and engine rules against the stream's, the tenant-day job, both
migrations on the real databases, and `batch-e2e` on the real stack with a
Temporal dev server: batch equals stream for every window, rollups equal a
direct computation, a re-run changes nothing, one tenant's job never writes
another's rows, the schedules exist, the nightly run and the purge complete,
and the reader sees rollups only through the view.

**Run #29** (r29, 2026-12-15) passed every automated Task 26 row the first
time: both migrations applied and re-ran unchanged; batch equalled stream on
all 6 rows; rollups 12 of 12 equal to a direct computation; a re-run changed
nothing; no cross-tenant write; `NightlyBatch` 27 targets, 0 failed; the
purge removed and kept exactly the seeded rows. **Limits:** parity covered
one 5-minute window per tenant on one day; the schedules were checked as
registered, not waited for; retries, time limits and the day size limit
were not exercised; `timeseries/0006`'s fail-closed path was not tested
(`0027`'s was).
