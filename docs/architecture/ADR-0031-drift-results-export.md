# ADR-0031: Drift results export

**Status:** **Accepted** (owner, 2026-12-24, Task 39C T39C-01); Task 39C is
**complete** (owner, 2026-12-24, T39C-14). Migrations `0041` and
`timeseries/0010` are approved for deployment (T39C-13). Evidence: run #67
(583 rows, 0 FAIL).
The owner chose "Results only" (G3) and approved this plan on 2026-12-24;
its points follow the EDD (FR-14) and earlier decisions; scope note
`FDDP_Next\DRIFT_GAPS_SCOPE.md`.
**Date:** 2026-12-24
**Scope:** `apps/query-service` (API and worker), `apps/api-gateway`,
`packages/audit`, the contract and the generated client, migrations `0041`
and `timeseries/0010`.
**Amends:** ADR-0004 (the query service now also writes: export jobs and
their audit events), ADR-0012 (`fddp_query`'s grants), ADR-0013 (44 built
operations).
**Related:** ADR-0020 (functions only for worker logins), ADR-0026 (the
audit log export, whose shape this follows).

## Context

The drift endpoint returns at most 7 days at a time, as JSON. EDD FR-14 asks
for a bulk export of "raw + computed drift data".

## Decision

**J1 — three operations**, as for the audit log: `POST /v1/export/drift`
(202), `GET /v1/export/drift/{job_id}` and `…/download`. Download answers
409 until the job is completed, 410 after it expired. A missing export and
another workspace's are the same 404.

**J2 — the request:** one `model_version_id`; `resolution` `1d` (default) or
`1h`; `from` and `to`, UTC days, both included, at most 366 (default: the
last 365 days up to today); optionally up to 50 `feature_names` and the
`metric_types`. Hourly results are kept 90 days, so hourly files cannot go
back further.

**J3 — what is in it:** the stored results: drift scores and, for `1d`, the
accuracy, regression and change-point metrics. **Raw predictions, feature
values and labels are not included** (G3): the "raw" half of FR-14 is not
built. Customers sent that data themselves, and it may be personal.

**J4 — the file:** CSV, UTF-8 without a byte-order mark, one header row, one
row per window, feature and metric, ordered by those three. A feature name
starting with `=`, `+`, `-`, `@`, a tab or a line break gets a leading
apostrophe, so that a spreadsheet does not run it as a formula. Over 250,000
rows the job fails with `too_many_rows`; a file is never cut. Times are written
in Indian Standard Time with their offset (`2026-10-01T05:30:00+05:30`), as on
the dashboard.

**J5 — who:** people who may read the results (`model/model_version` read),
not API keys. At most 3 exports waiting or running per workspace (429). Every
accepted request is audited as `drift_export.created`, without the feature
names.

**J6 — how:** the query service's API stores the job; a worker loop in the
same binary (`DRIFT_EXPORT_WORKER_ENABLED`, can run alone) writes the file.
It has its own two logins, `fddp_drift_exporter` and `fddp_metrics_exporter`,
with definer functions only. A job taken by a worker that disappears is taken
again after the lease (10 minutes); the attempt number stops the first worker
from finishing it. After 5 attempts the job fails with `worker_lost`. The
rows of one file come from one snapshot of the database.

**J7 — the store:** the bucket `fddp-exports`, private; downloads go through
the service. Files are deleted after 7 days.

**J8 — migrations.** `0041`: the table `drift_exports` with row-level
security and the tenant assertion, five functions, and for `fddp_query`:
read, create (request columns only) and write audit events. `timeseries/0010`:
one function that reads one tenant's version in pages.

**J9 — tests and records:** Task 39C, checklist
`Task_39C_Drift_results_export.md`, database checks
`db-0041-drift-exports` and `ts-0010-metrics-export`, CI step
`drift-export-e2e`.

## Consequences

- An attempt lost between storing its file and finishing leaves that file
  until the next attempt finishes, which deletes it. If all 5 attempts are
  lost, it stays: give the bucket a lifecycle rule of 14 days as well.
- The query service can now write to the OLTP database, but only export jobs
  and audit events.
- Not included: raw data, scheduled exports, other formats, a dashboard
  button.

## Deployment order

1. Apply `0041` and `timeseries/0010` as a superuser; set the passwords of
   `fddp_drift_exporter` and `fddp_metrics_exporter`.
2. Deploy the query service with the export settings, and its worker.
3. Deploy the gateway's auth service and Envoy.
