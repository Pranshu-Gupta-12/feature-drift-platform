# ADR-0008: Alert Engine

**Status:** Accepted (owner, 2026-12-10, review pack R-06, after run #10:
the AE-55 gate and AE-79 pass on real infrastructure). The decisions were
approved for implementation earlier (Task 19 decision addendum, Revision 2).
**Date:** Task 19
**Scope:** `workers/alert-engine`; measurement-event publication in
`workers/stream-worker`; `DriftMetricsComputedEvent`; migration `0019`;
two audited actions in `packages/audit`.

## Context

EDD §11, §19 and §21 describe an Alert Evaluation Engine in the Compute
plane that is triggered by "New Drift Score Computed", deduplicates and
suppresses per (model_version, feature, rule), creates alerts, assigns
severity and routes them to notification. Task 18 (ADR-0007, D-7) built
the rule CRUD only. Before Task 19 nothing evaluated rules, the stream
worker published nothing, and `alerts` had no deduplication or suppression
state. The full analysis is in
[`Task_19_Decision_Addendum.md`](Task_19_Decision_Addendum.md) (Revision 2)
and the Task 19 scope specification.

## Decisions

| Id | Decision |
|---|---|
| D1 | A standalone worker, `workers/alert-engine`, holding the evaluator and the outbox relay, each loop enabled separately. |
| D2 / D19 | The stream worker publishes `DriftMetricsComputedEvent` to a new topic, `drift.metrics.computed`, after each window's metrics transaction commits and before the window becomes terminal. An already-persisted window is published from its rows read back from TimescaleDB. Deterministic chunks of at most 1,000 measurements; UUIDv5 event ids; key = hex SHA-256 of `lower(tenant):lower(model_version)`. Transient publication failures keep the window non-terminal (the commit frontier does not pass it); permanent ones are fatal. **Ordering gate:** a window is not published while an earlier non-terminal window of the same partition, tenant and model version exists. |
| D3 | Only `computed_by = stream` is evaluated; `batch` is acknowledged and ignored. |
| D4 | At most one open alert (`new`, `escalated`, `acknowledged`) per `alert_rule_id`, enforced by a partial unique index. |
| D5 | Event-time suppression (`window_end`). `W` = the rule's window or, when NULL, a configured default (1 h). A breach with `window_end ≥ suppressed_until` (inclusive) on a `new`/`escalated` alert issues one reminder and extends `suppressed_until`; acknowledged alerts are never reminded. No escalation. |
| D6 | No automatic resolution. |
| D7 | Severity `warning` only; breach and consecutive-breach counts recorded. |
| D8 | One PostgreSQL transaction per event; tenant from the validated event set first; matching enabled rules locked `FOR NO KEY UPDATE` in id order; per-rule watermark (`last_window_start`): an equal or older window is a no-op. Offsets committed only after the database commit. At-least-once delivery with idempotent persistence. |
| D9 | Rules are read from PostgreSQL in the event transaction; no Redis cache. |
| D10 | PostgreSQL is authoritative for deduplication, suppression and watermark state. |
| D11 | Transactional `alert_event_outbox` and a relay (`fddp_alert_relay`) publishing the existing `AlertTriggeredEvent` to `alerts.triggered` (acks=all, key = hex SHA-256 of `lower(tenant):lower(model_id)`). Event ids are UUIDv5 of (alert, kind, window): distinct per reminder interval, stable across retries. A reminder is status NEW with the same `alert_id`. |
| D12 | Compliance audit records `alert.created` and `alert.reminder_issued` through `packages/audit`, system principal `alert-engine`, in the same transaction; evidence-only updates are not audited; payloads carry no tenant-defined text. |
| D13 | Evaluator as `fddp_app`; relay as the new fail-closed `fddp_alert_relay` (outbox `SELECT`, delivery-column `UPDATE`). |
| D14 | Migration `0019_alert_engine_state.sql`, additive, developed on top of `0001`–`0018`; **not approved for deployment** at the time. *(Update: approved for deployment (owner, 2026-12-10; see the "Deployment approval" table in `packages/db-schema/README.md`).)* |
| D15 | Invalid records and permanent processing errors (SQLSTATE class 22, 23514, 42501; audit rejections) are quarantined in append-only `alert_engine_quarantine` before their offset is committed; everything else is retried indefinitely and never quarantined. |
| D16 | A disabled rule is not evaluated and its open alert stays open; a changed rule applies to the next event (trigger values kept on the alert); evaluation state cascades on rule delete; a rule with alerts still returns 409. |
| D17 | Deprecated model versions are evaluated. |
| D18 | Real-broker checks AE-65 to AE-68 are completion gates; `kfake` results do not substitute. |

## Deviations from the EDD, ADR-0006 and the schema contracts

These are explicit and approved; neither EDD copy, ADR-0006 nor any
earlier ADR was edited.

| Source | Says | Task 19 does | Why |
|---|---|---|---|
| EDD §12 | The Alert Rule Service "evaluates rule definitions" | Evaluation lives in a separate worker | §11/§21 describe a separate engine; ADR-0007 D-7 made the service CRUD only |
| EDD §25 | No alert-engine directory | `workers/alert-engine` | §11 places the engine in the Compute plane alongside the workers |
| EDD §17.2, schema-contracts README | Five topics; stream workers → `alerts.triggered` | A sixth topic, `drift.metrics.computed`; the engine produces `alerts.triggered` | §11 STREAM→ALERTENGINE needs a measurement signal; no §17.2 topic carries drift scores |
| EDD §15, §21 | Rule cache and suppression/dedup keys in Redis | PostgreSQL only | Atomicity with the alert row; a TTL cache without invalidation could fire disabled rules |
| EDD §18 | Notification pool has a "Dedup/Suppression Filter" | The engine owns suppression; notification workers deduplicate deliveries by `event_id` | One owner for suppression |
| EDD §19 | Suppression expiry by an in-process scheduler | Expiry evaluated when the next measurement arrives (event time) | Deterministic replay; no wall-clock dependence |
| EDD §21 | Severity from magnitude and consecutive breaches; escalation re-dispatches | Severity `warning` only; no escalation | No formula is specified; deferred rather than invented |
| ADR-0006 | Audits configuration resources | Adds a system-generated `alert` resource | Owner decision D12 (FR-11 for alert lifecycle) |

## Guarantees and their limits

- **Delivery:** at-least-once with idempotent persistence on both topics.
  Not exactly-once. A republished window or a redelivered event is a no-op
  through the per-rule watermark; a re-published alert event carries the
  same `event_id`.
- **Ordering:** a model version's windows reach the engine in window-start
  order (ordering gate, synchronous production, one partition per model
  version). Notification events are not ordered across relay retries.
- **Audit immutability:** the existing platform guarantee — atomic with the
  change, append-only for runtime roles. Privileged database or
  object-storage administrators are outside it (no hash chain, no WORM).
  Real MinIO/Kafka delivery of audit records is a separate platform-level
  verification item.
- **Tenant isolation:** application-level. RLS trusts the caller-set
  `app.tenant_id`; `fddp_app` is shared; since r7 (migration `0021`)
  `alerts`, `alert_rule_evaluations` and `alert_event_outbox` have
  tenant-consistent foreign keys to their parents; the relay role reads every tenant's outbox payloads;
  TimescaleDB chunk exposure (ADR-0004, ADR-0005) is unchanged.
- **Error classification:** `audit.ErrWrite` drops the SQLSTATE, so every
  audit database failure is retried; a permanent fault there stalls the
  consumer visibly instead of quarantining.

## Consequences

- No alert fires end to end in a deployment until a baseline-statistics
  producer fills `baselines.computed_stats` (separate dependency).
  *Update (r8):* `workers/baseline-stats-worker` (ADR-0010) now fills it.
- Until the Notification Service and the Alerts API exist, alerts are
  published but not delivered, and cannot be acknowledged or resolved by
  users. *Update (2026-12-10):* the Notification Service exists and is
  verified (Task 20, NS-86 PASS), so alerts are delivered; the Alerts API
  still does not exist, so users cannot list, acknowledge or resolve them.
- A broker outage now stalls the stream worker's commit frontier (lag grows;
  metrics are still written), as a database outage already did.
- Migration `0019` depends on the position of `0018`, which awaits owner
  sign-off; neither is approved for deployment.
- `packages/audit/integration_test.go` (`TestIntegration_MigrationRunner`)
  was adjusted under a narrow, owner-approved exception: its post-`0015`
  apply count is now derived from the migration directory instead of being
  hard-coded to 3.

## Verification

Task 19's acceptance criteria AE-01 to AE-80 and their results are in the
Task 19 report. The real-Kafka gates AE-65 to AE-68 must pass on a real
broker before Task 19 is reported fully complete. *Update (2026-12-10):*
they pass (completion gate AE-55 PASS on a real broker in every run since
run #4, most recently run #10).
