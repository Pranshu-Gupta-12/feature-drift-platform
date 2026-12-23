# apps/billing-service

**Status:** Usage metering implemented (Task 37,
[ADR-0027](../../docs/architecture/ADR-0027-usage-metering.md)). Invoices
are not implemented.

**Purpose (EDD §12):** Meters ingestion volume asynchronously from the
event stream. Never on the ingestion hot path: an outage here delays the
numbers and loses none.

## Loops

Each runs only when enabled; they can share a process or run apart.

| Loop | Login | What it does |
|---|---|---|
| Meter | `fddp_usage_meter` | reads `predictions.raw` (group `billing-usage`) and adds up each workspace's predictions per UTC month |
| Storage measurement | `fddp_usage_meter` | at startup and once a day, adds up the size of each workspace's raw archive (predictions and labels) |
| API | `fddp_usage` | `GET /v1/usage`: the current month's predictions, the storage and when it was measured |

**Counted once.** The counts and the partition's next offset are saved in
one database transaction, and a batch is accepted only if it starts at the
saved offset. A crash, a redelivery or a second meter on the same partition
never counts an event twice. The Kafka commit only saves re-reading.

**Who may read it:** `read` on `billing/invoice` (owner, admin, billing
admin), human credentials only. The workspace is always the caller's,
verified by the gateway's tenant assertion.

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `USAGE_METER_ENABLED`, `USAGE_STORAGE_ENABLED`, `USAGE_API_ENABLED` | `true` | which loops run |
| `POSTGRES_HOST` / `_PORT` / `_DB` / `_SSLMODE` | `localhost` / `5432` / `fddp` / `disable` | the database |
| `USAGE_METER_POSTGRES_USER` / `_PASSWORD` | `fddp_usage_meter` / — | meter and measurement |
| `USAGE_API_POSTGRES_USER` / `_PASSWORD` | `fddp_usage` / — | API |
| `KAFKA_BOOTSTRAP_SERVERS` | `localhost:9092` | meter |
| `S3_ENDPOINT`, `S3_REGION`, `S3_FORCE_PATH_STYLE`, `S3_TIMEOUT` | —, `us-east-1`, `true`, `30s` | measurement |
| `S3_ACCESS_KEY_ID`, `S3_SECRET_ACCESS_KEY` | — | measurement; list access to the archive is enough |
| `ARCHIVE_BUCKET` | `fddp-raw-predictions` | the archival worker's bucket |
| `USAGE_STORAGE_HOUR` | `2` | UTC hour of the daily measurement |
| `USAGE_STORAGE_INTERVAL` | — | replaces the daily schedule, e.g. `1h` |
| `PORT`, `OIDC_ISSUER_URL`, `OIDC_CLIENT_ID`, `OIDC_TENANT_CLAIM`, `OIDC_ROLE_CLAIM` | `8080`, —, —, `tenant_id`, `role` | API |

If `predictions.raw` is deleted and recreated, delete its rows in
`usage_meter_offsets` too (ADR-0027).

## Tests

`go test ./...` runs the unit tests; the database tests skip without
`POSTGRES_SERVICE_USER`. The CI step `usage-e2e` runs the service on the
real stack, kills the meter and has every event delivered again.
`gen/eventsv1` is generated from `packages/schema-contracts`
(`gen/generate.sh`).

**Not included:** invoices, prices, quotas, past months.
