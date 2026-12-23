# workers/alert-engine

**Status:** Implemented (Phase 3, Task 19) and **externally verified**:
the real-Kafka checks AE-65 to AE-68 pass on a real broker (completion
gate AE-55 PASS, most recently run #10). Design, decisions and EDD deviations:
[ADR-0008](../../docs/architecture/ADR-0008-alert-engine.md) (Accepted 2026-12-10) and
[the Task 19 decision addendum](../../docs/architecture/Task_19_Decision_Addendum.md).

**Task 22 (database hardening, migration `0024`, ADR-0012):** this service logs in as its own
database login, `fddp_alert_engine`, with only the privileges its code uses (it no longer uses the
shared `fddp_app`, which stays only for the pinned verification kits). The tenant identity
(`app.tenant_id`) is still caller-settable: the holder of `fddp_alert_engine`'s password can act as any
tenant on this service's tables until ADR-0005 candidate A (after the API Gateway).

**Task 31 (narrow the alert engine login, migration `0032`,
[ADR-0021](../../docs/architecture/ADR-0021-narrow-alert-engine-login.md); complete, owner 2026-12-20).**
`fddp_alert_engine` has no table privilege any more and this service no longer sets
`app.tenant_id`. Each step of an evaluation calls one `SECURITY DEFINER` function
(`alert_engine_rules`, `alert_engine_states`, `alert_engine_lock_open`, `alert_engine_alert_new`,
`alert_engine_alert_evidence`, `alert_engine_alert_reminder`, `alert_engine_state_upsert`,
`alert_engine_outbox_add`, `alert_engine_audit_add`, `alert_engine_quarantine_add`) that takes the
tenant from the stored rule or alert, in the same one transaction per event, with the same crash
points. Audit records are built and validated by `audit.Recorder.Prepare` and written through
`alert_engine_audit_add`. A stolen password can now only do this service's job, for any tenant.

**Task 39A (alert escalation, migration `0039`,
[ADR-0029](../../docs/architecture/ADR-0029-alert-escalation.md); complete, owner 2026-12-23).** A rule may say when
its alert becomes critical: `critical_threshold` and `critical_after` (breaches in a row). An open warning
alert then becomes `critical` and `escalated` once, with one notification at once, acknowledged or not.
Four more functions: `alert_engine_critical_settings`, `alert_engine_open_alert` (instead of
`alert_engine_lock_open`), `alert_engine_alert_new_critical` and `alert_engine_alert_escalate`. For
concept-drift rules a prediction day evaluated again counts once.

**Purpose (EDD §11, §19, §21):** the Alert Evaluation Engine. It evaluates
the drift measurements the stream worker publishes against enabled static
alert rules, maintains alerts with PostgreSQL-enforced deduplication and
event-time suppression, writes compliance audit records for alert creation
and reminders, and relays notification intent to `alerts.triggered` for the
future Notification Service.

```text
drift.metrics.computed ──► evaluator (group alert-engine, manual commits)
                             │ one PostgreSQL transaction per event, as fddp_alert_engine
                             │ (definer functions of 0032; tenant from the stored rows):
                             │   lock matching enabled rules (id order)
                             │   watermark → evaluate → alert insert/update
                             │   + audit_outbox (alert_engine_audit_add) + alert_event_outbox
                             │   + alert_rule_evaluations
                             ▼ commit offset after COMMIT
alert_event_outbox ──► relay (fddp_alert_relay) ──acks=all──► alerts.triggered
```

There is no HTTP or gRPC API, no RBAC check (no principal makes requests),
no Redis, no notification transport, no Alerts API, no dynamic thresholds,
no consecutive-breach rules, no evaluation of batch data-drift rows.

**Concept drift (Task 29, [ADR-0019](../../docs/architecture/ADR-0019-concept-drift-alerting.md); complete, owner 2026-12-19).**
A second loop, on the evaluator's connection, claims rows of
`concept_evaluation_queue` (migration `0030`; `concept_queue_claim`, `FOR
UPDATE SKIP LOCKED`) every `ALERT_ENGINE_CONCEPT_POLL_INTERVAL` (30 s) and
evaluates each queued concept target-day as a measurement event of its
tenant — window = the UTC day, measurements keyed by label and concept
metric — through the same transaction, rule locking, alert, audit and outbox
code. Differences from stream events: the rule watermark does not filter
(a day revised by late labels is evaluated again; within an open alert's
suppression it is evidence only, and the alert's window never moves back);
days older than `ALERT_ENGINE_CONCEPT_LOOKBACK_DAYS` (30) are finished
without evaluation; suppression comes from the rule in days or
`ALERT_ENGINE_DEFAULT_CONCEPT_SUPPRESSION` (7d). A permanent failure records
its reason on the row; a retryable one is retried after the claim expires
(10 minutes, at most 20 attempts). `ALERT_ENGINE_CONCEPT_ENABLED=false`
turns the loop off.

## Files

| File | Responsibility |
|---|---|
| `main.go` | Wiring, start-up checks (all fatal), signals, loop supervision |
| `config.go` | Environment variables, validation, fixed constants |
| `event.go` | `DriftMetricsComputedEvent` decoding and validation |
| `evaluate.go` | Pure logic: comparisons, suppression-window grammar, lifecycle decision |
| `uuid.go` | Deterministic UUIDv5 event ids (standard library) |
| `repository_pgx.go` | The evaluation transaction, audit records, outbox, quarantine, error classification |
| `consumer.go` | Evaluator poll loop: retries, quarantine, offset commits, shutdown |
| `relay.go` | Outbox relay |
| `kafka.go` | franz-go clients, topic creation, produce-error classes |
| `gen/` | Generated protobuf code (`gen/generate.sh`) |

## Behaviour

**Input.** Each record is a `DriftMetricsComputedEvent` (one window, or one
chunk of at most 1,000 measurements of a window). Tenant identity comes
only from `metadata.tenant_id`, validated as a UUID before any query; it
selects the rules (only rules the tenant owns match), and every write takes
the tenant from the stored rule or alert (Task 31). A record is
**invalid** — and quarantined — when it is undecodable or larger than
1 MiB, or has a non-UUID event, tenant or model-version id, a missing or
empty window, an unknown `computed_by`, bad chunk fields, no or more than
1,000 measurements, a metric other than `psi`, `ks`, `chi_squared`,
`js_divergence`, a non-finite value or one outside the metric's domain
(`psi`, `chi_squared` ≥ 0; `ks`, `js_divergence` in [0, 1]), a negative
`sample_count` or a duplicate (feature, metric). `computed_by = batch` is
valid and ignored (batch evaluation is deferred). A feature name longer
than 256 bytes can never match a rule and is ignored.

**Rules.** Enabled rules of the event's tenant and model version whose
`feature_name` and `metric_type` equal a measurement's exactly, read in the
event's transaction and locked `FOR NO KEY UPDATE` in id order (so
concurrent engines serialize per rule and a Task 18 PATCH/DELETE waits for
an in-flight evaluation; foreign-key checks are not blocked). No cache:
rule changes apply to the next event. Deprecated model versions are
evaluated. Duplicate identical rules each raise their own alert.

**Evaluation.** `gt`, `gte`, `lt`, `lte` against the rule's current
threshold. Per rule, `alert_rule_evaluations.last_window_start` is the
watermark: a measurement whose `window_start` is not after it is a no-op
(duplicate, republish or out-of-order window).

| Case | Effect |
|---|---|
| No breach | Watermark advances; consecutive count resets; an open alert stays open (no auto-resolve) |
| Breach, no open alert | New alert (`new`; `warning`, or `critical` when the breach is critical) with evidence and trigger values; `suppressed_until = window_end + W`; audit `alert.created`; outbox `new` |
| Critical breach, open `warning` alert (also suppressed or `acknowledged`) | Evidence; `critical`, `escalated`; `suppressed_until = window_end + W`; audit `alert.escalated`; outbox `escalated` |
| Other breach, open alert, `window_end < suppressed_until` | Evidence only (`last_*`, `breach_count`): no notification, no audit record |
| Other breach, open `new`/`escalated` alert, `window_end ≥ suppressed_until` (inclusive) | Evidence; reminder: `suppressed_until = window_end + W`; audit `alert.reminder_issued`; outbox `renotify` (the alert's severity and status, same `alert_id`, new deterministic `event_id`) |
| Other breach, `acknowledged` alert | Evidence only, never a reminder |

`W` is the rule's `suppression_window` or, when it is NULL,
`ALERT_ENGINE_DEFAULT_SUPPRESSION_WINDOW` (default `1h`). All times are
event time (window ends), so replay is deterministic. A breach is critical
when its value also breaches the rule's `critical_threshold` or it is at
least the `critical_after`-th in a row; without these settings severity
stays `warning`. An alert escalates once and never steps back; there is no
automatic resolution (users acknowledge and resolve through the alert-rule
service, Task 33). At most one open
alert per rule is enforced by the partial unique index of migration `0019`.

**Atomicity and delivery.** The alert row, evaluation state, audit record
(`packages/audit`, same transaction) and outbox row commit together or not
at all. The Kafka offset is committed only after `COMMIT`; redelivery is a
no-op through the watermark. **Delivery is at-least-once with idempotent
persistence, not exactly-once.**

**Failures.**

| Class | Examples | Action |
|---|---|---|
| Invalid record | see Input | Quarantined in `alert_engine_quarantine`, then committed |
| Permanent processing error | SQLSTATE class 22, 23514, 42501; `audit.ErrInvalidEvent` / `ErrTenantMismatch` (reason `audit_rejected`) | Rolled back, quarantined, logged at ERROR, committed. No alert is created. |
| Retryable | connection loss, timeouts, 40001, 40P01, 23503 (rule deleted concurrently), 23505 (open-alert race), `audit.ErrWrite`, broker errors | Backoff 1 s doubling to 30 s, indefinitely; the consumer stalls; nothing is committed. Never quarantined. |

If the quarantine insert fails, it is retried and the offset is not
committed. `audit.ErrWrite` does not carry the SQLSTATE, so every audit
database failure is retried; a permanent fault at the audit insert stalls
the consumer visibly rather than being quarantined.

**Relay.** One transaction per outbox row: lock the next deliverable row
(`ORDER BY attempts, seq FOR UPDATE SKIP LOCKED`), verify the payload,
produce it to `alerts.triggered` (acks=all, key = hex SHA-256 of
`lower(tenant):lower(model_id)`, `trace_id` header), mark it published only
after the acknowledgement. A crash between the acknowledgement and the
mark republishes the same `event_id`; consumers deduplicate on it. A row
that can never be delivered (undecodable payload, record rejected by the
broker) is quarantined in place; other failures increment `attempts` and
the relay backs off. Rows that keep failing move behind newer rows, so
order across retries is not guaranteed. Evaluation never waits for the
relay.

**Shutdown.** On SIGINT/SIGTERM the evaluator stops polling, lets the
in-flight transaction commit or roll back, commits the offsets of done
records and leaves the group; a record still being retried stays
uncommitted. The relay finishes or rolls back its row. 30 s budget.

**Resources.** At most `ALERT_ENGINE_MAX_POLL_RECORDS` records per poll,
16 MiB fetch buffers (2 MiB per partition), one event's rules in memory, 4
connections per pool. No throughput or latency target is asserted.

## Compliance audit (FR-11, owner decision D12)

`alert.created`, `alert.escalated` and `alert.reminder_issued` are recorded through
`packages/audit` with principal `NewSystemPrincipal(<tenant>, "alert-engine")`
(actor type `system`), the measurement's trace id, and payloads without
tenant-defined text. Evidence-only updates are not audited. The guarantee
is the platform's existing one: atomic with the change, append-only for
runtime roles (`fddp_alert_engine` can only add its own three actions, through
`alert_engine_audit_add`;
`audit_log_pointers` is append-only). **Privileged database or
object-storage administrators are outside the guarantee** (no hash chain,
no WORM). Delivery of audit records to object storage and `audit.events`
on real MinIO/Kafka is a separate platform-level verification item, not
yet run.

## Configuration

| Variable | Default | Valid |
|---|---|---|
| `KAFKA_BOOTSTRAP_SERVERS` | `localhost:9092` | comma-separated, non-empty |
| `KAFKA_OPERATION_TIMEOUT` | `10s` | 1s–10m (pings, commits, produce) |
| `POSTGRES_HOST` / `_PORT` / `_DB` | `localhost` / `5432` / `fddp` | evaluator and relay database |
| `POSTGRES_USER` / `POSTGRES_PASSWORD` | `fddp_alert_engine` / — | evaluator role |
| `ALERT_RELAY_POSTGRES_USER` / `ALERT_RELAY_POSTGRES_PASSWORD` | `fddp_alert_relay` / — | relay role |
| `ALERT_ENGINE_EVALUATOR_ENABLED` | `true` | boolean |
| `ALERT_ENGINE_RELAY_ENABLED` | `true` | boolean; at least one loop enabled |
| `ALERT_ENGINE_DEFAULT_SUPPRESSION_WINDOW` | `1h` | `<n>m` (5–10080, multiple of 5) or `<n>h` (1–168) |
| `DB_OPERATION_TIMEOUT` | `10s` | 1s–10m (one evaluation transaction) |
| `ALERT_ENGINE_MAX_POLL_RECORDS` | `100` | 1–10000 |
| `ALERT_RELAY_POLL_INTERVAL` | `1s` | 10ms–1m |
| `ALERTS_TOPIC_PARTITIONS` / `_REPLICATION_FACTOR` | `6` / `1` | only when `alerts.triggered` is created |

Fixed: topics `drift.metrics.computed` (consumed; created by the stream
worker) and `alerts.triggered` (produced; created if missing, never
reconfigured), group `alert-engine`, severity `warning`. Invalid values are
all reported at once and stop the engine. Passwords never appear in logs or
errors.

## Logging

JSON (`log/slog`) to stdout. Events: `worker_started`, `topic_created`,
`measurement_evaluated` (per-rule outcome counts), `measurement_ignored`,
`measurement_rejected`, `record_quarantined`, `transient_failure` (stages
`fetch`, `evaluate`, `quarantine`, `publish`, `relay`), `commit_failed`,
`alert_event_published`, `outbox_row_quarantined`, `shutdown`. Records are
identified by topic, partition, offset, event id, tenant id, model version
id and window start. Feature names, measurement values, payloads,
passwords and DSNs are never logged.

## Limitations

- The stream worker only computes windows against baselines whose
  `computed_stats` is filled; since r8 `workers/baseline-stats-worker`
  (ADR-0010) fills them, so the full path from predictions to alerts exists.
- The Notification Service (Task 20) consumes `alerts.triggered` and
  delivers alerts. An alert stays open, and its reminders repeat once per
  suppression window, until a user acknowledges or resolves it.
- Since Task 31, `fddp_alert_engine` reaches data only through its definer
  functions, which take the tenant from the stored rule or alert; its
  password still allows this service's job for any tenant. The relay role
  reads every tenant's outbox payloads. Since r7 (migration `0021`) the database does enforce that an
  alert's tenant equals its rule's (composite foreign key).
- `chi_squared` grows with sample size; static thresholds on it behave
  differently for different traffic volumes.
- Migrations `0018` and `0019` are approved for deployment (owner,
  2026-12-10; see `packages/db-schema/README.md` "Deployment approval");
  nothing has been deployed.

## Running locally

```bash
make dev-up                                 # Kafka, PostgreSQL (Task 3)
bash packages/db-schema/migrate.sh          # OLTP schema, including 0019 (local only)
psql ... -c "ALTER ROLE fddp_alert_relay PASSWORD 'fddp_alert_relay_local_only'"
cd workers/alert-engine
POSTGRES_PASSWORD=... ALERT_RELAY_POSTGRES_PASSWORD=... go run .
```

## Tests

```bash
cd workers/alert-engine
go test -count=1 -race ./...
```

Unit tests need nothing. Integration tests **skip** unless PostgreSQL is
reachable (`POSTGRES_*` as `fddp_alert_engine` on a database with `0001`–`0019`;
`POSTGRES_ADMIN_USER`/`_PASSWORD` for the owner; the relay password in
`ALERT_ENGINE_TEST_RELAY_PASSWORD`, default the local placeholder) and
`psql` is on `PATH` (migration-runner tests). Migration tests use scratch
databases. Kafka tests use franz-go's in-process `kfake` — **not a real
broker**; the real-broker checks AE-65 to AE-68 are run separately and are
required before Task 19 is complete.
