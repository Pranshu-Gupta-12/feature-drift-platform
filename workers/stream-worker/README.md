# workers/stream-worker

**Status:** Implemented (Phase 2, Task 16). Design and rejected
alternatives: [ADR-0003](../../docs/architecture/ADR-0003-stream-worker.md).
Measurement-event publication added by Task 19
([ADR-0008](../../docs/architecture/ADR-0008-alert-engine.md), Accepted 2026-12-10).

**Task 22 (database hardening, migration `0024`, ADR-0012):** this service logs in as its own
database login, `fddp_stream`, with only the privileges its code uses (it no longer uses the
shared `fddp_app`, which stays only for the pinned verification kits). The tenant identity
(`app.tenant_id`) is still caller-settable: the holder of `fddp_stream`'s password can act as any
tenant on this service's tables until ADR-0005 candidate A (after the API Gateway).

**Task 30 (narrow worker logins, migration `0031`, ADR-0020; complete, owner 2026-12-20):** `fddp_stream`
has no table privilege: the baseline selection is the definer function `stream_latest_baseline(tenant,
model version)`, which returns the newest baseline with statistics of that tenant's version (id and
statistics only).

**Purpose (EDD §18, §20):** consumes `predictions.raw`, aggregates
5-minute tumbling windows per (tenant, model version), computes drift
with the frozen Python drift engine (`packages/drift-engine`, Task 15)
and writes the results to TimescaleDB `drift_metrics` (§15.3).

```text
predictions.raw ──► Go worker (group drift-stream, manual commits)
                     │ decode PredictionEvent → 5-min UTC windows (in memory)
                     │ on close: baseline (PostgreSQL, RLS as fddp_stream)
                     │           ──NDJSON──► Python bridge → drift_engine.compute(..., DetectorConfig())
                     │           one TSDB transaction per window (fddp_metrics_app, stream functions)
                     │ then publish DriftMetricsComputedEvent ──► drift.metrics.computed (Task 19)
                     ▼ commit frontier
```

There is no HTTP or gRPC API, no Redis state, no Kafka Streams/Flink, no
DLQ and no prediction-drift computation. The worker does not evaluate
alert rules: it publishes each persisted window's measurements for the
Alert Engine (`workers/alert-engine`, Task 19). The worker never
computes PSI, KS, χ², Jensen-Shannon or bins itself: every metric comes
from `drift_engine.compute`.

## Files

| File | Responsibility |
|---|---|
| `main.go` | Wiring and start-up checks (all fatal): config, PostgreSQL, TimescaleDB, bridge handshake, Kafka |
| `config.go` | Environment variables, validation, fixed constants |
| `event.go` | PredictionEvent decoding and validation, value mapping, window alignment |
| `window.go` | Pure state machine: windows, R1 replay/live, close rule, commit frontier, backpressure bookkeeping |
| `consumer.go` | Poll loop, flush pipeline, commits, rebalance callbacks, shutdown, franz-go wiring |
| `baseline_store.go` | Baseline selection from PostgreSQL under RLS |
| `bridge.go` | Supervises the Python child process; NDJSON protocol |
| `bridge/drift_bridge.py` | The Python side of the bridge |
| `metrics_writer.go` | Atomic per-window writes to `drift_metrics`; read-back of a persisted window (Task 19) |
| `publisher.go` | Task 19: deterministic chunking, measurement-event publication, ordering gate, `drift.metrics.computed` creation |
| `gen/` | Generated protobuf code (`gen/generate.sh`): `PredictionEvent` (consumed, Tasks 12–13) and `DriftMetricsComputedEvent` (published, Task 19) |

## Behaviour

**Decoding.** Tenant identity comes only from
`PredictionEvent.metadata.tenant_id`. A record with malformed protobuf, or
a missing or invalid `tenant_id`, `model_version_id` or `occurred_at`, is a
**poison record**: its partition and offset are logged (`poison_record`),
nothing at or past it is committed, and the worker exits non-zero. There
is no DLQ.

**Feature values.** Numeric → float64, categorical → string, boolean →
bool (the engine treats booleans as the categories `"true"`/`"false"`).
Embeddings and unset values are excluded (`feature_excluded`, reason
`unsupported_kind`). A feature that appears with more than one kind in a
window is excluded (`mixed_kinds`). Prediction outputs are not features
and are ignored.

**Windows.** `window_start = floor(occurred_at, 5 min)` in UTC, end
exclusive, keyed by (tenant, model version, window start). A window
closes when the wall clock reaches `window_end + WINDOW_GRACE_PERIOD`
**and** its partition has caught up with replay (checked about every
second).

**Replay vs live (R1).** `replay_end` is the partition's log-end offset at
assignment. Records below it are never dropped as late or future, and no
window of the partition closes before the worker has read through
`replay_end`. Live records are dropped as **late** when their window's
close time has passed and as **future** when `occurred_at > now + grace`;
both are logged in aggregate (`late_events`, `future_event`).

**Flush, per closing window:**

1. A window holding more than the engine's 1,000,000 values for one
   feature → SKIPPED.
2. A `computed_by='stream'` row for the window already exists →
   ALREADY_PERSISTED (R2).
3. Baseline: newest `baselines` row of the model version with
   `computed_stats IS NOT NULL`, `ORDER BY created_at DESC, id DESC`, read
   under RLS with `SET LOCAL app.tenant_id`, never cached. None →
   SKIPPED (`no_baseline`).
4. Bridge → `drift_engine.compute(window, baseline, DetectorConfig())`.
   An engine error (e.g. malformed baseline) → SKIPPED.
5. Rows: one per `ok` result of `psi`, `ks`, `chi_squared`,
   `js_divergence`; `value` = the statistic, `sample_count` = the
   feature's usable window count, `computed_by='stream'`. No row for
   `insufficient_data`, no p-values, no baseline id. No rows →
   COMPLETED_EMPTY.
6. One transaction: `BEGIN`; `SET LOCAL app.tenant_id`;
   `pg_advisory_xact_lock(<64-bit window key>)`; the R2 check again; the
   upserts (`ON CONFLICT … DO UPDATE` of `window_end`, `value`,
   `sample_count` only); `COMMIT`.
7. Publication (Task 19, below), then PERSISTED (`window_flushed`). An
   ALREADY_PERSISTED window (step 2, or the R2 check inside step 6) is
   published too, from its rows read back from TimescaleDB, before it
   becomes terminal (`window_already_persisted`).

**Measurement-event publication (Task 19, ADR-0008).** After the window's
transaction commits — never before — the worker publishes the window's
stored measurements as `DriftMetricsComputedEvent` records
(`packages/schema-contracts/events/v1/drift_metrics_computed_event.proto`)
on `drift.metrics.computed`, and only then makes the window terminal:

- *Content.* Exactly the rows of the window: the rows just committed, or,
  for an already-persisted window, the `computed_by='stream'` rows read
  back in a read-only tenant transaction. A persisted window is never
  recomputed for publication.
- *Chunking.* Rows are sorted by (feature, metric) and split into chunks
  of at most 1,000 measurements; each (feature, metric) pair is in exactly
  one chunk. `event_id` is a UUIDv5 of (tenant, model version,
  window_start, `stream`, chunk index/count), so a republished window
  carries the same ids and bytes.
- *Key.* Lowercase hex SHA-256 of `lower(tenant):lower(model_version)` —
  the ingestion convention, so one model version maps to one partition.
  The trace id travels in the payload and the `trace_id` header.
- *Delivery.* Each chunk is produced synchronously, acks=all, bounded by
  `PUBLISH_TIMEOUT`, in index order. A transient failure keeps the window
  CLOSING — so the frontier does not pass it — and retries it with the
  database backoff (stage `publish`); the retry takes the read-back path.
  A permanent failure (authorization, invalid topic, record rejected) is
  fatal like a bridge failure (`publication_failed_permanent`, shutdown
  reason `publish_fatal`): nothing is committed past the window. A crash
  between the metrics commit and publication therefore replays the window,
  which is then published from the stored rows. Delivery is at-least-once;
  the Alert Engine is idempotent.
- *Ordering gate.* A window is not published while an earlier,
  unfinished (non-terminal) window of the same partition, tenant and model
  version exists (`publication_deferred`); it is retried when the earlier
  window can next make progress. Terminal windows that need no event
  (SKIPPED, COMPLETED_EMPTY, FAILED_PERMANENT) never block. Together with
  synchronous production and the key, the Alert Engine receives a model
  version's windows in window-start order, so its per-rule watermark never
  discards a window it has not evaluated.
- *Topic.* Created at start-up if missing (`DRIFT_METRICS_TOPIC_*`), never
  reconfigured.

**Commit frontier.** Per partition, the first offset whose record is not
yet in a terminal state (a persisted window is terminal only once its
events are published) (PERSISTED, COMPLETED_EMPTY, ALREADY_PERSISTED,
SKIPPED, FAILED_PERMANENT, dropped late/future). OPEN and CLOSING
windows, a poison record and offsets not yet received block it. A failed
commit is logged (`commit_failed`) and retried on the next cycle.

**Failures.**

- Bridge timeout, EOF, crash, malformed response or protocol error: the
  Python process is killed and restarted (`bridge_restarted`) and the same
  window is retried; after `BRIDGE_MAX_ATTEMPTS` failures the window is
  FAILED_PERMANENT (`window_failed_permanent`, no metrics) (R5).
- A failed bridge handshake, at start-up or on restart, is fatal.
- Database errors are transient and unbounded: the window stays CLOSING,
  blocks the frontier and is retried with backoff (1 s doubling to 30 s).
  Transient publication failures behave the same way; permanent ones are
  fatal (above).

**Shutdown and rebalance (R3).** On SIGINT/SIGTERM or revocation: stop
polling, flush closable windows, commit, drop open windows without
committing (30 s budget). Lost partitions are dropped without committing.

**Backpressure.** At `STREAM_MAX_BUFFERED_VALUES` buffered values the
worker pauses fetching on caught-up partitions and resumes once flushes
bring it below the cap. Partitions still replaying are never paused
(their windows cannot close yet, so pausing them would deadlock); the cap
is therefore not enforced during replay catch-up.

## Configuration

| Variable | Default | Valid |
|---|---|---|
| `KAFKA_BOOTSTRAP_SERVERS` | `localhost:9092` | comma-separated, non-empty |
| `KAFKA_OPERATION_TIMEOUT` | `10s` | 1s–10m (commits, offset lookups) |
| `POSTGRES_HOST` / `_PORT` / `_USER` / `_DB` / `_PASSWORD` | `localhost` / `5432` / `fddp_stream` / `fddp` / — | OLTP database (baselines) |
| `TIMESCALE_HOST` / `_PORT` / `_USER` / `_DB` / `_PASSWORD` | `localhost` / `5433` / `fddp_metrics_app` / `fddp_metrics` / — | metrics database |
| `WINDOW_GRACE_PERIOD` | `30s` | 0 ≤ g < 5m |
| `DB_OPERATION_TIMEOUT` | `10s` | 1s–10m |
| `BRIDGE_PYTHON` | `python3` | executable on `PATH`, Python ≥ 3.12 with `drift_engine` installed |
| `BRIDGE_SCRIPT` | `bridge/drift_bridge.py` | readable file |
| `BRIDGE_REQUEST_TIMEOUT` | `60s` | 1s–10m |
| `BRIDGE_MAX_ATTEMPTS` | `5` | 1–100 |
| `STREAM_MAX_BUFFERED_VALUES` | `10000000` | ≥ 1 |
| `PUBLISH_TIMEOUT` | `10s` | 1s–10m (one chunk's produce) |
| `DRIFT_METRICS_TOPIC_PARTITIONS` | `6` | 1–1000 (only when the topic is created) |
| `DRIFT_METRICS_TOPIC_REPLICATION_FACTOR` | `1` | 1–32 (only when the topic is created) |

Fixed: topics `predictions.raw` (consumed) and `drift.metrics.computed`
(published), group `drift-stream`, 5-minute windows, `computed_by = stream`,
1,000 measurements per event, 30 s shutdown budget. Invalid values are all
reported at once and stop the worker. Passwords never appear in logs or
errors.

## Logging

JSON (`log/slog`) to stdout. Window events carry `tenant_id`,
`model_version_id`, `window_start`, `partition`, `offset_min`/`offset_max`
and `trace_id`; poison records carry `partition` and `offset`. Events:
`worker_started`, `bridge_started`, `bridge_restarted`, `shutdown`,
`window_flushed`, `window_completed_empty`, `window_already_persisted`,
`window_skipped`, `window_failed_permanent`, `feature_excluded`,
`late_events`, `future_event`, `poison_record`, `transient_failure`,
`commit_failed`, `backpressure_paused`, `backpressure_resumed`,
`topic_created`, `publication_deferred`, `publication_failed_permanent`
(window events carry `published_chunks`). Raw feature
values, categories, baseline contents, passwords and DSNs are never
logged; the bridge's stderr is discarded after the handshake.

## Running locally

```bash
make dev-up                                   # Kafka, PostgreSQL, TimescaleDB (Task 3)
bash packages/db-schema/migrate.sh            # OLTP schema
bash packages/db-schema/timeseries/migrate.sh # drift_metrics (needs TimescaleDB for 0002)
pip install packages/drift-engine             # into the Python that BRIDGE_PYTHON names
cd workers/stream-worker
POSTGRES_PASSWORD=... TIMESCALE_PASSWORD=... go run .
```

**Prerequisite — baseline statistics.** Windows are computed only against
baselines whose `computed_stats` is filled. Nothing in the platform fills
it yet (Task 14 creates baselines with `computed_stats = NULL`), so until a
baseline-statistics producer exists every window is SKIPPED with reason
`no_baseline` and no metrics are written.

## Tests

```bash
cd workers/stream-worker
go test -count=1 ./...
```

Unit tests need nothing. Integration tests **skip** unless their
dependency is reachable:

- `STREAM_WORKER_TEST_PYTHON` — a Python ≥ 3.12 with `drift_engine`
  (default `python3`): bridge tests and end-to-end tests.
- `POSTGRES_*` — OLTP database with migrations 0001–0015, as `fddp_stream`:
  baseline-store and end-to-end tests.
- `TIMESCALE_*` — metrics database with `timeseries/0001`–`0004` applied, as
  `fddp_metrics_app`: metrics-writer and end-to-end tests (it reaches
  `drift_metrics` only through the stream functions since Task 22).
  `TIMESCALE_OWNER_*` (default user `fddp_dev`) reads stored rows and runs
  the table-constraint tests.
- `POSTGRES_SERVICE_USER` / `_PASSWORD` (default `fddp_stream`): the
  baseline store under test (Task 22); fixtures keep `POSTGRES_*`.

The end-to-end tests use franz-go's in-process `kfake` cluster, not a real
Kafka broker. Publication against a real broker (topic creation, acks=all,
advertised listeners) is the Task 19 completion gate AE-65 and is run
outside this test suite.
