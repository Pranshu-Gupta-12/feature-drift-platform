# ADR-0017: Ground truth and concept drift

**Status:** **Accepted** (owner, 2026-12-19, Task 27 T27-01); Task 27 is
**complete** (owner, 2026-12-19, T27-19). The owner decided the scope on
2026-12-15 (decisions C1–C7, `FDDP_Next\P4_BATCH_CONCEPT_DRIFT_SCOPE.md` §9)
and accepted the defaults below (T27-17). Migrations `0028` and
`timeseries/0007` are approved for deployment (T27-18).
**Date:** 2026-12-15
**Scope:** `POST /v1/ground-truth` (ingestion service), the event
`GroundTruthEvent` and topic `ground_truth.raw`, the archival worker's
`ground_truth` mode, `performance_spec` (model registry, migration `0028`),
the batch worker's `ConceptDay`, `timeseries/0007`, the drift endpoint's
concept metric names, the API gateway route.
**Amends:** Task 12 (ingestion: a second endpoint and topic), Task 13
(archival worker: a second mode), Task 9 (registry: a new field), Task 23
(gateway: one contract-only operation is now built: 18 built, 19
contract-only) and the audit allowlist of ADR-0006 (`packages/audit`:
`performance_spec` on `model_version.created`, the action
`model_version.performance_spec_updated`; both checked like a schema map;
added in r34 after run #33).
**Related:** EDD FR-5, §14, §19, §20; ADR-0016 (batch worker); ADR-0015
(tenant assertions; workers stay on `app.tenant_id`).

> **Amended by [ADR-0030](ADR-0030-rolling-baselines-and-regression-metrics.md)
> (Task 39B):** regression targets with `mae`, `rmse` and `bias`.

## Context

FR-5 asks for concept drift: performance metrics (accuracy, AUC, F1,
calibration) over time from possibly delayed labels, and change-point
detection (EDD §20: Page-Hinkley or CUSUM). Labels sent inline with a
prediction were already archived but unused; `POST /v1/ground-truth` was in
the contract and answered 501. Model versions recorded no task type, score
field or positive class.

## Decision

**C1 — labels go through Kafka and the archive.** The ingestion service
validates `POST /v1/ground-truth` and publishes a `GroundTruthEvent` to
`ground_truth.raw` (created through the admin API like `predictions.raw`,
same partition key). The archival worker, started with
`ARCHIVE_SOURCE=ground_truth`, archives the labels as Parquet under
`ground_truth/tenant_id=<t>/date=<arrival day>/` with its own consumer group
(`archive-ground-truth`); the same ordering, commit, tenant-isolation and
retention rules apply, and each mode lists and deletes only its own root. A
deployment runs one archival-worker instance per mode.

**C2 — join.** `event_id` (the id `POST /v1/predictions` returned) is
required (400 without it). Intake checks the caller's tenant and ingest
scope, that the model version is the tenant's under the given model, and
that each label is a declared prediction output of the same type (as for
inline labels; a version without `prediction_schema` cannot take labels).
Whether the prediction exists is decided by the nightly join: a label joins
a prediction made at most 30 days (7–90, `BATCH_LABEL_LOOKBACK_DAYS`)
before the label arrived, of the same model version; other labels are
counted and dropped. The latest arrival wins per prediction and label name
(ties by Kafka partition and offset); a partial label updates only its
fields; inline labels arrive with their prediction.

**C3 — an explicit `performance_spec`.** Optional on the model version
(`targets`: `label`, `task` binary or multiclass, `score`, `positive`,
`threshold`), set at creation or by `PATCH` (one change per request: status
or spec). The registry validates it against `prediction_schema` and stores
it normalized (defaults filled in); the column accepts JSON objects only.
No spec, no concept metrics; data drift is unaffected.

**C4 — metrics.** Per target and prediction day (UTC), in the daily rollups
(`resolution` `1d`, `feature_name` = the label, `computed_by` batch,
`sample_count` = the labelled predictions used):

| Task | Metrics |
|---|---|
| binary | `accuracy`, `f1` (positive class); with a `score`: `auc` (Mann-Whitney, average ranks for ties), `brier`, `ece` (10 equal-width bins) |
| multiclass | `accuracy`, `macro_f1` (over classes seen in labels or predictions) |
| every target | `label_count` |

With fewer than 30 labelled predictions (`BATCH_CONCEPT_MIN_LABELS`) only
`label_count` is written; AUC needs both classes, F1 a positive in the
labels or predictions. Computed in numpy in the batch worker; the frozen
drift engine is unchanged.

**C5 — change points.** A standardized one-sided CUSUM per metric toward
"worse" (down for accuracy, F1, AUC, macro F1; up for Brier and ECE): the
reference is the first 14 days with a value in the 90-day window ending at
the processing day, its standard deviation floored at 0.01; slack k = 0.5.
The statistic is stored per day as `cusum_<metric>`; a change point is the
first day it reaches h = 5. It is recomputed from the stored daily values
for every changed target each night, so it needs no state; with fewer than
14 values none is written.

**C6 — alerting later.** Concept drift is visible through the API and the
stored metrics only; alerting on batch and concept results is its own task.

**C7 — naming.** Task 27, this ADR, migrations `0028_performance_spec.sql`
and `timeseries/0007_concept_metrics.sql`, package revision r32, checklist
`Task_27_Ground_truth_concept_drift`, CI step `concept-e2e` and database
checks `db-0028-performance-spec`, `ts-0007-concept`.

### The nightly step

`ConceptDay` (workflow ID `concept/<tenant>/<day>`) runs in `NightlyBatch`
for every tenant with a spec, after the tenant's `TenantDay` children, and
by hand with `python -m batch_worker concept-day`. For arrival day D it
reads the labels that arrived on D, finds their predictions in the archive
of D−lookback…D (only the `event_id`, version and inline-label columns),
then for each affected prediction day loads its predictions and every label
that arrived for them, merges, computes and replaces that day's rows; then
recomputes the CUSUM of each changed target over the 90 days ending at D.
All writes of one tenant run in one transaction.

### Databases

- **`0028` (OLTP):** `model_versions.performance_spec` (JSONB, NULL, objects
  only); `list_concept_targets()`, a definer function listing active
  tenants' versions with their spec, for `fddp_batch` only (no table
  privilege). `fddp_registry` already has UPDATE on `model_versions`.
- **`timeseries/0007`:** `metrics_concept_replace` (one tenant, version,
  label, UTC day and kind, "metrics" or "cusum": deletes that day's rows of
  that kind and inserts the given ones, tenant-checked against
  `app.tenant_id`, refuses other names, non-finite values, negative counts,
  non-midnight days) and `metrics_concept_series` (reads one concept metric
  back, tenant-checked, at most 366 days); `EXECUTE` for
  `fddp_metrics_batch` only. No table change: the reader sees the rows
  through `drift_metrics_rollups_reader_v` (verified tenant, Task 25).

### API

- `POST /v1/ground-truth` answers 202 with the label submission's own
  `event_id`; the gateway routes it to the ingestion service with the same
  credentials as predictions (API key, scope `ingest`).
- The drift endpoint accepts `accuracy`, `f1`, `auc`, `brier`, `ece`,
  `macro_f1`, `label_count` and `cusum_*` only with `resolution=1d` (400
  otherwise, before any database call); `feature_name` is then the label.

## Consequences

- Labels have the predictions' durability, volume path and retention; the
  archive stays the one source for backfill (Task 28).
- The nightly job reads up to 31 days of a labelling tenant's prediction
  archive (three columns) per night.
- A day's metrics change as late labels arrive, within the lookback.
- The workers' logins stay on `app.tenant_id` (ADR-0015).
- **Not done here:** alerting on concept drift (C6), regression metrics,
  hourly values, per-segment slices, backfill (Task 28).

### What a deployment needs

- Apply `0028` (after `0027`) and `timeseries/0007` (after
  `timeseries/0006`); deploy the ingestion service, registry, query service,
  gateway and batch worker; start a second archival-worker instance with
  `ARCHIVE_SOURCE=ground_truth`.
- Clients keep the `event_id` of each prediction they want to label.
- Raw-archive retention shorter than the lookback limits how late a label
  can join.
- Order: apply `0028` and `timeseries/0007` as a superuser (each refuses to
  run before `0027` or `timeseries/0006`), then deploy the services and the
  second archival-worker instance. Both migrations are additive: one
  nullable column, three definer functions, no table, grant or policy
  change.

## Alternatives considered

- **An OLTP label table** (C1): simpler, but not at prediction volume.
- **Inferring metrics from value types** (C3): no AUC or calibration.
- **Page-Hinkley** (C5): settings per metric in the metric's own units.
- **A change-point table and endpoint** (C5): clearer, but a new API.
- **Alerting now** (C6): needs revised-day semantics for alerts.

## Verification

Task 27 checklist (`Task_27_Ground_truth_concept_drift.md`, T27-01…T27-19):
unit tests of intake, the archive mode, the spec, the metrics (against
hand-computed values), the CUSUM and the join; the database checks of both
migrations; `concept-e2e` on the real stack with a Temporal dev server.

**Run #34** (r34, 2026-12-18; run #33 on r32 failed on the audit allowlist
and the harness checker, both fixed in r34) passed every automated Task 27
row: both migrations applied and re-ran unchanged; 33 delayed labels
accepted and 3 refused at intake; `ConceptDay` matched 31 labels and left
the unknown and other-tenant events unmatched; the stored metrics equalled
an independent computation (9 of 9), the correction counted (accuracy 0.5);
the CUSUM stayed below 5 on the seeded days and reached 5 after the drop; a
re-run changed nothing; no cross-tenant write; the reader saw concept rows
only through the view; `NightlyBatch` ran `ConceptDay` for both tenants, 0
failed; no label value in a log. **Limits:** `concept-e2e` sets the spec by
SQL and calls the ingestion service directly (the registry `PATCH` is
proven by its integration test, the gateway route by `gateway-e2e`); a
too-old label is covered by unit tests only; one day of real labels plus 20
seeded days of accuracy.
