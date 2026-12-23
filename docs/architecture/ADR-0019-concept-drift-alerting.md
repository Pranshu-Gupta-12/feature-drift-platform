# ADR-0019: Alerting on concept drift

**Status:** **Accepted** (owner, 2026-12-19, Task 29 T29-01); Task 29 is
**complete** (owner, 2026-12-19, T29-15). The owner decided the scope on
2026-12-19 (decisions M1–M8, `FDDP_Next\ALERTING_BATCH_CONCEPT_SCOPE.md`)
and accepted the defaults (T29-13). Migration `0030` is approved for
deployment (T29-14).
**Date:** 2026-12-19
**Scope:** concept-drift alert rules (alert-rule service), the alert
engine's concept-evaluation loop, the batch worker's queueing of written
concept days, migration `0030`.
**Amends:** ADR-0007 (rule validation: concept metrics, labels, day
suppression), ADR-0008 (a second input to the engine; D3 is unchanged for
batch data-drift rows) and ADR-0017 (closes C6, "alerting later").
**Related:** EDD FR-6, FR-7, §20, §21; ADR-0016, ADR-0017, ADR-0018.

> **Amended by [ADR-0030](ADR-0030-rolling-baselines-and-regression-metrics.md)
> (Task 39B):** rules on the metrics of regression targets.

## Context

Task 27 made concept drift visible through the API only: daily accuracy,
F1, AUC, Brier, ECE, macro F1 and label counts per label, and their
standardized CUSUM (`cusum_<metric>`, a change point at 5). The alert engine
reads only the stream's Kafka events, evaluates only `computed_by = stream`
and knows only the four data-drift metrics; the batch worker publishes no
event. A concept day's values change later as late labels arrive (lookback
30 days), and the engine's per-rule watermark ignores any window not newer
than the last one evaluated.

## Decision

**M1 — what is alertable.** Concept-drift metrics and their CUSUM only.
Batch data-drift rows (5-minute `batch` windows, hourly and daily rollups)
stay ignored by the engine (ADR-0008 D3): the stream already alerts on the
same windows within minutes.

**M2 — the queue.** After `ConceptDay` writes a target's values for a day
(new or revised, metrics or CUSUM), the batch worker queues that target-day
with its values in `concept_evaluation_queue` (main database) through the
definer function `concept_enqueue`; a repeated enqueue of the same values is
a no-op (the key includes a hash of the values). Only days inside the label
lookback are queued, after the metrics committed; a crash in between is
repaired by the next night's recompute. The alert engine claims rows
(`concept_queue_claim`, `FOR UPDATE SKIP LOCKED`, a claim older than 10
minutes is retried, at most 20 attempts) every
`ALERT_ENGINE_CONCEPT_POLL_INTERVAL` (30 s) and evaluates each as a
measurement event of its tenant — window = the UTC day, measurements keyed by
label and metric — in one transaction with the same rule locking, alert,
audit (`alert.created`, `alert.reminder_issued`) and outbox code as stream
events. A permanent failure records an error code on the row
(`concept_queue_finish`); a retryable one leaves the row to be claimed again.
The engine never reads the metrics database; no Kafka topic and no download.

**M3 — rules.** A concept rule is an ordinary `alert_rules` row:
`feature_name` = a target label of the version's `performance_spec`,
`metric_type` = a concept metric. The alert-rule service checks the label
and that the metric suits the target (binary: `accuracy`, `f1`,
`label_count`, and `auc`, `brier`, `ece` only with a score; multiclass:
`accuracy`, `macro_f1`, `label_count`; `cusum_<metric>` wherever the metric
is allowed) and the threshold domain ([0, 1] for the ratio metrics, ≥ 0 for
`label_count` and `cusum_*`). The contract's `metric_type` enum gains the 13
names. A label later removed from the spec leaves its rules unable to fire.

**M4 — revised days.** Every queued day within the revision window (30 days,
`ALERT_ENGINE_CONCEPT_LOOKBACK_DAYS`) is evaluated even when a newer day was
already seen: a breach with no open alert raises one naming that day; with an
open alert it adds evidence, or a reminder once the suppression period is
over. The alert's and the rule state's window never move back (`GREATEST`),
so a revised older day is evidence only. A day revised to no longer breach
does not close an alert (no auto-resolve, as for the stream). A day outside
the window is finished as `outside_revision_window` without evaluation.

**M5 — suppression.** Concept rules take `suppression_window` in days,
`1d`–`30d` (minutes or hours are refused); empty means 7 days
(`ALERT_ENGINE_DEFAULT_CONCEPT_SUPPRESSION`). Stream rules are unchanged.

**M6 — change points.** An ordinary rule `cusum_<metric> gte 5` alerts on the
change-point day; while the statistic stays high, suppression gives one
reminder per period. This is the recommended concept-drift alert.

**M7 — notifications.** The alert event and the message templates are
unchanged: a concept alert reads "Feature: *label*, Metric: *concept
metric*, …, Occurred at: *end of the breaching day*".

**M8 — naming.** Task 29, this ADR, migration `0030_concept_alerting.sql`
(no metrics-database migration), package revision r40, checklist
`Task_29_Concept_alerting`, CI step `concept-alert-e2e`, database check
`db-0030-concept-queue`.

### Databases

`0030`: `concept_evaluation_queue` (tenant, version, label, day, metrics,
values hash, enqueued, claimed, attempts, processed, error code; RLS);
`concept_enqueue` for `fddp_batch` (concept names only, finite numbers, a
version of the tenant, a day within 400 days); `concept_queue_claim` and
`concept_queue_finish` for `fddp_alert_engine`; neither login has a table
privilege on the queue. The alert-rule service reads `performance_spec`
with its existing `SELECT` on `model_versions`.

## Consequences

- Concept-drift degradation now notifies through the existing channels,
  at most one open alert per rule as before.
- Alerts arrive after the nightly batch (02:00 UTC for the day before) plus
  the poll interval, not in near real time.
- **Not done here:** alerting on batch data-drift results, concept-aware
  message wording (it touches the pinned Tier R kit's expected texts),
  one-alert-per-episode change-point rules, acknowledge and resolve (Alerts
  API).

### What a deployment needs

- Apply `0030` as a superuser after `0024` and `0027` (it refuses otherwise).
- Deploy the alert-rule service, the alert engine (its concept loop runs
  with the evaluator; `ALERT_ENGINE_CONCEPT_ENABLED`) and the batch worker.

## Alternatives considered

- **Kafka from the batch worker** (M2): a new topic and contract, a Python
  Kafka client download, and a gap between the metrics write and publishing.
- **The engine reads the metrics database** (M2): a change marker on the
  rollups and a new engine login there.
- **A separate rule table** (M3): duplicates the rule service.
- **Newest day only** (M4): misses breaches that appear only through late
  labels.

## Verification

Task 29 checklist (`Task_29_Concept_alerting.md`): unit tests of the rule
validation, the day suppression, the engine's concept loop and the batch
worker's queueing; integration tests of the rule service and the engine on
the real database; `db-0030-concept-queue`; `concept-alert-e2e` on the real
stack with Temporal and Kafka.

**Run #40** (r40, 2026-12-19; run #39 on the same commit failed only because
Docker Hub answered 502 for the TimescaleDB image) passed every automated
Task 29 row: `0030` applied and re-ran unchanged; the queue functions are
limited to their logins and no login has a table privilege; the rule service
and the engine passed their integration tests on the real database; end to
end, ingested predictions and delayed labels went through `ConceptDay` to the
queue, the engine raised one accuracy and one CUSUM alert for the tenant with
rules and none for the other, each with its `alert.created` audit record and
its notification on `alerts.triggered`; a revised day added evidence only;
unchanged values were not queued again. **Limits:** no test reaches a concept
reminder after the suppression period; the 10-minute claim retry and the
20-attempt limit are checked in SQL only, not through the engine; one engine
process only (concurrent claims not tested); a day outside the revision
window is tested only by the engine's integration test.
