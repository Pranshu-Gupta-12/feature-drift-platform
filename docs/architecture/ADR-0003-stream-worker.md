# ADR-0003: Stream Worker Pool — Go Consumer with a Python Drift-Engine Bridge

**Status:** Accepted
**Date:** Phase 2, Task 16
**Deciders:** Platform owner (approved the Task 16 architecture contract), Lead Architect (proposed options)

## Context

EDD §18 and §20 call for a stream worker pool that consumes
`predictions.raw`, aggregates 5-minute tumbling windows and computes
near-real-time drift scores into the time-series store (`drift_metrics`,
§15.3). EDD §26 puts stream workers in **Go** and the drift computation in
**Python**, and requires that the stream and batch paths share one
implementation of the detectors. Task 15 delivered that implementation as
the frozen, pure library `packages/drift-engine` (`compute(window_data,
baseline_stats, DetectorConfig())`).

The EDD leaves open how a Go worker calls a Python library, which
streaming framework to use, where window state lives, what happens to
undecodable records, and how the time-series schema is created.

## Decision

### 1. Go worker + long-lived Python child process (the bridge)

`workers/stream-worker` is a Go module. It starts **one long-lived Python
child process** running `bridge/drift_bridge.py`, which imports the frozen
`drift_engine` and calls `compute(..., DetectorConfig())`. They talk
**NDJSON over stdin/stdout**: a start-up handshake
(`{"ready":true,"format_version":1}`), then one request and one response
at a time, with string request ids.

- Numeric values are written with Go's shortest round-trip formatting
  (`strconv.FormatFloat(v,'g',-1,64)`, with `.0` appended when that form
  has no `.`/exponent so `-0` stays a float) and NaN/±Inf as the strings
  `"NaN"`/`"Infinity"`/`"-Infinity"`. The bridge converts **only numeric
  window values** to `float`; the baseline is parsed with plain
  `json.loads`, so its integer counts stay integers (the engine rejects
  float counts). Bit-exact round-trips are tested.
- The bridge filters window features that the baseline lacks
  (`no_baseline_feature`) or whose kind does not match it
  (`type_mismatch`), calls `compute`, and returns `DriftReport.to_dict()`
  plus the exclusions. Errors return `{type, message}`; messages never
  contain feature values.

Rejected alternatives:

- **HTTP or gRPC drift-engine service.** Adds a network hop, a deployable
  service with its own scaling, health checks and auth for an internal
  pure function, and EDD §26's "isolated service" only requires process
  isolation, which the child process gives. No new API surface is
  introduced.
- **A Python stream worker.** EDD §26 assigns stream workers to Go; Kafka
  group handling, the commit frontier and the TSDB writes would be a
  second implementation of what the Go workers (Tasks 12–13) already do.
- **Reimplementing the detectors in Go.** Forbidden: two implementations
  could silently diverge (EDD §20). The worker contains no PSI, KS,
  χ², Jensen-Shannon or binning code.

### 2. franz-go consumer, not Kafka Streams or Flink

The worker uses **franz-go** (the client of Tasks 12–13): consumer group
`drift-stream` (§17.2), manual commits only, `BlockRebalanceOnPoll`,
reset to earliest for a new group. Kafka Streams is JVM-only, and Flink
would add a cluster, a state backend and a deployment model the platform
does not otherwise have, for a single 5-minute tumbling aggregation per
key. Neither is used.

### 3. In-memory window state, rebuilt by replay; the commit frontier

Windows (`floor(occurred_at, 5 min)` UTC, end exclusive, per tenant and
model version) hold raw values **in memory only** — no Redis, no
external state store. Durability comes from Kafka: an offset is committed
only when every record below it is in a terminal handled state, so a
crash or rebalance loses only uncommitted work, which the next owner
re-reads.

The **commit frontier** of a partition is the first offset not yet in a
terminal handled state:

```text
min( lowest offset in any OPEN or CLOSING window,
     offset of a poison record,
     one past the highest record received )
```

Terminal: PERSISTED, COMPLETED_EMPTY, ALREADY_PERSISTED, SKIPPED,
FAILED_PERMANENT, and records dropped as late or future. A window becomes
terminal before the frontier is next computed.

**R1 replay vs live.** `replay_end` is the log-end offset at assignment.
Records below it are replay records: never dropped as late or future,
and no window of the partition closes until the worker has caught up to
`replay_end`. After that, records are live: a record whose window's close
time (`end + WINDOW_GRACE_PERIOD`) has passed is dropped as late, and one
with `occurred_at > now + grace` as future (both logged, aggregated,
terminal).

**R2 idempotent persistence.** Each window is written in one TSDB
transaction: `SET LOCAL app.tenant_id`, `pg_advisory_xact_lock` on a
deterministic 64-bit key of (tenant, version, window start), a check for
existing `computed_by='stream'` rows of the window (→ ALREADY_PERSISTED,
write nothing), the upserts, `COMMIT`. A replay therefore never
duplicates or partially overwrites a persisted window, even if the
baseline changed in between. (A pre-check runs before the baseline lookup
and bridge call to avoid needless recomputation; the in-transaction check
is authoritative.)

**R3 shutdown/revoke.** Stop polling, flush closable windows, commit,
drop open windows without committing (30 s budget). Lost partitions are
dropped without flushing or committing.

### 4. R4 — no dead-letter queue

There is **no DLQ**. A record that cannot be decoded (malformed protobuf,
missing/invalid `tenant_id`, `model_version_id` or `occurred_at`) is a
poison record: the worker logs its coordinates only, never commits at or
past its offset, and exits non-zero so the failure is loud and the
record is retried after a fix rather than silently skipped. Windows that
can never be computed (no baseline with `computed_stats`, an engine
error, more values per feature than the engine's limit) are **SKIPPED**:
logged, no metrics, frontier advances.

### 5. R5 — bounded bridge failures, unbounded database failures

A bridge timeout, EOF, crash, malformed response or protocol error kills
and restarts the Python process and retries the same window. After
`BRIDGE_MAX_ATTEMPTS` (default 5) failed attempts the window is
**FAILED_PERMANENT** (no metrics, `window_failed_permanent`, frontier
advances), so one window that crashes the engine cannot stall a partition
forever. A failed handshake (start-up or restart) is fatal. Database
failures are **not** bounded: they are transient, back off (1 s doubling to
30 s) and keep blocking the frontier, because the database coming back
must not lose data.

### 6. R7 — time-only hypertable

`packages/db-schema/timeseries/` holds the TSDB schema, separate from
the OLTP migrations: `0001_create_drift_metrics.sql` (table, constraints,
`fddp_metrics_app` with SELECT/INSERT/UPDATE and no DELETE, RLS on
`app.tenant_id`; since Task 22, `timeseries/0004` and ADR-0012, the writer
has no table privilege and uses three tenant-checking `SECURITY DEFINER`
functions instead) and `0002_enable_hypertable.sql`
(`create_hypertable('drift_metrics', 'window_start')` — **time
partitioning only**, no space partitioning by tenant). Chunk sizing,
compression and retention are deliberately not configured yet. The
writer's SQL is identical on a plain table and a hypertable.

### 7. Dependency on baseline statistics

The worker reads `baselines.computed_stats` under RLS as `fddp_app`:
newest baseline of the model version with `computed_stats IS NOT NULL`,
`ORDER BY created_at DESC, id DESC`, no cache. **Nothing in the platform
yet fills `computed_stats`** (Task 14 creates baselines with it `NULL`; a
baseline-statistics producer is a later task). Until one exists, every
window is SKIPPED with reason `no_baseline` and no `drift_metrics` rows are
written. This is expected and logged, not an error.

> **r8 update:** `workers/baseline-stats-worker` (ADR-0010) now fills
> `computed_stats` for static baselines; the selection above is
> unchanged.

## Consequences

- §25's tree gains `workers/stream-worker/go.mod`;
  `tools/verify-structure.sh` allows it. The worker keeps its own
  generated protobuf code, like `workers/archival-worker`.
- Window state is bounded by `STREAM_MAX_BUFFERED_VALUES` (fetching of
  caught-up partitions is paused at the cap and resumed below it).
  Partitions still replaying are not paused — their windows cannot close
  until replay finishes, so pausing them would deadlock — so the cap is
  not enforced during replay catch-up.
- A future-dated replay record holds its window open until that window's
  close time.
- Backpressure pauses or a slow flush can make live records late; they
  are dropped and logged (`late_events`).
- Offsets are assumed contiguous (Task 12's producer is
  non-transactional and the topic is not compacted).
- Stream rows are `computed_by='stream'`; batch rows (a later task) use
  `'batch'` in the same table without conflicting.
