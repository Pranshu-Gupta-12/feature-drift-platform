# workers/archival-worker

**Status:** Implemented (Task 13, Phase 1 per EDD §33). See
[ADR-0002](../../docs/architecture/ADR-0002-archival-worker.md) for why
this worker exists as a separate directory.

**Task 27 (ADR-0017 Accepted; complete, owner 2026-12-19):** with `ARCHIVE_SOURCE=ground_truth` the same
worker archives delayed labels instead: topic `ground_truth.raw`, consumer group
`archive-ground-truth`, `GroundTruthEvent` rows (`event_id`, `tenant_id`, `trace_id`,
`occurred_at` = arrival, `model_id`, `model_version_id`, `prediction_event_id`, `labels`,
`has_observed_at`, `observed_at`, Kafka coordinates, `event_protobuf`) under
`ground_truth/tenant_id=<tenant>/date=<arrival date>/ground_truth.raw-p…parquet`. Ordering,
commits, tenant isolation and the retention purge are unchanged, and each mode lists and deletes
only its own root. Default `ARCHIVE_SOURCE=predictions` (unchanged behaviour); a deployment runs one
instance per mode.

**Purpose (EDD §14, §17.2, §15/§26, §27.3, §18):** Consumes validated
`PredictionEvent` protobufs from Kafka `predictions.raw` (produced by
`apps/ingestion-service`, Task 12) and archives them as Parquet files in
S3-compatible object storage — the raw archive that later batch,
backfill and export work (FR-14/FR-15) will read. It has no HTTP API.

```text
POST /v1/predictions → ingestion-service → predictions.raw
  → archival-worker (consumer group "archive") → Parquet → S3 / MinIO
```

## Kafka

- **Topic:** `predictions.raw` (fixed; owned and provisioned by Task 12 —
  this worker never creates or alters it).
- **Consumer group:** `archive` (fixed, EDD §17.2).
- Manual offset commits only (`DisableAutoCommit`); rebalances are
  processed between polls. A brand-new group starts at the earliest
  offset so nothing produced before the first start is skipped.
- Every Kafka call is bounded: polls by an internal wait (≤ 1s), commits
  and the startup reachability check by `KAFKA_OPERATION_TIMEOUT`.

## Offset commit semantics — at-least-once

The only order ever used is:

```text
decode → buffer → flush → successful upload → commit
```

Per partition, the worker commits the lowest first-offset of any buffer
not yet uploaded (or the next offset if none remain). An offset is
therefore committed only once **every** record below it in that
partition is durably in object storage. Committing before uploading is
impossible by construction (and covered by tests that fail if it is
attempted).

The guarantee is **at-least-once + deterministic archive objects**, not
exactly-once: after a crash between upload and commit, records are
re-read and re-archived. Every row carries `kafka_partition` and
`kafka_offset` so readers can de-duplicate by `(kafka_partition,
kafka_offset)` or by `event_id`.

## Buffering and flushing

Events are grouped into buffers keyed by **(tenant_id, occurred_at date,
Kafka partition)**. A buffer is flushed when either threshold is hit:

| Trigger | Variable | Default |
|---|---|---|
| Size | `ARCHIVE_FLUSH_MAX_EVENTS` | `10000` events (1–1,000,000) |
| Memory cap (r7) | `ARCHIVE_MAX_BUFFERED_EVENTS` | `100000` events across all buffers (1–10,000,000); reaching it flushes every buffer |
| Time | `ARCHIVE_FLUSH_INTERVAL` | `60s` since the buffer's first event (1s–24h) |

Grouping by partition as well as tenant/date makes each file a
well-defined slice of one partition, which is what makes object names
deterministic and commits computable. (Task 12 keys records by
`hash(tenant_id, model_id)`, so a tenant's model always lands on one
partition.)

## Object layout and deterministic naming

```text
tenant_id=<tenant_uuid>/date=<YYYY-MM-DD>/predictions.raw-p<partition:5>-<first_offset:20>-<last_offset:20>.parquet
```

e.g. `tenant_id=1111…/date=2026-10-04/predictions.raw-p00003-00000000000000000010-00000000000000000019.parquet`

- `tenant_id` comes **only** from `PredictionEvent.metadata.tenant_id`
  (set server-side by Task 12 from the authenticated principal) — never
  from configuration, Kafka metadata or any client. It must be a
  canonical UUID; it is lower-cased.
- `date` comes **only** from `metadata.occurred_at`, in UTC — never from
  the archive time.
- Both components are validated immediately before the key is built:
  no `/`, `..`, absolute paths or other characters can reach a key.
- The name depends only on tenant, date, partition and the first/last
  offsets in the file — never on the clock or randomness. Re-archiving
  the same records as the same archival unit (e.g. a size-triggered
  replay) overwrites the same object instead of adding a copy. A replay
  whose batches split differently (e.g. a time-triggered flush landed at
  a different point) produces differently named objects with
  overlapping rows — hence the de-duplication columns above.
- **A file never contains more than one tenant**: buffers are per
  tenant, and the Parquet writer additionally refuses any row whose
  tenant differs from the file's.

## Parquet representation (lossless)

One row per `PredictionEvent`, Snappy-compressed, file key/value
metadata `fddp.archive.format_version=1` and `fddp.archive.tenant_id`.

| Column | Type | Content |
|---|---|---|
| `event_id`, `tenant_id`, `trace_id` | string | `metadata.*` |
| `occurred_at` | TIMESTAMP(NANOS) | `metadata.occurred_at` (full precision) |
| `model_id`, `model_version_id` | string | |
| `features`, `prediction` | LIST of struct | one element per map entry, sorted by `name` |
| `has_ground_truth` | bool | whether `ground_truth` was set |
| `ground_truth_labels` | LIST of struct | `ground_truth.labels` |
| `ground_truth_has_observed_at` | bool | whether `ground_truth.observed_at` was set |
| `ground_truth_observed_at` | TIMESTAMP(NANOS) | valid only when the flag above is true |
| `kafka_topic`, `kafka_partition`, `kafka_offset` | string/int32/int64 | source coordinates (de-duplication) |
| `event_protobuf` | binary | the exact Kafka record bytes |

Each map element is `{name, kind, numeric?, categorical?, boolean?,
embedding[]}` where `kind` names the protobuf `FeatureValue` oneof arm
(`numeric`, `categorical`, `boolean`, `embedding`, or `unset` for an
empty oneof) and only the matching field is used — all four variants
are preserved without coercion. The structured columns alone rebuild an
equal `PredictionEvent` (tested); `event_protobuf` additionally keeps a
byte-for-byte copy, including any fields added to the contract later.
Timestamps outside 1677-09-21..2262-04-11 cannot be represented as
TIMESTAMP(NANOS) and are rejected as unarchivable (see below).

## Failure semantics

| Failure | Behaviour |
|---|---|
| Undecodable / unarchivable record (bad protobuf, missing or non-UUID `tenant_id`, missing/out-of-range `occurred_at`) | Logged with topic/partition/offset only (never the payload). Records after it are not accepted; safe buffers are flushed; the commit stops **at** the bad offset; the worker exits non-zero. On restart it resumes at that record, so it is retried — never silently dropped. No DLQ exists in Task 13; an operator must remediate. |
| Upload failure | Nothing is committed. The upload is retried with capped exponential backoff (0.5s → 30s) while consumption pauses ("fall behind, never drop", EDD §17.3). |
| Commit failure | Logged; retried next cycle. Data is already durable, so the only effect is possible re-archiving. |
| Bucket check/creation failure | Startup fails with a clear error. |
| Kafka unreachable at startup | Startup fails after `KAFKA_OPERATION_TIMEOUT`. |
| Invalid configuration | Startup fails listing every problem (credential values are never printed). |
| SIGINT/SIGTERM | Stops polling, flushes all buffers (≤ 30s), commits only what was uploaded; anything not uploaded is left uncommitted and re-read later. |
| Partition revoked / lost | Revoked: flush + commit those partitions, then forget them. Lost: drop buffers without committing. |

## Retention (r8)

Once at start-up and then every `ARCHIVE_RETENTION_INTERVAL` (default 24
h), the worker reads every tenant's explicit `tenants.retention_policy`
through `list_retention_policies()` (migration 0022) as the role
`fddp_archive_retention`, and deletes that tenant's archive objects in
`date=` folders older than `raw_archive_days` (UTC dates: with 7 days on
2026-12-09, `date=2026-12-02` is kept and `date=2026-12-01` is deleted).

- A tenant with the default policy `{}` keeps its raw data forever.
  Policies are set by SQL only for now:
  `UPDATE tenants SET retention_policy = '{"version": 1, "raw_archive_days": 30}' WHERE id = …`.
- Only the raw archive in object storage is purged; `drift_metrics`,
  alerts and other tables are not touched.
- **Tenant isolation.** The listing is limited to
  `tenant_id=<tenant>/`, and a key is deleted only if it parses as exactly
  `tenant_id=<that tenant>/date=<YYYY-MM-DD>/<name>.parquet`; the delete
  re-checks this. Keys of another tenant, or of any other shape, are never
  deleted, even if the storage listing returned them (tested).
- One tenant's failure (listing or delete) is logged and the others are
  still purged. If the policies cannot be read, nothing is deleted and the
  next attempt is one interval later.
- `ARCHIVE_RETENTION_ENABLED=false` turns the purge off; then no database
  connection is needed.

## Object storage

AWS SDK for Go v2 (S3 API), path-style by default so MinIO works.
Credentials come **only** from the two environment variables below — no
default credential chain, no shared config files; they are never logged
or included in errors. The bucket is ensured idempotently at startup:
an existing bucket and its objects are left untouched; a missing one is
created. The worker only ever writes its own deterministic keys, and
(r8) deletes only its own keys of tenants with a retention policy.

## Configuration

| Variable | Default | Notes |
|---|---|---|
| `KAFKA_BOOTSTRAP_SERVERS` | `localhost:9092` | comma-separated; `kafka:9092` inside the compose network |
| `KAFKA_OPERATION_TIMEOUT` | `10s` | commits, startup check |
| `ARCHIVE_S3_ENDPOINT` | *(AWS default)* | e.g. `http://localhost:9000` for MinIO. `https://` enables TLS. No user info, path or query allowed. |
| `ARCHIVE_S3_REGION` | `us-east-1` | |
| `ARCHIVE_BUCKET` | `fddp-raw-predictions` | must be a valid S3 bucket name |
| `ARCHIVE_S3_ACCESS_KEY_ID` | — **required** | |
| `ARCHIVE_S3_SECRET_ACCESS_KEY` | — **required** | |
| `ARCHIVE_S3_FORCE_PATH_STYLE` | `true` | required for MinIO |
| `ARCHIVE_UPLOAD_TIMEOUT` | `30s` | per upload attempt |
| `ARCHIVE_FLUSH_MAX_EVENTS` | `10000` | size trigger |
| `ARCHIVE_MAX_BUFFERED_EVENTS` | `100000` | overall cap across all tenant/date/partition buffers (r7) |
| `ARCHIVE_FLUSH_INTERVAL` | `60s` | time trigger |
| `ARCHIVE_RETENTION_ENABLED` | `true` | r8 retention purge |
| `ARCHIVE_RETENTION_INTERVAL` | `24h` | `1m`–`168h`; the purge also runs at start-up |
| `POSTGRES_HOST` / `POSTGRES_PORT` / `POSTGRES_DB` | `localhost` / `5432` / `fddp` | retention policies |
| `POSTGRES_USER` | `fddp_archive_retention` | |
| `POSTGRES_PASSWORD` | — **required while retention is on** | never logged |

## Local development (MinIO)

`tools/local-dev-stack` runs MinIO on `localhost:9000`. Point the worker
at it with `ARCHIVE_S3_ENDPOINT=http://localhost:9000`, and set the two
credential variables to the MinIO root user/password you configured for
the stack (see `tools/local-dev-stack/.env.example`; never commit real
credentials). Then `go run .` from this directory. The worker creates
the bucket itself.

**Local dev Kafka:** host port 9092 reaches the broker's `PLAINTEXT_HOST`
listener, which advertises `localhost:9092`, so the default
`KAFKA_BOOTSTRAP_SERVERS=localhost:9092` works for a worker run on the
host; inside the compose network use `kafka:9092`.

## Protobuf code

`gen/eventsv1/` is this worker's own generated copy of the
`PredictionEvent` contract (`bash gen/generate.sh`; protoc +
protoc-gen-go v1.34.2). The `.proto` files are not modified, and the
worker does not import anything from `apps/ingestion-service`.

## Tests

```bash
cd workers/archival-worker && go test ./...
```

Unit tests cover configuration, event decoding, tenant/date partitioning
and path validation, Parquet round trips (every `FeatureValue` variant,
ground truth present/absent, empty maps, embeddings, nanosecond
timestamps), size/time flushing, deterministic naming, commit-after-
upload, upload failure/retry, undecodable records, shutdown, rebalance
handling and credential-free logging.

Integration tests run the real worker loop, the real franz-go consumer
group and the real AWS SDK v2 client against **simulated**
infrastructure: **kfake** (franz-go's in-process Kafka protocol server)
and an **in-process S3 REST fake** (no SigV4 verification). They are not
a substitute for running against a real Kafka broker and real MinIO.

## Not implemented (out of Task 13 scope)

No `predictions.archived` topic or producer, no DLQ, no audit fan-out,
no export (retention: see above, r8), no compaction of small
files, no backfill/batch/stream processing, no HTTP API. The batch and stream
workers, reprocessing and the exports are separate parts of the platform.
