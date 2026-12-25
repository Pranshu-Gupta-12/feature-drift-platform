# packages/schema-contracts

**Status:** Implemented (Phase 0, Task 4).

**Purpose (EDD §25, §30):** Single source of truth for event schemas
(Kafka message formats) and the public API's OpenAPI specification.
Every language in this repo (Go services, the Python drift-engine, the
Node/Go/Python SDKs) is expected to generate its types from this package
rather than maintaining hand-written, potentially divergent copies.
Contract tests run against this package in CI to catch breaking schema
changes before merge (EDD §30).

This package contains **contracts only** — no application code, no
service implementation, no database schema/migrations. Those are in
`apps/`, `workers/` and `packages/db-schema`.

## What exists

### Kafka event schemas (Protobuf, proto3) — `events/v1/`

One file per event, plus a shared `common.proto`. All messages live in
package `fddp.events.v1`.

| File | Message | Kafka topic (EDD §17.2) | Produced by | Consumed by |
|---|---|---|---|---|
| `common.proto` | `EventMetadata`, `FeatureValue`, `EmbeddingValue` | — (shared types) | — | — |
| `prediction_event.proto` | `PredictionEvent` (with the nested `GroundTruth`) | `predictions.raw` | Ingestion Service | Stream Workers, Archival Workers, Audit sink |
| `ground_truth_event.proto` | `GroundTruthEvent` (delayed labels; Task 27, ADR-0017) | `ground_truth.raw` (**not in EDD §17.2**, ADR-0017) | Ingestion Service (`POST /v1/ground-truth`) | `workers/archival-worker` in `ground_truth` mode (consumer group `archival-ground-truth`) |
| `prediction_archived_event.proto` | `PredictionArchivedEvent` | `predictions.archived` | **Planned, not produced yet:** Archival Workers / DLQ producers (no producer, topic or DLQ exists; see `workers/archival-worker/README.md`) | Planned: audit sink, operators (DLQ replay) |
| `alert_triggered_event.proto` | `AlertTriggeredEvent` | `alerts.triggered` | `workers/alert-engine` outbox relay (Task 19; the file's "Alert Rule evaluation" comment predates the engine) | `apps/notification-service` router (consumer group `notification-router`, Task 20) |
| `notification_dispatch_event.proto` | `NotificationDispatchEvent` | `notifications.dispatch` | `apps/notification-service` outbox relay (Task 20; the file's "Notification Workers" comment predates it) | `workers/notification-dispatch-worker` (consumer group `notification-dispatch`; email and signed-webhook adapters, Task 20) |
| `audit_event.proto` | `AuditEvent` | `audit.events` | `apps/audit-service` relay, from the `audit_outbox` rows every mutating service writes through `packages/audit` (ADR-0006) | `apps/audit-service` sink (consumer group `audit`) |
| `drift_metrics_computed_event.proto` | `DriftMetricsComputedEvent`, `DriftMeasurement` | `drift.metrics.computed` (**not in EDD §17.2**, ADR-0008) | `workers/stream-worker`, after each window's metrics transaction commits (Task 19) | `workers/alert-engine` (consumer group `alert-engine`) |

`AuditEvent` gained `actor_type = 8` and `payload_sha256 = 9` with the
Platform Audit Capability (ADR-0006), an additive change under the rules
below. `actor_id` (field 2) carries the actor's subject string (OIDC `sub`
or API key id), not a `users.id`.

The first five topics are exactly those named in EDD §17.2. Task 19 added
a sixth, `drift.metrics.computed`, as an **explicit, recorded deviation**
([ADR-0008](../../docs/architecture/ADR-0008-alert-engine.md), Accepted 2026-12-10):
EDD §11 and §21 require the Alert Engine to be triggered by "New Drift
Score Computed", and no §17.2 topic carries drift scores. Its contract:
deterministic UUIDv5 `event_id` per (tenant, model version,
window_start, computed_by, chunk), `tenant_id` of the persisted window,
`occurred_at = window_end`, at most 1,000 measurements per event with each
(feature, metric) pair in exactly one chunk, record key = lowercase hex
SHA-256 of `lower(tenant):lower(model_version)`. Delivery is
at-least-once. `AlertTriggeredEvent` is unchanged; the Alert Engine
publishes it to `alerts.triggered` (a reminder repeats the alert's severity
and status and the same `alert_id` with a new, deterministic `event_id`;
since Task 39A an escalation is one more event, CRITICAL and ESCALATED, and
`AlertRule` has `critical_threshold` and `critical_after`).

Task 20 ([ADR-0009](../../docs/architecture/ADR-0009-notification-service.md),
Accepted 2026-12-10) adds no proto change. `NotificationDispatchEvent` carries **ids
only** (no alert data, no destination): `metadata.event_id` =
UUIDv5(`notification_id`, `attempt_number`) — stable across relay
retries, different per attempt — `metadata.tenant_id`, `trace_id`,
`notification_id` = UUIDv5(alert event id, channel id), `alert_id`,
`notification_channel_id`, `channel_type` (EMAIL or WEBHOOK) and
`attempt_number` (1–8). Record key = lowercase hex SHA-256 of
`lower(tenant):lower(channel)`. The relay creates `notifications.dispatch`
only if it is missing; `alerts.triggered` is never created by Task 20.
Both topics' tenant metadata is trustworthy only to the extent that
produce access is controlled: broker authentication and ACLs are
production prerequisites. Ground truth (FR-5) is a nested
optional field on `PredictionEvent`, not a separate topic, since FR-2
describes ingestion as "features + prediction + optional ground truth"
and §17.2 does not list a distinct ground-truth topic.

### Public API contract (OpenAPI 3.0) — `openapi/openapi.yaml`

Covers exactly the endpoint list in EDD §24 ("Complete API List") —
Model Registry, Baselines, Ingestion, Alert Rules, Alerts, Metrics/Query,
Notification Channels, Tenant & Users, API Keys, Audit & Compliance,
Billing/Usage and Backfill, plus the operations later tasks added; the
internal Platform endpoints are the operator's commands instead (Task 40,
[ADR-0039](../../docs/architecture/ADR-0039-workspace-commands.md)). Request/
response schemas are derived from the conceptual DB design in EDD
§15.2/§15.3/§16 — this is a contract, not a running service; there is no
`servers:` entry pointing at anything real yet.

**Baseline list (Task 32,
[ADR-0022](../../docs/architecture/ADR-0022-reprocess-jobs-screen.md)).**
`listBaselines` (`GET /models/{id}/versions/{version_id}/baselines`): a
model version's baselines newest first, `limit`/`cursor` paged, as
`BaselineList` of `BaselineSummary` (no `computed_stats`); human
credentials only. The dashboard client was regenerated with the pinned
generator.

**Alerts inbox (Task 33,
[ADR-0023](../../docs/architecture/ADR-0023-alerts-inbox.md)).**
`listAlerts` returns `AlertList {alerts, next_cursor}` (newest first,
`limit`/`cursor`, a `model_version_id` filter added) and each `Alert`
carries its rule's model, version, feature and metric and the engine's
evidence; `updateAlert` documents the transitions and its 400/404/409
responses; both human credentials only. The operations were contract-only,
so no client broke; the dashboard client was regenerated.

**Models page (Task 39E,
[ADR-0033](../../docs/architecture/ADR-0033-models-page-and-person-uploads.md)).**
One operation is **added**: `listModelVersions` (`GET /models/{id}/versions`,
human credentials only). The three batch-upload operations also accept human
credentials, and `BatchUploadJob` gains `archive_prefix` (null until rows were
accepted). No client breaks; the dashboard client was regenerated.

**Batch upload (Task 38,
[ADR-0028](../../docs/architecture/ADR-0028-batch-upload.md)).**
`registerBatchUpload` describes the implemented API; two operations are
**added**: `createBatchUploadFile` (a temporary upload link) and
`getBatchUpload` (progress and result). `pointer` is now only what
`createBatchUploadFile` returned. API key only, scope `ingest`. It was
contract-only, so no client broke; the dashboard client was regenerated (it
calls none of them).

**Usage (Task 37,
[ADR-0027](../../docs/architecture/ADR-0027-usage-metering.md)).**
`getUsage` describes the implemented API (owner, admin and billing admin;
OIDC bearer only) and `UsageSummary` gains `storage_measured_at`. The
dashboard client was regenerated (it does not call it yet).

**Audit log (Task 36,
[ADR-0026](../../docs/architecture/ADR-0026-audit-log-api.md)).**
`listAuditLog` gains filters (`action`, `resource_type`, `resource_id`,
`from`, `to`) and an enriched `AuditLogEntry`; `exportAuditLog` takes an
optional `AuditLogExportRequest` and returns an enriched `ExportJob`; two
operations are **added**: `getAuditLogExport` (status) and
`downloadAuditLogExport` (`application/x-ndjson`). All owner only, OIDC
bearer only. The dashboard client was regenerated (it calls none of them).

**Workspace settings and API keys (Task 35,
[ADR-0025](../../docs/architecture/ADR-0025-tenant-settings-and-api-keys.md)).**
`getTenant` and `updateTenant` (owner only; `Tenant` gains
`retention_policy`), `createApiKey` (scopes `ingest` and/or `query:read`,
required), `rotateApiKey` (`ApiKeyCreated` gains `revokes_previous_at`) and
`deleteApiKey` describe the implemented API: OIDC bearer only, their
400/404/409 responses. They were contract-only, so no client broke; the
dashboard client was regenerated (it calls none of them).

**Accounts (Task 34,
[ADR-0024](../../docs/architecture/ADR-0024-accounts-and-sign-up.md)).**
`inviteUser`, `updateUserRole` and `deleteUser` describe the implemented
API: OIDC bearer only, owner only, their 400/404/409 responses; `User`
gains `status` (`invited`, `active`). The operations were contract-only,
so no client broke; the dashboard client was regenerated (it calls none of
them).

**Notification Channels (Task 20,
[ADR-0009](../../docs/architecture/ADR-0009-notification-service.md)).**
The three operations describe the implemented API: OIDC bearer only,
redacted `config` (`recipient_masked` / `url_host`), a one-time
`signing_secret` in `NotificationChannelCreated`, `DELETE` soft-disable,
two-step email verification and the 422 `VerificationError`. Per Task 20
Scope Amendment A2, `apps/web-dashboard/src/api/generated/**` was
regenerated from this file with the pinned generator (no hand edits).
Task 44 ([ADR-0036](../../docs/architecture/ADR-0036-alert-limits-and-addresses-page.md))
adds a fourth, `listNotificationChannels`, with `NotificationChannelList`.

**Lists of people and API keys (Task 45,
[ADR-0037](../../docs/architecture/ADR-0037-settings-page.md)).** `listUsers` with
`UserList`, and `listApiKeys` with `ApiKeyList`: OIDC bearer only, newest first, with
a cursor. `ApiKey` holds the scopes and the status, never the key or its hash.

**Slack and PagerDuty channels (Task 21,
[ADR-0011](../../docs/architecture/ADR-0011-slack-pagerduty-channels.md)).**
The create request accepts `{"webhook_url"}` (slack) and
`{"routing_key"}` (pagerduty); the 501 response is removed; the redacted
config gains `integration` (`events_v2`); the channel view gains the
response-only `verification_basis`; the verify request gains
`send_test_message` and `administrative_confirmation`. The dashboard
client was regenerated again with the pinned generator (OD-10 A). The
event protos are unchanged: `NotificationChannelType` already had
`SLACK` and `PAGERDUTY`.

## Format decision (implementation decision, not an explicit EDD mandate)

The EDD/README left event-schema format as "Protobuf or Avro"
(undecided). This package uses **Protobuf**, based on two things already
committed elsewhere in the repo:

- EDD §13.1's request-lifecycle diagram explicitly shows
  `POST /v1/predictions (API key, JSON/Protobuf batch)`.
- The Task 2 CI workflow (`.github/workflows/schema-contracts.yml`)
  already has a working `protoc` syntax-validation step, with no
  Avro-equivalent step.

If this decision needs to be revisited, it should go through an ADR
(per the pattern established by `ADR-0001-stack-authority.md`), not a
silent change here.

## Versioning and schema evolution rules

All current schemas live under `events/v1/` and package `fddp.events.v1`
— the `v1` directory/package is the version. Until a breaking change is
genuinely required:

1. **Only add fields, never remove or renumber them.** Removed fields'
   numbers must be marked `reserved` rather than reused.
2. **Only add enum values, never remove or renumber them.** Add a new
   value; do not repurpose an existing one. Every enum's `0` value is
   `..._UNSPECIFIED` so absence is never silently misread as a valid
   value.
3. **New required semantics require a new message or a new version**,
   not a field-type change on an existing field.
4. **A genuinely breaking change gets a new `v2` package/directory**
   (`events/v2/`), coexisting with `v1` for the duration of a migration,
   mirroring how `model_versions.status` (active/deprecated) works for
   model versions in EDD §15.2 — old and new both readable during
   transition.
5. The OpenAPI spec is versioned via its own `info.version` field
   (currently `1.0`); breaking REST changes bump the major version and,
   per EDD §24, the URL path (`/v1/...` → `/v2/...`).

**Tooling note:** CI currently validates syntax only (`protoc
--proto_path=... -o /dev/null` and `openapi-spec-validator`), not
semantic backward-compatibility (e.g. a `buf breaking`-style check).
EDD §30 requires contract tests to "catch breaking changes... before
merge" but does not specify the tool; adding compatibility-diffing
tooling is a reasonable follow-up but is out of scope for this task,
which only had `protoc`/OpenAPI validation available from Task 2.

## How future services should use these contracts

- **Go services** (`apps/*`, most of `workers/*`): generate Go types
  from `events/v1/*.proto` via `protoc`/`buf` with the Go plugin, and
  from `openapi.yaml` via an OpenAPI generator, once those services'
  own `go.mod` exist (Task 5+). Code generation tooling itself belongs
  in `tools/schema-codegen/` (still an empty scaffold — out of scope
  for this task).
- **Python** (`packages/drift-engine`): generate Python bindings from
  the same `.proto` files via `protoc`'s Python plugin/`grpcio-tools`.
- **SDKs** (`sdks/node-sdk`, `sdks/go-sdk`): generate
  their public request/response types from `openapi.yaml`. The Python
  library (`sdks/python-sdk`, Task 46) writes its few request bodies itself.

No generated code is checked in by this task — only the source-of-truth
contracts.

## Validating locally

```bash
# Protobuf syntax (same command CI runs):
find packages/schema-contracts -name "*.proto" \
  -exec protoc --proto_path=packages/schema-contracts -o /dev/null {} \;

# OpenAPI syntax (same command CI runs):
find packages/schema-contracts \
  \( -iname "openapi*.yml" -o -iname "openapi*.yaml" -o -iname "openapi*.json" \) \
  -exec openapi-spec-validator {} \;
```

Both are also run automatically by `.github/workflows/schema-contracts.yml`
on any change under this directory.
