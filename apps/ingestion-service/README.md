# apps/ingestion-service

**Status:** Implemented (Task 12) — ingestion **producer** only.

**Task 38 (batch upload, migration `0038`,
[ADR-0028](../../docs/architecture/ADR-0028-batch-upload.md), Accepted):** also takes whole files of
predictions, with a background worker in the same program (see below). Off unless enabled.

**Task 22 (database hardening, migration `0024`, ADR-0012):** this service logs in as its own
database login, `fddp_ingestion`, with only the privileges its code uses (it no longer uses the
shared `fddp_app`, which stays only for the pinned verification kits). Since Task 25
(migration `0026`, [ADR-0015](../../docs/architecture/ADR-0015-tenant-assertions.md)) the password alone
opens no tenant's rows: the database also requires the tenant assertion that the API Gateway signs.

**Purpose (EDD §11, §12, §13.1):** Validates incoming prediction events
against the registered model-version schema and durably publishes them
to the `predictions.raw` Kafka topic. Stateless; never blocks on drift
computation. No consumers live here.

**Task 27 (ADR-0017 Accepted; complete, owner 2026-12-19):** also serves `POST /v1/ground-truth`, delayed
labels for concept drift, and produces them to `ground_truth.raw` (see below).

## Batch upload (Task 38)

API key, scope `ingest`, as for predictions, or since Task 39E (ADR-0033) a signed-in person whose
role has `create` on `model/model_version` (owner, admin, ML engineer); the tenant is always the
caller's. Predictions and labels stay with API keys.

1. `POST /v1/predictions/batch-upload/files` `{format: csv|parquet, size_bytes}` → 201 with a
   `pointer`, an `upload_url` and `expires_at`. The link takes one PUT target of exactly that size
   for 15 minutes. The file goes straight to object storage, not through the gateway.
2. PUT the file to `upload_url`.
3. `POST /v1/predictions/batch-upload` `{model_id, model_version_id, pointer}` → 202 with a
   `batch_job_id`. Only a pointer inside the caller's own upload area is accepted. The same file again
   returns the same job. At most 10 unfinished files per workspace (429).
4. `GET /v1/predictions/batch-upload/{batch_job_id}` → status, accepted and rejected rows, the first
   20 problems (row, column, reason; never a value) and `archive_prefix`: where the archival worker
   stores the accepted rows (the UTC day they were processed on, or the tenant's whole archive when
   the job ran over midnight), for a static baseline's `reference_pointer`. Rows arrive there about a
   minute later, next to the tenant's other rows of that day.

**File format:** one row is one prediction. Columns: `features.<name>`, `prediction.<name>`, optional
`ground_truth.<name>`; every declared column must be there and no other. An empty CSV cell or a Parquet
null is a missing value. CSV is UTF-8 with a header line; number arrays are written `[1, 2]`. Parquet
takes numbers, text, booleans and lists of numbers (write pandas frames with `index=False`), not
dates, times or decimals. Rows get the time they are processed.

**The worker** (login `fddp_batch_upload`, definer functions only) checks the columns and the row
count before it sends anything; then each row with the rules of `POST /v1/predictions`. It sends rows
in blocks and saves its progress after each. After a crash another worker takes over once the lease
has passed; at most the block in flight is sent twice, with the same `event_id`s (the usage count then
includes that block twice). A file is deleted when its job ends, and any upload after 7 days.

| Variable | Default |
|---|---|
| `INGEST_API_ENABLED` | `true`; `false` runs only the worker |
| `BATCH_UPLOAD_ENABLED` / `BATCH_UPLOAD_WORKER_ENABLED` | `false` / `false` (off: the operations answer 503) |
| `BATCH_UPLOAD_BUCKET` | `fddp-batch-uploads` (created if missing; its own bucket) |
| `S3_ENDPOINT`, `S3_REGION`, `S3_ACCESS_KEY_ID`, `S3_SECRET_ACCESS_KEY`, `S3_FORCE_PATH_STYLE` | —, `us-east-1`, required, required, `true` with an endpoint |
| `BATCH_UPLOAD_S3_PUBLIC_ENDPOINT` | `S3_ENDPOINT`; the address customers reach the store at |
| `BATCH_UPLOAD_LINK_TTL` | `15m` |
| `BATCH_UPLOAD_MAX_BYTES` / `BATCH_UPLOAD_MAX_ROWS` / `BATCH_UPLOAD_MAX_OPEN_JOBS` | 100 MiB / `1000000` / `10` |
| `ARCHIVE_BUCKET` | `fddp-raw-predictions`; as the archival worker's, used only to name `archive_prefix` |
| `OIDC_ISSUER_URL`, `OIDC_CLIENT_ID`, `OIDC_TENANT_CLAIM` / `_ROLE_CLAIM` / `_SCOPE_CLAIM` | — (API keys only); as the other services |
| `BATCH_UPLOAD_POSTGRES_USER` / `_PASSWORD` | `fddp_batch_upload` / — |
| `BATCH_UPLOAD_LEASE` / `BATCH_UPLOAD_BLOCK_ROWS` / `BATCH_UPLOAD_POLL_INTERVAL` | `2m` / `500` / `2s` |

**Uploads from the dashboard (Task 39E):** the browser sends the file to the store itself, so the
upload bucket needs a CORS rule that allows `PUT` from the dashboard's origin, and Envoy must name the
store (`UPLOAD_STORAGE_ORIGIN`, see `apps/api-gateway`). Both are deployment settings.

Not included: bulk labels, own timestamps, files in a customer's own bucket.

## API — `POST /v1/ground-truth` (Task 27)

Body `GroundTruthSubmission`: `model_id`, `model_version_id`, `event_id` (**required**: the
`event_id` `POST /v1/predictions` returned) and `labels` (non-empty, `{output: value}`). The tenant
is the caller's (API key, scope `ingest`, as for predictions); the model version must be the
tenant's under the given model (else 404); each label must be a declared `prediction_schema`
output of the same type, partial labels allowed (400 otherwise; a version without
`prediction_schema` cannot take labels); a deprecated version still takes labels. The service
publishes a `GroundTruthEvent` (its own `event_id`, `prediction_event_id`, labels, arrival time as
`occurred_at` and `observed_at`) to `ground_truth.raw` with the predictions' partition key and
answers 202 with the label's `event_id`. Whether the prediction exists is decided by the nightly
join (batch worker, `ConceptDay`). Label values are never logged. The topic is created at start-up
like `predictions.raw` (`KAFKA_GROUND_TRUTH_RAW_PARTITIONS`, default 6;
`KAFKA_GROUND_TRUTH_RAW_REPLICATION_FACTOR`, default 1).

## API — `POST /v1/predictions`

Contract: `packages/schema-contracts/openapi/openapi.yaml`
(`PredictionIngestRequest` → `PredictionIngestAccepted`), unchanged.

- **Auth:** `X-Api-Key`, via `packages/auth-middleware`
  (`APIKeyAuthenticator` + `Middleware`). Tenant identity comes **only**
  from `Principal.TenantID`; any client-supplied `tenant_id` is ignored.
  No OIDC, no RBAC (predictions are not an RBAC resource). The key must
  carry the `ingest` scope (r7); any other key, such as a read-only
  `query:read` key, gets `403`. Keys of a tenant that is not `active` are
  refused (`401`).
- **Deprecated versions (r7):** a version whose status is `deprecated`
  returns `400` (`model_version_id`: no longer accepts predictions).
- **Exactly one event:** `events` must contain exactly one item in
  Task 12; missing/empty/multiple → 400. (The contract is unchanged; no
  `minItems`/`maxItems` added.)
- **Responses:** `202 {"event_id": "<server-generated uuid>"}` only after
  Kafka acknowledges the record · `400` ValidationError (malformed JSON,
  missing/invalid UUIDs, bad events, schema mismatch, body > 1 MiB) ·
  `401` bad/revoked/missing key · `404` model version missing,
  owned by another tenant, or under a different `model_id` (identical
  body — cross-tenant existence is never revealed) · `503` schema store
  or Kafka unavailable (never 202).

## Schema format consumed

Exactly what the Model Registry (Task 11) stores in
`model_versions.feature_schema` / `prediction_schema`: a flat object of
field name → type, e.g. `{"age": "number"}`. Types: `number`, `string`,
`boolean`, `number-array`. Every declared field is required, undeclared
fields are rejected, types must match exactly. A NULL
`prediction_schema` accepts any non-empty map of valid values. Inline
`ground_truth` labels must be declared prediction fields of the same
type (partial labels allowed).

## Pipeline

1. **Schema lookup:** Redis key `ingestion:schema:v2:{tenant_id}:{model_version_id}`
   (tenant-scoped; TTL `SCHEMA_CACHE_TTL`, default 5m, matching the API-key
   cache). Miss or Redis error → PostgreSQL → populate Redis. Not-found is
   never cached. PostgreSQL is the source of truth.
2. **PostgreSQL / RLS:** Task 11's pattern — read-only transaction,
   `SET LOCAL app.tenant_id = '<Principal.TenantID>'`, query on the same
   transaction, connecting as the restricted `fddp_ingestion` role.
3. **Protobuf:** `PredictionEvent` (`events/v1/prediction_event.proto`).
   Mapping: number→numeric, string→categorical, boolean→boolean,
   number-array→embedding. `metadata.event_id` server-generated,
   `tenant_id` from Principal, `trace_id` from W3C `traceparent` or
   generated, `occurred_at` = ingestion time. Inline ground truth's
   `observed_at` = ingestion time (the HTTP contract has no such field).
   Go bindings: `gen/eventsv1/`, regenerate with `bash gen/generate.sh`
   (no `.proto` changes; import path mapped via `M` flags).
4. **Kafka:** franz-go, topic `predictions.raw`, value = serialized
   `PredictionEvent`, key = hex SHA-256 of `tenant_id:model_id` (EDD
   §17.2; never `model_version_id`/`event_id`), murmur2 key partitioner.
   `ProduceSync` with acks=all and a bounded delivery timeout; idempotent
   writes are disabled so the timeout is always enforced (at-least-once;
   one in-flight request per broker preserves ordering). The topic is
   created idempotently at startup — an existing topic is never altered.

## Configuration

| Variable | Default |
|---|---|
| `POSTGRES_HOST/PORT/USER/PASSWORD/DB` | `localhost`/`5432`/`fddp_ingestion`/—/`fddp` |
| `REDIS_ADDR`, `REDIS_PASSWORD`, `REDIS_DB` | `localhost:6379`, —, `0` |
| `KAFKA_BOOTSTRAP_SERVERS` | `localhost:9092` (use `kafka:9092` inside the compose network) |
| `KAFKA_PREDICTIONS_RAW_PARTITIONS` / `_REPLICATION_FACTOR` | `6` / `1` (creation only) |
| `KAFKA_DELIVERY_TIMEOUT` | `10s` |
| `API_KEY_CACHE_TTL`, `SCHEMA_CACHE_TTL` | `5m`, `5m` |
| `INGEST_MAX_BODY_BYTES` | `1048576` |
| `PORT` | `8080` |

**Local dev Kafka:** `tools/local-dev-stack/docker-compose.yml` publishes
host port 9092 to the broker's `PLAINTEXT_HOST` listener, which advertises
`localhost:9092`, so a service run on the host uses the default
`KAFKA_BOOTSTRAP_SERVERS=localhost:9092`. Inside the compose network use
`kafka:9092`. (Before r7 the host port went to the internal listener and
host clients were redirected to the unresolvable `kafka:9092`.)

## Tests

```bash
cd apps/ingestion-service
go test ./...                       # unit tests (miniredis, kfake); integration tests skip without PG/Redis
POSTGRES_PASSWORD=... REDIS_PASSWORD=... go test -timeout 120s ./...   # + integration
```

Integration tests use real PostgreSQL (migrations applied, `fddp_ingestion`)
and real Redis; Kafka is **kfake** (franz-go's in-process Kafka-protocol
server), not a real broker.
