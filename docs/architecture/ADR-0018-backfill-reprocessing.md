# ADR-0018: Backfill and reprocessing

**Status:** **Accepted** (owner, 2026-12-19, Task 28 T28-01); Task 28 is
**complete** (owner, 2026-12-19, T28-18). The owner decided the scope on
2026-12-19 (decisions F1–F8, `FDDP_Next\P4_BATCH_CONCEPT_DRIFT_SCOPE.md` §10)
and accepted the defaults below (T28-16). Migrations `0029` and
`timeseries/0008` are approved for deployment (T28-17).
**Date:** 2026-12-19
**Scope:** `POST /v1/models/{id}/versions/{version_id}/reprocess`,
`GET …/reprocess-jobs`, `GET /v1/reprocess-jobs/{id}` and
`POST /v1/reprocess-jobs/{id}/cancel` (model registry, migration `0029`),
the batch worker's backfill pool, `timeseries/0008`, the drift endpoint's
`reprocess_job_id`, the API gateway routes.
**Amends:** Task 9 (registry: four endpoints), Task 23 (gateway: two
contract-only operations are now built and two are new: 22 built, 17
contract-only), Task 26 (batch worker: a second mode) and the audit
allowlist of ADR-0006 (`reprocess_job.created`, `reprocess_job.cancelled`).
**Related:** EDD FR-15, §14, §18, §19, §26, §27; ADR-0016 (batch worker);
ADR-0015 (tenant assertions; workers stay on `app.tenant_id`).

> **Amended by [ADR-0030](ADR-0030-rolling-baselines-and-regression-metrics.md)
> (Task 39B):** a job takes static baselines only.

## Context

FR-15 asks to reprocess historical predictions against a new baseline or
detector version without re-ingesting them; the EDD's user story is a
backfill after retraining. §18 and §27 want a separate pool with per-tenant
quotas so a large backfill never starves real-time work. The batch worker's
`TenantDay` already recomputes a tenant-day from the archive against one
baseline (always the newest). The contract's reprocess request had no date
range, `detector_version` named nothing (there is one frozen drift engine),
and the metrics tables have no baseline column, so results against another
baseline could not go into the live series without replacing it.

## Decision

**F1 — what a job does.** The request names `baseline_id` (required: the
tenant's, of the same version, statistics ready), `from` and `to` (required
UTC days, inclusive, not in the future) and optionally `detector_version`,
which must be the drift engine's version (`0.1.0`, kept equal to
`packages/drift-engine/pyproject.toml` by a test). A day older than the
tenant's raw-archive retention is refused. A job recomputes data drift only
(PSI, KS, χ², Jensen-Shannon) with the frozen drift engine: hourly and daily
windows for every day, 5-minute windows only for days inside the 14-day
5-minute purge horizon (older ones would be purged at once). Concept
metrics are not recomputed: they depend on labels, not on the baseline.

**F2 — results apart from the live series.** A new metrics hypertable,
`drift_metrics_reprocess` (the live columns plus `job_id` and
`baseline_id`, resolutions `5m`, `1h`, `1d`), written only through definer
functions by the backfill pool's login and read only through
`drift_metrics_reprocess_reader_v` (verified tenant, Task 25). The drift
endpoint serves them with `reprocess_job_id`. A job's rows are deleted 90
days after it finishes (`BACKFILL_RESULT_DAYS`). The live series never
changes; promotion into it can be added later.

**F3 — the model registry serves the API.** The paths belong to model
versions. A create validates and writes a `pending` row in `reprocess_jobs`
and an audit event in one transaction (creations of one tenant are
serialized by a transaction advisory lock, so the waiting cap holds). The
backfill pool picks pending rows up; no Go service talks to Temporal. OIDC
only: create and cancel need `model/model_version` update, get and list
read. API keys come later, with a scope.

**F4 — the backfill pool.** The batch worker's `backfill-worker` command:
its own process, deployment and Temporal task queue (`fddp-backfill`), with
its own logins `fddp_backfill` (OLTP) and `fddp_metrics_backfill`
(metrics), both definer-functions only and on `app.tenant_id` like every
worker. `workers/backfill-worker` stays as a pointer.

**F5 — limits** (configurable, one setting for all tenants until tiers
exist): one running job per tenant, others wait in order; at most 3 waiting
per tenant (`REPROCESS_MAX_WAITING`; a 4th is 429, checked in the database,
independent of the gateway's fail-open rate limit); at most 92 days per job
(`REPROCESS_MAX_DAYS`, 1–366); at most `BACKFILL_MAX_CONCURRENT` = 2 jobs
running for the pool (the poller claims only up to that), one day at a time
inside a job; Task 26's limits per day (2,000,000 events, 2 h) and retries
(6, 10 s doubling to 10 min, none on invalid data). A refused day fails the
job, keeps the days already written and records the code and day.

**F6 — cancel and status.** `POST /v1/reprocess-jobs/{id}/cancel`: a
pending job is cancelled at once; a running job gets `cancel_requested` and
stops after the current day (its written days stay until they expire); a
finished job is 409. `GET …/reprocess-jobs` lists a version's jobs newest
first in cursor pages of at most 100. A job shows its request, status
(adds `cancelled`), `days_total`, `days_done`, times, `expires_at` and an
`error` {`code`, `day`} without tenant data.

**F7 — batch upload is its own later task** (tenant bucket access, egress,
parsing): `POST /v1/predictions/batch-upload` stays 501 (built later in
Task 38, ADR-0028).

**F8 — naming.** Task 28, this ADR, migrations `0029_backfill.sql` and
`timeseries/0008_reprocess_metrics.sql`, package revision r37, checklist
`Task_28_Backfill_reprocessing`, CI step `backfill-e2e` and database checks
`db-0029-backfill`, `ts-0008-reprocess`.

### The backfill pool

Every `BACKFILL_POLL_SECONDS` (10) the poller (1) starts the workflow of
every running job again (a no-op while it runs; after a restart it resumes:
workflow ID `reprocess/<job>`, reuse only after a failed run) and (2)
claims pending jobs up to `BACKFILL_MAX_CONCURRENT` running jobs through
`backfill_claim_jobs`, which serializes claims and admits one running job
per active tenant. The `ReprocessJob` workflow reads the job's plan, then
for each day from `days_done` on: stops if a cancel was requested, runs
`backfill_day` (reads the archive, computes with the job's baseline,
replaces that job-day's rows in one transaction), records progress. At the
end it records `completed`, `failed` (code and day) or `cancelled`, and the
expiry. `BackfillPurge` (daily, `BACKFILL_PURGE_CRON` 03:45 UTC) deletes
the rows of expired jobs and marks them purged.

### Databases

- **`0029` (OLTP):** `reprocess_jobs` with `tenant_isolation` and the
  restrictive `tenant_assertion` policy for the six cut-over logins (as
  `0026`); `fddp_registry` gets `SELECT` on `baselines`, `SELECT`,
  `INSERT` on `reprocess_jobs` and `UPDATE` of `status`,
  `cancel_requested`, `finished_at`, `expires_at` only; `fddp_query` reads
  `id`, `tenant_id`, `model_version_id`; login `fddp_backfill` with the
  definer functions `backfill_claim_jobs`, `backfill_running_jobs`,
  `backfill_job_inputs`, `backfill_job_progress`, `backfill_job_finish`,
  `backfill_expired_jobs`, `backfill_mark_purged` and no table privilege.
- **`timeseries/0008`:** `drift_metrics_reprocess`; login
  `fddp_metrics_backfill` with `metrics_reprocess_replace_day` (tenant-
  checked against `app.tenant_id`; one job-day replaced exactly; every row
  inside the day, data-drift metric names only, finite values, non-negative
  counts; a job's rows always carry one tenant, version and baseline) and
  `metrics_reprocess_purge`; `drift_metrics_reprocess_reader_v` for
  `fddp_metrics_reader`.

### API

- The four registry endpoints above; status codes 202, 400, 404, 409, 429
  as in the contract. The gateway routes them to the registry (OIDC only).
- The drift endpoint's `reprocess_job_id`: the job must be the path
  version's and the tenant's (404 otherwise, checked in the OLTP database);
  `window` and concept metric names cannot be combined with it (400); the
  range is the job's days; every series is `computed_by` `batch`; the
  10,000-point cap applies.

## Consequences

- A backfill never changes what the dashboard shows by default; a tenant
  compares a job's results with the live series side by side.
- One deployment runs the backfill pool as its own process, so a backfill
  cannot take the nightly batch's activity slots.
- Days older than the raw-archive retention cannot be reprocessed; a day
  with no archived events gives no rows.
- **Not done here:** batch upload (F7), promotion into the live series,
  API-key access, alerting on batch results, per-tier limits.

### What a deployment needs

- Apply `0029` (after `0026` and `0027`) and `timeseries/0008` (after
  `timeseries/0006`) as a superuser; each refuses to run otherwise.
- Passwords for `fddp_backfill` and `fddp_metrics_backfill`; deploy the
  registry, query service, gateway and a backfill-pool process
  (`python -m batch_worker backfill-worker`) with archive read access and
  the Temporal address.

## Alternatives considered

- **Replace the live `batch` series** (F2): simpler reads, but the old
  values are lost and the series mixes baselines without a record.
- **A new backfill API service** (F3): a new login, cluster and harness
  wiring for four endpoints.
- **A Go Temporal client in the API** (F3): a download and a Temporal
  dependency in a request-path service.
- **The batch worker's queue** (F4): backfills would compete with the
  nightly run (EDD §18).

## Verification

Task 28 checklist (`Task_28_Backfill_reprocessing.md`, T28-01…T28-18):
unit tests of validation, the endpoints, the cursor, the audit payloads and
the backfill day; the registry and query-service integration tests and the
database checks of both migrations on the real databases; `backfill-e2e` on
the real stack with a Temporal dev server.

**Run #37** (r37 with the r38 harness fix, 2026-12-19; run #36 failed only
because the harness started the pool with another login) passed every
automated Task 28 row: both migrations applied and re-ran unchanged; a
running job with a requested cancel stopped before its first day; at most one
running job per tenant, each tenant's jobs in order; a 21-day job's rows
equalled an independent computation with the job's baseline (66 of 66),
with no 5-minute rows outside the 14-day horizon; a second job reproduced
the same day; the results differ from the live series, which stayed
unchanged; a job with an unusable baseline failed with its code and day; no
cross-tenant row; the reader saw rows only through the view; the purge
deleted only the expired job's rows. **Limits:** `backfill-e2e` writes jobs
by SQL (the registry's validation, 429, cancel and audit are proven by its
integration test on the real database, the gateway route by `gateway-e2e`);
earlier archive days are copies of the real day; the per-day 2 h and
2,000,000-event limits, retries and more than one pool process were not
exercised; a cancel in the middle of a day was not tested.
