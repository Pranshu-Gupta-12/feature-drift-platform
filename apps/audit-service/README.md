# apps/audit-service

Delivery service of the Platform Audit Capability
([ADR-0006](../../docs/architecture/ADR-0006-platform-audit-capability.md),
**Proposed**). Producing services write audit events into `audit_outbox`
inside their own transaction through [`packages/audit`](../../packages/audit/README.md).
This service moves them to object storage and Kafka, and stores an
append-only pointer per event in `audit_log_pointers` (EDD FR-11, §12,
§15.2). No user-facing request ever waits on it: if it, Kafka or object
storage is down, the outbox grows and drains on recovery.

## Architecture

```text
producer tx (service login): mutation + INSERT audit_outbox      ── commit = both or neither
relay (fddp_audit_relay), one transaction per row:
  SELECT … WHERE published_at IS NULL AND quarantined_at IS NULL
           ORDER BY attempts, seq FOR UPDATE SKIP LOCKED LIMIT 1
  → GET object; if absent PUT audit/<tenant>/<yyyy>/<mm>/<dd>/<event_id>.json (x-amz-meta-sha256)
    if present with different bytes → QUARANTINE the row (kept, unpublished, last_error)
  → produce AuditEvent to audit.events (key tenant_id, header trace_id, acks=all)
  → UPDATE published_at = now()  (only after the broker ack)
sink (fddp_audit_writer, consumer group "audit"; Task 30, migration 0031: no table privilege):
  decode + validate → BEGIN; SELECT audit_pointer_add(<event fields>) — a definer function that
  resolves the OIDC actor among the tenant's users and inserts ON CONFLICT (event_id) DO NOTHING; COMMIT
  → commit the Kafka offset (only after the DB commit)
  a record that can never be stored → audit_sink_quarantine_add(…), then commit
```

- The stored object is exactly the outbox payload bytes:
  `{"after":…,"before":…}`, canonical JSON. Its SHA-256 is the event's
  `payload_sha256`, the `x-amz-meta-sha256` metadata, and the pointer
  row's `payload_sha256`. `event_ref` is the object key.
- `actor_id` is set only when the event's actor type is `oidc` and a
  `users` row of the same tenant has `sso_subject` equal to the subject.
  Otherwise it is NULL, and `actor_subject` and `actor_type` always
  identify the actor.
- Delivery is at least once. Kafka may carry duplicates (a crash after
  the ack and before the mark, or a retried produce), but storage holds
  each `event_id` once.
- **Sink quarantine.** Malformed events (undecodable, invalid fields, a
  `payload_ref` that is not the event's own key) and events that can never
  be stored (SQLSTATE class 22 or 23, for example an unknown tenant) are
  written to `audit_sink_quarantine`: topic, partition, offset, sanitised
  reason, the exact record bytes (up to 1 MiB) and their SHA-256, and the
  decoded event and tenant ids when available. Only after that row commits
  is the offset committed; while the database is unavailable the sink
  retries and the offset stays uncommitted, so a record can neither stall
  the partition nor disappear without durable evidence. A redelivered
  record (same position and bytes) is recorded once. The table is
  append-only for every role; the writer may insert but read only the key
  columns. Logs carry coordinates and reason, never content. There is no
  dead-letter topic (EDD §17.2 names `predictions.archived` as the only
  DLQ).
- **Relay retry and quarantine policy.** Transient failures (Kafka or
  object storage unavailable, timeouts) increment `attempts`, store a
  sanitised `last_error`, end the pass and back off (1 s doubling to
  30 s); they are retried indefinitely, because audit evidence must not be
  dropped. Rows are selected by `(attempts, seq)`, so a row that keeps
  failing moves behind newer rows and cannot starve them. A failure retrying
  cannot fix — the outbox payload no longer matches its digest, a different
  object already exists at its key, or the broker rejects the record itself
  (`MESSAGE_TOO_LARGE`, `RECORD_LIST_TOO_LARGE`, `INVALID_RECORD`,
  `CORRUPT_MESSAGE`) — **quarantines** the row: `quarantined_at` is set, the
  row stays in `audit_outbox` unpublished with its `attempts` and
  `last_error`, the event is logged as QUARANTINED, and later passes skip
  it. An operator re-drives it by clearing `quarantined_at` (as the table
  owner) once the cause is fixed.

## Audit log API and export (Task 36)

[ADR-0026](../../docs/architecture/ADR-0026-audit-log-api.md). Two more
loops, both off by default (an existing deployment runs as before; Kafka
is needed only by the relay and the sink):

- **API** (`AUDIT_API_ENABLED`, login `fddp_audit_reader`, OIDC behind the
  active-tenant guard, owner only via the policy resource `audit_log`):
  `GET /v1/audit-log` (filters `action`, `resource_type`, `resource_id`,
  `from`, `to`; `page`, `page_size` ≤ 200; newest first),
  `POST /v1/export/audit-log` (202; default the last 365 days, at most
  366), `GET /v1/export/audit-log/{job_id}` (status) and
  `GET /v1/export/audit-log/{job_id}/download` (JSON Lines; 409 not
  finished, 410 expired, 404 another workspace's). Requesting an export is
  audited (`audit_export.created`).
- **Export worker** (`AUDIT_EXPORT_ENABLED`, login `fddp_audit_exporter`,
  no table privilege, migration `0036`'s definer functions only): claims a
  pending job, reads that job's tenant's entries oldest first, writes
  `exports/<tenant>/<job>.jsonl` (at most 100,000 rows) to the audit
  bucket, marks it completed; deletes files after 7 days.

| Variable | Default | Meaning |
|---|---|---|
| `AUDIT_API_ENABLED` / `AUDIT_EXPORT_ENABLED` | `false` / `false` | Task 36 loops |
| `PORT` | `8080` | the API's port |
| `AUDIT_API_POSTGRES_USER` / `_PASSWORD` | `fddp_audit_reader` / — | the API's login |
| `AUDIT_EXPORT_POSTGRES_USER` / `_PASSWORD` | `fddp_audit_exporter` / — | the worker's login |
| `OIDC_ISSUER_URL`, `OIDC_CLIENT_ID` (+ `OIDC_TENANT_CLAIM`, `OIDC_ROLE_CLAIM`) | — | required with the API |
| `AUDIT_EXPORT_POLL_INTERVAL` | `2s` | how often the worker looks for a job |

The object storage settings below are required by the API and the worker
too.

## Configuration

| Variable | Default | Notes |
|---|---|---|
| `AUDIT_RELAY_ENABLED` / `AUDIT_SINK_ENABLED` | `true` / `true` | at least one of the four loops (with the Task 36 API and export worker) must be enabled |
| `POSTGRES_HOST` / `POSTGRES_PORT` / `POSTGRES_DB` / `POSTGRES_SSLMODE` | `localhost` / `5432` / `fddp` / `disable` | shared by both pools |
| `AUDIT_RELAY_POSTGRES_USER` / `AUDIT_RELAY_POSTGRES_PASSWORD` | `fddp_audit_relay` / — | password required when the relay is enabled |
| `AUDIT_SINK_POSTGRES_USER` / `AUDIT_SINK_POSTGRES_PASSWORD` | `fddp_audit_writer` / — | password required when the sink is enabled |
| `KAFKA_BOOTSTRAP_SERVERS` | `localhost:9092` | comma-separated |
| `AUDIT_TOPIC` | `audit.events` | created at startup if missing; an existing topic is left unchanged |
| `AUDIT_TOPIC_PARTITIONS` / `AUDIT_TOPIC_REPLICATION_FACTOR` | `6` / `1` | used only on creation |
| `KAFKA_DELIVERY_TIMEOUT` | `10s` | per produce; also bounds offset commits |
| `S3_ENDPOINT` | AWS default | `http(s)://host[:port]` only; MinIO locally |
| `S3_REGION` / `S3_FORCE_PATH_STYLE` | `us-east-1` / `true` | |
| `S3_ACCESS_KEY_ID` / `S3_SECRET_ACCESS_KEY` | — | required when the relay is enabled; the SDK default credential chain is never used |
| `AUDIT_BUCKET` | `fddp-audit` | created at startup if missing |
| `S3_UPLOAD_TIMEOUT` | `10s` | per object GET or PUT |
| `AUDIT_RELAY_BATCH_SIZE` / `AUDIT_RELAY_POLL_INTERVAL` | `100` / `1s` | rows per pass, 1–1000 / idle poll, 50 ms–1 m |

Startup fails, with a message free of credentials, if the configuration
is invalid, Kafka is unreachable, the bucket cannot be checked or created,
or a database pool cannot connect. The service stops cleanly on SIGINT or
SIGTERM. Logs record failures only (stage and error class); they never
contain payloads, credentials or DSNs.

## Run locally

```bash
export AUDIT_RELAY_POSTGRES_PASSWORD=fddp_audit_relay_local_only
export AUDIT_SINK_POSTGRES_PASSWORD=fddp_audit_writer_local_only
export S3_ENDPOINT=http://localhost:9000 S3_ACCESS_KEY_ID=… S3_SECRET_ACCESS_KEY=…
go run .
```

The role passwords are local placeholders, set out of band (see
`packages/db-schema/README.md`).

## Tests

```bash
go test -race ./...
```

The tests need PostgreSQL. They create a scratch database, apply every
OLTP migration as the table owner, and drop it at the end; without a
database the database-backed tests skip. Environment: `POSTGRES_PASSWORD`
(the legacy `fddp_app` producer login), `POSTGRES_ADMIN_USER` / `POSTGRES_ADMIN_PASSWORD` (owner,
default `fddp_dev`), `AUDIT_TEST_RELAY_PASSWORD`,
`AUDIT_TEST_WRITER_PASSWORD`.

Kafka is **simulated** with franz-go's in-process `kfake` broker, and
object storage with an in-process S3-compatible fake. This is the
repository's convention (see `workers/archival-worker`). Neither is a
real Kafka broker or MinIO, and runs against those are not part of this
suite.

| Test | Covers |
|---|---|
| `TestRelay_PublishesEvent` | AUD-12, AUD-20 |
| `TestRelay_CrashSafety` | AUD-13 (with the sink, AUD-17) |
| `TestRelay_Concurrency` | AUD-14 |
| `TestRelay_OutageTolerance` | AUD-15 |
| `TestRelay_RefusesToOverwriteDifferentObject`, `TestRelay_RefusesCorruptOutboxRow` | AUD-21, quarantine |
| `TestRelay_RepeatedTransientFailureDoesNotStarveOthers`, `TestRelay_PermanentProduceErrorQuarantined` | fairness, permanent-failure quarantine |
| `TestProducerAvailability` | AUD-28 |
| `TestSink_StoresRecordAndAttributesActor` | AUD-16, AUD-23 |
| `TestSink_Idempotent` | AUD-17 |
| `TestSink_OffsetsAfterCommit` | AUD-18 |
| `TestSink_MalformedEventsQuarantined`, `TestSink_QuarantineDurableBeforeOffsetCommit`, `TestDecodeAuditEvent_Malformed` | AUD-19, durable quarantine |
| `TestSink_TenantIsolation` | AUD-22 |
| `TestSecretsNeverStoredOrLogged` | AUD-24 |
| `TestRun_EndToEnd`, `TestRun_StartupFailures` | entry point, startup and shutdown |

## Generated code

`gen/eventsv1` holds this service's own Go bindings for
`events/v1/common.proto` and `events/v1/audit_event.proto`. Regenerate
with `gen/generate.sh` (protoc ≥ 3.12, protoc-gen-go v1.34.2); the output
is byte-identical across runs.

## Limitations

- Any holder of a producing service's login (since Task 22 each service has its own, migration `0024`; the legacy `fddp_app` too) can write outbox rows
  for any tenant. Tenant attribution is application-level (see
  `packages/db-schema/README.md`).
- Payload digests are independent; there is no hash chain.
- No audit read or export API, and no retention purge.
- The relay holds a row lock and an open transaction while it stores the
  object and publishes (bounded by `S3_UPLOAD_TIMEOUT` and
  `KAFKA_DELIVERY_TIMEOUT`).
- Object immutability is the relay's behaviour, not a bucket setting (no
  Object Lock or versioning): holders of the storage credentials could
  overwrite objects; the pointer row's digest detects it.
- Not yet verified against a real Kafka broker or real MinIO (see
  ADR-0006).
