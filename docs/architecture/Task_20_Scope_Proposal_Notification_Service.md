# Task 20 Scope Proposal: Notification Service (email and webhook first)

> **Status: Proposed — Not Approved.** This is a scope proposal for owner
> review. It authorizes no implementation, no migration, and no change to
> any other file. Task 20 has not been started.

| Field | Value |
|---|---|
| Proposed task | Task 20 — Notification Service and Notification Dispatch Worker (email + webhook) |
| EDD basis | §33 Phase 3 "Notification Service (email + webhook first, Slack/PagerDuty next)"; FR-7; §12; §16; §17.2; §18; §21; §24 "Notification Channels"; §28 |
| Baseline | `FDDP_Task19_Complete_Source.zip`, SHA-256 `480a9e66cd550f94e950d74d79b52239e28b3f760f03d0db897f101396e54b19` (353 files) |
| Authoritative EDD | `docs/architecture/Feature_Drift_Detection_Platform_EDD.md`, SHA-256 `7e1b023119e78a84f67471f934991c257cc553294d73cfdbcb6524481e1e5e94`, byte-identical to the root copy (both frozen) |
| Task 19 status | Implemented; **pending external verification**. AE-65, AE-66, AE-67, AE-68, AE-55 and the separate AE-79 have not been run on real infrastructure. |
| Migration status | `0018` awaits owner sign-off; `0019` is not approved for deployment. |
| Prepared | 2026-10-17, from repository inspection only. No code, test, migration or configuration was written. |

---

## 1. Recommended title and objective

**Title:** Task 20 — Notification Service: tenant notification channels
(email and webhook) and at-least-once alert delivery from
`alerts.triggered`.

**Objective.** Deliver the next unbuilt Phase 3 component of EDD §33,
which says:

> Phase 3 — Alerting: Alert Rule Service, Alert Engine (static thresholds,
> dedup/suppression), Notification Service (email + webhook first,
> Slack/PagerDuty next), audit logging via event bus.

Task 20 has three parts:

1. **Channels.** Tenants register and verify **email** and **webhook**
   notification channels (EDD §24 `POST /v1/notification-channels`,
   `POST /v1/notification-channels/{id}/verify`).
2. **Routing.** Each `AlertTriggeredEvent` that Task 19 publishes on
   `alerts.triggered` is routed to the tenant's verified channels, with a
   durable delivery record per (alert event, channel) (EDD §16
   `ALERT ||--o{ NOTIFICATION_DISPATCH`).
3. **Delivery.** Each delivery is carried through `notifications.dispatch`
   to a dispatch worker with per-channel adapters. The worker retries with
   exponential backoff, dead-letters exhausted deliveries and raises an ops
   signal (EDD §17.2, §18, §21).

### 1.1 Why this is the correct next task

| Evidence | What it shows |
|---|---|
| EDD §33 Phase 3 lists exactly four items | Alert Rule Service, Alert Engine, Notification Service, audit logging via event bus |
| Alert Rule Service exists: `apps/alert-rule-service`, ADR-0007 (Proposed, Task 18) | Phase 3 item 1 is implemented |
| Alert Engine exists: `workers/alert-engine`, ADR-0008 (Proposed, Task 19) | Phase 3 item 2 is implemented, pending external verification |
| Audit logging via event bus exists: `packages/audit`, `apps/audit-service`, ADR-0006 (Proposed) | Phase 3 item 4 is implemented locally; its real Kafka/MinIO delivery check is AE-79 / the audit kit |
| `apps/notification-service/README.md` and `workers/notification-dispatch-worker/README.md` | Both say "Empty scaffold — not yet implemented"; the worker says "Phase 3 per EDD §33" |
| ADR-0008 "Consequences" | "Until the Notification Service and the Alerts API exist, alerts are published but not delivered" |
| `alerts.triggered` has a producer (the Task 19 relay) and no consumer | `packages/schema-contracts/README.md`: consumed by "Notification Workers (future)" |
| Phases 0–2 are delivered | Tasks 1–17 (models, ingestion, archival, baselines, drift engine, stream worker, query service and dashboard); no remaining Phase 2 item is unbuilt |

The task number was **not** derived from "20". It follows from the
roadmap order and from what the repository shows is built:

| Task | Delivered |
|---|---|
| 11 | Model Registry |
| 12 | Ingestion |
| 13 | Archival |
| 14 | Baselines |
| 15 | Drift engine |
| 16 | Stream worker |
| 17 | Query service and minimal dashboard |
| (unnumbered) | Platform audit capability |
| 18 | Alert Rule Service |
| 19 | Alert Engine |

### 1.2 Alternatives considered (owner may reorder; see OD-1)

| Candidate | EDD basis | Why it is not recommended as Task 20 |
|---|---|---|
| **Alerts API** (`GET /v1/alerts`, `PATCH /v1/alerts/{id}`) | §24 | Not a §33 Phase 3 item. `packages/rbac-policy/policy.yaml` has no `alert` resource, so it needs an RBAC decision of its own. Recommended as a separate, small task right after Task 20. |
| **Baseline-statistics producer** (filling `baselines.computed_stats`) | §12 Baseline Service; §19 "Baseline recomputation" (batch pool, Phase 4) | A real **end-to-end dependency**: without it the stream worker skips every window (`no_baseline`, ADR-0003 §7), so no alert fires in a deployment. It is not the next roadmap item, though, and Task 20 can be built and verified with synthetic `AlertTriggeredEvent`s. **If end-to-end product value outranks roadmap order, the owner may schedule it first.** |
| Slack / PagerDuty adapters | §33 "Slack/PagerDuty next" | Explicitly *after* email and webhook in §33; excluded from Task 20. |
| Phase 4 (batch, ground truth, backfill) | §33 Phase 4 | Phase 3 is not complete yet. |

---

## 2. Exact current baseline

### 2.1 Verified, implemented and tested locally

All of these use real PostgreSQL 16 in tests. Kafka paths are tested only
in-process (kfake), never against a real broker.

| Capability | Location | Status |
|---|---|---|
| Alert rules CRUD | `apps/alert-rule-service` | Implemented, Task 18 (ADR-0007 Proposed) |
| Alert evaluation, dedup, event-time suppression, reminders | `workers/alert-engine` | Implemented, Task 19 (ADR-0008 Proposed). **Pending real-Kafka gates AE-65 to AE-68 and AE-55.** |
| `AlertTriggeredEvent` → `alerts.triggered` | `workers/alert-engine/relay.go`, table `alert_event_outbox` (migration 0019) | At-least-once; key = hex SHA-256 of `lower(tenant):lower(model_id)`. Event id = UUIDv5(alert, kind, window); a reminder has status NEW and the same `alert_id`. |
| Alert state | `alerts` (0008) plus Task 19 columns (0019): `breach_count`, `suppressed_until`, `last_notified_at`, … | Severity `warning` only; no escalation; no auto-resolve |
| Audit library and service | `packages/audit`, `apps/audit-service` | Implemented. Real Kafka/MinIO delivery **unverified** (AE-79 / audit kit). |
| OIDC and API-key authentication | `packages/auth-middleware` | Implemented (Tasks 8–10) |
| RBAC policy | `packages/rbac-policy/policy.yaml` | Resources: `model/model_version`, `baseline`, `alert_rule`, `api_key`, `billing/invoice`, `user/role_management`. **No `notification_channel`, no `alert`.** |

### 2.2 Existing but unused artifacts Task 20 builds on

| Artifact | Location | Notes |
|---|---|---|
| `notification_channels` table | `packages/db-schema/migrations/0009_create_notification_channels.sql` | Columns `id`, `tenant_id`, `type` CHECK (`slack`, `pagerduty`, `webhook`, `email`), `config` JSONB, `verified`. No timestamps, no secret column. RLS `tenant_isolation` from `0013`. |
| `NotificationDispatchEvent` | `packages/schema-contracts/events/v1/notification_dispatch_event.proto` | Fields: `metadata`, `notification_id`, `alert_id`, `notification_channel_id`, `channel_type`, `attempt_number`. No payload: the consumer must load delivery data from PostgreSQL. |
| `AlertTriggeredEvent` | `alert_triggered_event.proto` | Tenant in `metadata.tenant_id`; `feature_name`, `metric_type`, `threshold`, `observed_value`, `consecutive_breach_count`, `severity`, `status` |
| OpenAPI | `packages/schema-contracts/openapi/openapi.yaml` | `/notification-channels` (POST) and `/notification-channels/{id}/verify` (POST). The `NotificationChannel` response includes the full `config` object (see §7.4, conflict C-4). |
| Topic names | EDD §17.2 | `alerts.triggered`, `notifications.dispatch` |
| CI and structure registration | `.github/workflows/go.yml`, `tools/verify-structure.sh` | Both already list `apps/notification-service` and `workers/notification-dispatch-worker` as paths; `verify-structure.sh` must be extended to allow their `go.mod` files |

### 2.3 Not present

- No notification code.
- No `notification_dispatches` table and no notification outbox.
- No notification topic creation.
- No channel-secret handling.
- No SMTP server in `tools/local-dev-stack`.
- No secrets manager.
- No Alerts API.
- No baseline-statistics producer.
- No Task 20 specification anywhere in the repository (searched every
  `*.md`; see §13).

---

## 3. In-scope work

The paths below are proposals; exact file names are fixed by the decision
addendum after approval.

### 3.1 `apps/notification-service` (Go, new module)

1. **Channel API** behind `packages/auth-middleware` (OIDC bearer, as in
   `apps/alert-rule-service`). The tenant comes only from the authenticated
   principal.
   - `POST /v1/notification-channels`
     - `type` ∈ {`email`, `webhook`}. `slack` and `pagerduty` return
       **501** and store nothing, matching the Task 14 precedent for
       `rolling` baselines.
     - **email** `config`: `{ "recipients": [1..N addresses] }`
     - **webhook** `config`: `{ "url": "https://…" }`
     - Validation: an allowlisted key set and size limits; URLs must pass the
       egress policy at creation time (§7.5).
     - **Webhook signing secret:** the server generates it, it is returned
       **once** in the 201 response, then stored encrypted (OD-8).
     - Writes the row and the audit record in one transaction (FR-11).
   - `POST /v1/notification-channels/{id}/verify`
     - Sends a signed test delivery synchronously, with a bounded timeout.
     - On success sets `verified = true` and `verified_at`.
     - A failure returns a classified, non-revealing error and leaves
       `verified` unchanged.
     - Audited.
     - **404** for "not found" and "another tenant's" alike (EDD §28).
   - RBAC through `packages/rbac-policy`, resource per OD-4.
2. **Router loop** (consumer group `notification-router`, enabled
   separately) on `alerts.triggered`. See §6.
3. **Outbox relay loop** (role `fddp_notification_relay`, enabled
   separately) publishing `NotificationDispatchEvent` to
   `notifications.dispatch`. It respects `available_at`, which is how
   retries are delayed (§6, OD-10).
4. Topic creation for `notifications.dispatch` (partitions and RF
   configurable; created if missing, never altered), matching the Task 19
   pattern.

### 3.2 `workers/notification-dispatch-worker` (Go, new module)

1. Consumer group `notification-dispatch` on `notifications.dispatch`.
2. A claim → send → record cycle (§6). No network I/O happens inside a
   database transaction.
3. **Webhook adapter.**
   - HTTPS `POST` with a JSON body, headers
     `X-FDDP-Notification-Id` (idempotency key), `X-FDDP-Event-Id` and
     `X-FDDP-Signature: t=<unix>,v1=<hex HMAC-SHA256(secret, t "." body)>`
     (EDD §10, §28).
   - No redirects; connect and total timeouts.
   - Response body read up to a cap and **never logged**.
   - Classification:

     | Response | Outcome |
     |---|---|
     | 2xx | delivered |
     | 408, 429, 5xx, network errors | transient |
     | Any other 4xx | permanent |
4. **Email adapter.**
   - SMTP to a platform-configured relay; STARTTLS required outside local
     test mode.
   - Plain-text body, fixed subject format, no HTML templates.
   - Classification:

     | SMTP response | Outcome |
     |---|---|
     | 2xx accept | delivered |
     | 4xx | transient |
     | 5xx | permanent |
5. **Retry, dead-letter and ops signal.**
   - Exponential backoff with jitter.
   - Maximum attempts configurable (OD-10).
   - When attempts are exhausted the delivery becomes `dead_lettered`, with
     a structured `notification_dead_lettered` log event and a counter
     (EDD §21 "Dead-letter + Ops Alert").
6. Protobuf code generated into a module-local `gen/eventsv1`, as the
   existing workers do.

### 3.3 Database

Migration `packages/db-schema/migrations/0020_notification_delivery.sql`
(additive, **not approved for deployment**; §8).

### 3.4 Audit

Register resource `notification_channel` in `packages/audit/schema.go`:

- `notification_channel.created` — snapshot fields `id`, `type`,
  `verified`;
- `notification_channel.verified` — fields `id`, `verified`, `verified_at`.

`config`, recipients, URLs and secrets are **never** audit fields (AUD-D16
allowlist). Deliveries are not audited (OD-12).

### 3.5 Documentation

- `docs/architecture/ADR-0009-notification-service.md` (Proposed).
- A Task 20 decision addendum.
- The READMEs of both new components, `packages/db-schema`,
  `packages/audit` and `packages/schema-contracts`.
- The docs index.

---

## 4. Explicit exclusions

| Excluded | Reason |
|---|---|
| Slack and PagerDuty adapters | EDD §33 puts them *after* email and webhook. The API returns 501. |
| Alerts API (`/v1/alerts`), acknowledgement, resolution | Separate task (§1.2); needs an RBAC `alert` resource |
| Baseline-statistics producer | Separate task; an end-to-end dependency only (§5) |
| Any change to `workers/alert-engine` or `workers/stream-worker`, including severity escalation, auto-resolve, dynamic thresholds and consecutive-breach rules | Task 19 scope; ADR-0008 D5–D7; EDD §21 hybrid thresholds are Phase 6 |
| Dedup/suppression logic in the notification path | ADR-0008: the engine owns suppression; notification code only deduplicates deliveries by event id |
| Per-rule channel routing tables or a rule → channel API, unless OD-5 chooses it | ADR-0007 D-5 removed channel references from rules; §24 has no routing endpoint |
| Channel list, get, update, delete or disable endpoints, unless OD-6 adds them | Not in EDD §24 |
| HTML email templates, localization, per-tenant SMTP credentials, attachments | Not specified by the EDD |
| Redis caching, rate limiting, quota enforcement | EDD Phase 5; Task 19 D9 precedent (PostgreSQL authoritative) |
| A secrets manager (Vault/KMS) integration | EDD §28 target; interim handling in OD-8 |
| API gateway, RBAC service, dashboard pages, SDK changes | Other components or phases |
| Applying migrations `0018`, `0019` or `0020` to any shared, staging or production database | Unapproved |
| Changes to either EDD copy, ADR-0001 to ADR-0008, migrations `0001`–`0019`, or the Task 19 addendum | Frozen (§10) |
| Task 21 or any later work | — |

---

## 5. Dependencies and blockers

| Id | Dependency / blocker | Effect on Task 20 | Proposed handling |
|---|---|---|---|
| **B-1** | **Owner approval of this scope and the decisions in §12** | Blocks implementation | Gate 0 |
| **B-2** | **Task 19 real-Kafka gates** AE-65 to AE-68 (and so AE-55) not run | Task 20 consumes the Task 19 relay's output. Real-broker evidence for the producer side (AE-68 relay recovery) is missing. | Local implementation may start (OD-2). Task 20's real-infrastructure completion gate (NS-79) requires **AE-55 PASS first** or in the same disposable run. |
| **B-3** | **Migration chain**: `0018` awaits sign-off; `0019` is not approved | `0020` must be developed on top of both and inherits their non-deployable status | OD-3. No migration is applied outside disposable test databases. |
| **B-4** | **Baseline-statistics producer** absent (`computed_stats` always NULL; ADR-0003 §7) | No alert fires end to end from predictions in a deployment | Not a blocker for building or verifying Task 20 (synthetic `AlertTriggeredEvent`s). Stated as a limitation; owner to schedule (OD-1). |
| **B-5** | **AE-79 / audit delivery** on real Kafka + MinIO unverified | Channel audit records travel the same unverified path | Task 20 relies on `packages/audit` as-is. Real audit delivery stays a platform item. |
| **B-6** | **No secrets manager** (EDD §28 Vault/KMS) | Webhook signing secrets and SMTP credentials need interim protection | OD-8 |
| **B-7** | **RBAC** has no `notification_channel` resource | The channel API cannot be authorized without a decision | OD-4 |
| **B-8** | **No SMTP test sink** in `tools/local-dev-stack` | No real-infrastructure email verification | OD-13 |
| **B-9** | **Tenant isolation is application-level** (ADR-0004, ADR-0005 draft, ADR-0008): RLS trusts `app.tenant_id`; `fddp_app` is shared; relay roles read all tenants' outbox rows | Notification code inherits the same limits | Documented. No new cross-tenant read path beyond the relay (§7). |
| **B-10** | **No Alerts API**: an open alert cannot be acknowledged, so reminders continue each suppression window | Bounded repeat notifications | Documented. The Alerts API is the follow-up task. |

---

## 6. Data flow and transaction boundaries

```mermaid
flowchart LR
    AE["workers/alert-engine relay (Task 19)"] -->|"AlertTriggeredEvent, acks=all"| T1["alerts.triggered"]
    T1 --> R["notification-service router<br/>group notification-router"]
    R -->|"Tx R: dispatch rows + outbox rows"| PG[("PostgreSQL")]
    PG --> RL["notification-service relay<br/>role fddp_notification_relay"]
    RL -->|"NotificationDispatchEvent, acks=all"| T2["notifications.dispatch"]
    T2 --> W["notification-dispatch-worker<br/>group notification-dispatch"]
    W -->|"Tx A claim / Tx B record"| PG
    W -->|"HTTPS + HMAC"| WH["Tenant webhook"]
    W -->|"SMTP"| SM["SMTP relay"]
```

### 6.1 Router — one PostgreSQL transaction per `alerts.triggered` record

- **Validate the record.**
  - It must decode; `metadata.event_id`, `metadata.tenant_id` and
    `alert_id` must be UUIDs; `status` must be NEW or ESCALATED.
  - An invalid record is quarantined (append-only
    `notification_quarantine`) **before** its offset is committed. This is
    the ADR-0008 D15 pattern.
- **Tx R** runs as `fddp_app` with `SET LOCAL app.tenant_id` = the
  validated `metadata.tenant_id`. The tenant is never taken from anywhere
  else.
  1. Confirm the alert exists for that tenant. Otherwise quarantine with
     the reason `unknown_alert`.
  2. Select the tenant's channels where `verified = true` and
     `type IN ('email','webhook')`, using the routing rule from OD-5.
  3. For each channel, insert `notification_dispatches`:
     - `notification_id` = UUIDv5(`alert_event_id`, channel id);
     - `ON CONFLICT (alert_event_id, notification_channel_id) DO NOTHING`;
     - **this makes redelivery idempotent.**
  4. For each **newly inserted** dispatch, insert `notification_outbox`
     with attempt 1 and `available_at = now()`.
  5. If there are zero routable channels: no rows, a
     `notification_unrouted` log event and a counter (OD-5).
- **Commit Tx R, then commit the offset.** At-least-once with idempotent
  persistence.
  - Transient database errors are retried indefinitely and never
    quarantined.
  - Permanent SQLSTATE classes follow the ADR-0008 D15 list.

### 6.2 Relay

- **Tx L** selects due rows (`published_at IS NULL AND available_at <=
  now()`, not quarantined) ordered by `(available_at, seq)`.
- It produces with acks=all, key = hex SHA-256 of
  `lower(tenant):lower(channel_id)` (ordering per channel).
- It then marks `published_at`. Producing happens **before** marking.
- The Kafka event id is UUIDv5(`notification_id`, `attempt_number`):
  stable across relay retries.

### 6.3 Dispatch worker — two short transactions around one network call

**Tx A (claim)**, as `fddp_app` with the tenant from `metadata.tenant_id`:

1. Lock the dispatch row `FOR NO KEY UPDATE`.
2. Treat as a no-op (commit, then commit the offset) when:
   - the row is `delivered`, `failed_permanent` or `dead_lettered`;
   - `attempt_number` ≠ `attempts + 1` (a stale or duplicate event);
   - another claim is still live (`claimed_until > now()`).
3. Otherwise set `status = in_flight` and `claimed_until = now() + send
   timeout + margin`.
4. Load and decrypt the channel material in memory only.
5. Commit.

**Send.** One adapter call. No database locks are held during it.

**Tx B (record)**:

| Send outcome | Recorded as |
|---|---|
| delivered | `status = delivered`, `delivered_at`, classified result code |
| transient, and attempts remain | `attempts + 1`, `next_attempt_at = now() + backoff(attempts)`, `status = pending`, plus a new outbox row with attempt + 1 and `available_at = next_attempt_at` |
| transient, attempts exhausted | `status = dead_lettered`, plus the ops signal |
| permanent | `status = failed_permanent` |

Then commit, then commit the offset.

**Crash windows.**

- **Crash before Tx B:** the claim expires and redelivery re-sends. **A
  tenant may receive a duplicate.** Webhook receivers can deduplicate by
  `X-FDDP-Notification-Id`; email cannot be deduplicated. This is
  at-least-once delivery, documented.
- **Crash after Tx B, before the offset commit:** the stale-event rule makes
  the redelivery a no-op.

### 6.4 Guarantees

- **Delivery** is at-least-once end to end, never exactly-once.
- **Ordering:** none is guaranteed across alerts or channels. Reminders are
  delivered as separate notifications.
- **Retries** are scheduled in PostgreSQL (`available_at`), not by Kafka
  redelivery. This is a recorded EDD deviation (OD-10).

---

## 7. Security and tenancy requirements

### 7.1 Tenant identity and authorization

- **API:** the tenant comes only from the authenticated principal; a
  client-supplied `tenant_id` is never trusted. RBAC goes through
  `packages/rbac-policy` (OD-4). Cross-tenant and nonexistent resources
  return the same 404.
- **Router and worker:** the tenant comes only from the validated event
  metadata, re-checked against the alert or dispatch row under
  `SET LOCAL app.tenant_id`. A mismatch is quarantined, never processed.
- **No new cross-tenant read path** except `fddp_notification_relay`
  (outbox `SELECT` plus `UPDATE` of the delivery columns only, fail-closed
  like `fddp_alert_relay`). That role's ability to read every tenant's
  outbox payloads is documented as an accepted limitation. Payloads carry
  ids only, no channel configuration.

### 7.2 Secrets

| Material | Handling |
|---|---|
| Webhook signing secret | Server-generated, 32 random bytes. Shown once. Stored as AES-256-GCM ciphertext with a key id, under a platform key from configuration (OD-8; KMS later). |
| SMTP credentials | Platform configuration only (environment / secret store), never in the database or the repository |
| Webhook URLs and email recipients | Tenant configuration, treated as sensitive: never logged, never audited, never placed in Kafka payloads |
| Logs | Ids, classified error codes and timings only: no URLs, addresses, response bodies, payloads, DSNs, passwords or tokens. Enforced by tests. |

### 7.3 Failure handling

- **Database outage:** offsets stay uncommitted and the work is retried.
  No quarantine.
- **Kafka outage:** the relay retries. Rows stay unpublished, and the
  router's consumer lag grows.
- **Endpoint outage:** backoff, then dead-letter after the configured
  attempts.
- **Poison records:** quarantined before their offset commits; never
  dropped silently.

### 7.4 API response secrecy (conflict C-4)

The OpenAPI `NotificationChannel` schema returns `config` with
`additionalProperties: true`. Task 20 must never return a signing secret
after creation. The proposal is to return redacted configuration (OD-8),
which needs an approved OpenAPI change.

### 7.5 Egress policy (SSRF, OD-9)

- **HTTPS only.**
- **Blocked destinations:** loopback, private, link-local, unique-local,
  multicast, CGNAT and cloud metadata addresses. They are checked after DNS
  resolution **and at connect time**, to prevent DNS rebinding.
- **No redirects.**
- **Port allowlist.**
- **Test override:** a test-only configuration flag permits `http` and
  loopback, and is refused when an environment marker says production.

---

## 8. Migration and rollback plan (nothing applied)

**`0020_notification_delivery.sql`**: additive, developed **on top of
`0001`–`0019`**, and **not approved for deployment**. It inherits the
non-deployable status of `0018` and `0019` (B-3).

| Object | Content |
|---|---|
| `notification_channels` (ALTER, additive) | `created_at`, `verified_at`, `secret_ciphertext BYTEA NULL`, `secret_key_id TEXT NULL`. The existing columns, CHECK and RLS are unchanged. |
| `notification_dispatches` (new) | `id` (= `notification_id`), `tenant_id`, `alert_id` → `alerts`, `alert_event_id`, `notification_channel_id` → `notification_channels`, `channel_type`, `status` CHECK (`pending`, `in_flight`, `delivered`, `failed_permanent`, `dead_lettered`), `attempts`, `next_attempt_at`, `claimed_until`, `last_result_code`, `delivered_at`, `created_at`; UNIQUE (`alert_event_id`, `notification_channel_id`); RLS `tenant_isolation`; grants to `fddp_app` (`SELECT`, `INSERT`, `UPDATE`; no `DELETE`) |
| `notification_outbox` (new) | Same shape and grants pattern as `alert_event_outbox`, plus `available_at` |
| `notification_quarantine` (new) | Append-only, same pattern as `alert_engine_quarantine` |
| Role `fddp_notification_relay` | `LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS`, no password set by the migration, outbox `SELECT` plus delivery-column `UPDATE` only. Fail-closed if a pre-existing role has unsafe attributes (0019 pattern). |

**Rollback.** The repository's migrations are forward-only (`migrate.sh`
has no down step).

- **Disposable environments:** the addendum will carry a reviewed reverse
  script that drops the three new tables and the role, and drops the four
  added columns.
- **Shared environments:** none, since `0020` will not be applied there.
  If the owner later approves deployment, a separately reviewed rollback
  procedure becomes part of that approval.
- **Never modified:** Task 18/19 objects and `0001`–`0019`.

**Tests:**

- apply `0001`–`0020` to a scratch database and re-run them (idempotent
  runner);
- the role fail-closed checks;
- RLS cross-tenant denial on the new tables;
- `TestIntegration_MigrationRunner`, which already derives its count from
  the migration directory (Task 19 exception), so it needs no change.

---

## 9. Test plan and acceptance criteria

### 9.1 Test levels

- **Unit:** validation, egress guard, signing, backoff, classification,
  UUIDv5, log redaction.
- **Integration:** real PostgreSQL 16 for migrations, RLS, transactions and
  idempotency; kfake in-process Kafka for loop logic (**not** real-broker
  evidence).
- **Adapters:** `httptest` TLS receivers for webhooks, and an in-process
  SMTP test server for email (**not** real SMTP evidence).
- **Regression:** every existing suite still passes, with the frozen files
  unchanged.
- **Real infrastructure:** a kit that runs on a disposable stack with a
  real Kafka broker, a real SMTP sink and a real HTTPS receiver.

### 9.2 Status labels and criteria

Every criterion is reported as PASS, FAIL or NOT RUN. A local result never substitutes
for a real-infrastructure criterion.

| Id | Criterion | Level |
|---|---|---|
| NS-01 | Both EDD copies, ADR-0001 to ADR-0008, migrations `0001`–`0019`, `workers/alert-engine/**` and `workers/stream-worker/**` are byte-identical to the baseline | Regression |
| NS-02 | Only allowlisted files changed (§10), checked against the baseline tree | Regression |
| NS-03 | ADR-0009 (Proposed) records every EDD deviation and every owner decision | Review |
| NS-04 | READMEs of both components document configuration, guarantees and limits | Review |
| NS-05 | `tools/verify-structure.sh` and the docs lint pass | CI |
| NS-06 | Create an email channel → 201; the row has `verified = false`; tenant from the principal | Integration |
| NS-07 | Create a webhook channel → 201; the signing secret appears only in this response; stored as ciphertext | Integration |
| NS-08 | `slack` / `pagerduty` → 501, nothing stored | Integration |
| NS-09 | Invalid type, missing or extra config keys, too many recipients, invalid address → 400 with the field shape; nothing stored | Unit + Integration |
| NS-10 | Webhook URL that is not HTTPS, or that resolves to a blocked range → 400; nothing stored | Unit + Integration |
| NS-11 | A client-supplied `tenant_id` in the body is rejected or ignored, never used | Integration |
| NS-12 | Unauthenticated → 401; a role without permission (OD-4) → 403; nothing stored | Integration |
| NS-13 | Verify, webhook success: a signed test request is received; `verified = true` and `verified_at` set | Integration |
| NS-14 | Verify, webhook failure (5xx, timeout, blocked redirect) → classified error, `verified` unchanged, no secret or URL in the response | Integration |
| NS-15 | Verify, email: SMTP accept → verified per OD-7; SMTP reject → unchanged | Integration |
| NS-16 | Verify on another tenant's channel or an unknown id → identical 404 | Integration |
| NS-17 | `notification_channel.created` and `.verified` audit records are written in the same transaction; they contain no config, URL, recipient or secret | Integration |
| NS-18 | An audit write failure rolls back the channel mutation (500), as in the existing services | Integration |
| NS-19 | No response ever returns a stored signing secret after creation | Integration |
| NS-20 | API logs contain no URL, recipient, secret, token or DSN (log-scan test) | Integration |
| NS-21 | Router: a valid NEW event with two verified channels → two dispatch rows and two outbox rows; offset committed after the database commit | Integration (kfake) |
| NS-22 | Router: an ESCALATED event is routed like NEW | Integration |
| NS-23 | Router: a redelivered event → no new rows (unique key) | Integration |
| NS-24 | Router: a reminder (new event id, same `alert_id`) → new dispatch rows | Integration |
| NS-25 | Router: unverified channels and slack/pagerduty channels are not routed | Integration |
| NS-26 | Router: zero routable channels → no rows, `notification_unrouted` logged, offset committed | Integration |
| NS-27 | Router: an undecodable record or invalid UUIDs → quarantined before the offset commit; no dispatch | Integration |
| NS-28 | Router: an `alert_id` not visible under the event's tenant → quarantined (`unknown_alert`); never routed to another tenant's channels | Integration |
| NS-29 | Router: a database outage → retried, not quarantined, offset not committed; applied exactly once after recovery | Integration |
| NS-30 | Router: the tenant comes only from `metadata.tenant_id`, set with `SET LOCAL` | Integration |
| NS-31 | Router: two router instances with a rebalance → each (event, channel) dispatched once | Integration (kfake) |
| NS-32 | Router: routing follows OD-5 exactly (tenant-wide or per-rule) | Integration |
| NS-33 | Relay: publishes due rows (`available_at <= now()`) in `(available_at, seq)` order with acks=all and the specified key | Integration (kfake) |
| NS-34 | Relay: rows with `available_at` in the future are not published early | Integration |
| NS-35 | Relay: a broker outage → retries; nothing marked published; drains after recovery | Integration (kfake) |
| NS-36 | Relay: the event id is stable across relay retries | Unit + Integration |
| NS-37 | Relay role: privileges limited to outbox `SELECT` and delivery-column `UPDATE`; fail-closed on unsafe pre-existing attributes | Integration |
| NS-38 | Relay: a permanently undeliverable outbox row is quarantined, not retried forever, per the D15 classification | Integration |
| NS-39 | Worker: webhook 2xx → `delivered`; the request carries `X-FDDP-Notification-Id`, `X-FDDP-Event-Id` and a valid `X-FDDP-Signature` over the exact body | Integration |
| NS-40 | Worker: the signature verifies with the channel secret and fails with any other secret, or with a tampered body or timestamp | Unit |
| NS-41 | Worker: webhook 5xx, 408, 429 or a timeout → `pending`, attempts + 1, backoff applied, a new outbox row with attempt + 1 | Integration |
| NS-42 | Worker: webhook 4xx (other than 408/429) → `failed_permanent`, no retry | Integration |
| NS-43 | Worker: attempts exhausted → `dead_lettered`, `notification_dead_lettered` logged, counter incremented | Integration |
| NS-44 | Worker: redirects are not followed; blocked addresses at connect time are refused (DNS-rebinding test) | Integration |
| NS-45 | Worker: email 2xx accept → `delivered`; the message has the fixed subject format and a plain-text body | Integration |
| NS-46 | Worker: SMTP 4xx → transient; SMTP 5xx → permanent | Integration |
| NS-47 | Worker: a duplicate or stale `attempt_number` → no send, offset committed | Integration |
| NS-48 | Worker: an already delivered or failed row → no send | Integration |
| NS-49 | Worker: a live claim held by another worker → no concurrent send | Integration |
| NS-50 | Worker: a crash between send and Tx B → at most one re-send after claim expiry; the same notification id header | Integration |
| NS-51 | Worker: no database transaction is open during the network send (instrumented test) | Integration |
| NS-52 | Worker: a database outage in Tx A or Tx B → retried; no quarantine; correct after recovery | Integration |
| NS-53 | Worker: the tenant from the event must match the dispatch row under RLS, otherwise quarantine | Integration |
| NS-54 | Worker: logs contain no URL, recipient, body, secret or SMTP credential (log-scan test) | Integration |
| NS-55 | Worker: the response body is read up to the cap only and never logged | Unit |
| NS-56 | RLS: `fddp_app` with tenant A cannot see tenant B's channels, dispatches or outbox rows | Integration |
| NS-57 | `fddp_app` has no `DELETE` on the new tables; quarantine is append-only for runtime roles | Integration |
| NS-58 | Secrets at rest: the ciphertext decrypts only with the configured key; a wrong key id fails closed | Unit + Integration |
| NS-59 | Configuration validation: missing SMTP or key configuration fails startup with a non-revealing message | Unit |
| NS-60 | The egress test override is refused when the production marker is set | Unit |
| NS-61 | Kafka payloads (`NotificationDispatchEvent`) carry ids only; no config, recipients or URLs | Unit |
| NS-62 | The trace id is propagated from `alerts.triggered` through to the webhook header and logs (EDD §29) | Integration |
| NS-63 | Graceful shutdown (SIGTERM) of the router, relay and worker → exit 0, offsets committed for completed work | Integration |
| NS-64 | Metrics and log events exist for delivered, failed, dead-lettered, unrouted, quarantined and alert-to-delivery latency | Integration |
| NS-65 | Migration `0020` applies on `0001`–`0019` in a scratch database; re-running the runner is a no-op | Integration |
| NS-66 | `0020` is additive: no existing column, constraint, policy or grant from `0001`–`0019` changes | Integration |
| NS-67 | The reverse script cleanly removes the `0020` objects in a scratch database (disposable only) | Integration |
| NS-68 | `0020` is documented as not approved for deployment; its dependency on `0018`/`0019` is stated | Review |
| NS-69 | `TestIntegration_MigrationRunner` passes unchanged with `0020` present | Regression |
| NS-70 | All existing Go and Python suites pass (`go test`, with `-race` where the repository already uses it) | Regression |
| NS-71 | The `workers/alert-engine` suites pass unchanged | Regression |
| NS-72 | The `packages/audit` suites pass with the new registrations; the redaction tests cover the new resource | Regression |
| NS-73 | `go vet` and the existing CI workflows pass for both new modules | CI |
| NS-74 | **Real Kafka:** the router consumes real `alerts.triggered`, written by the Task 19 relay, and the relay publishes to real `notifications.dispatch` with the specified topic configuration | Real infra |
| NS-75 | **Real Kafka:** the worker's group commits offsets and resumes after a restart with no lost or duplicate deliveries beyond §6.3 | Real infra |
| NS-76 | **Real Kafka:** a broker outage during relay and dispatch → recovery and full drain; nothing quarantined | Real infra |
| NS-77 | **Real HTTPS receiver:** signed delivery and verification against a TLS receiver on the disposable stack | Real infra |
| NS-78 | **Real SMTP sink:** delivery to a real SMTP server on the disposable stack (OD-13) | Real infra |
| NS-79 | **Completion gate:** NS-74 to NS-78 all PASS **and** Task 19 AE-55 PASS on the same or an earlier real-infrastructure run | Gate |

The numbering NS-01 to NS-79 is contiguous; no criterion is reserved or
missing.

---

## 10. File allowlist

### 10.1 May change (after approval)

| Path | Change |
|---|---|
| `apps/notification-service/**` | New module: code, tests, `go.mod`, `go.sum`, `gen/`, README (replaces the scaffold README) |
| `workers/notification-dispatch-worker/**` | New module, as above |
| `packages/db-schema/migrations/0020_notification_delivery.sql` | New (not approved for deployment) |
| `packages/db-schema/README.md` | Document `0020`, roles and status |
| `packages/audit/schema.go` | Register `notification_channel` actions only |
| `packages/audit/notification_actions_test.go` | New tests |
| `packages/audit/redaction_test.go` | Additional cases only |
| `packages/audit/README.md` | Document the new actions |
| `packages/schema-contracts/README.md` | Producer and consumer columns for `alerts.triggered` and `notifications.dispatch` |
| `tools/verify-structure.sh` | Allow the two new `go.mod` files |
| `.github/workflows/go.yml` | Only if the existing path filters do not already run the new modules (they list both paths today) |
| `docs/architecture/ADR-0009-notification-service.md` | New, Proposed |
| `docs/architecture/Task_20_Decision_Addendum.md` | New, after owner decisions |
| `docs/architecture/README.md` | Index entries |
| `docs/architecture/Task_20_Scope_Proposal_Notification_Service.md` | This document (status updates only) |

### 10.2 Conditional (only if the named decision selects it)

| Path | Decision |
|---|---|
| `packages/rbac-policy/policy.yaml`, `policy_test.py`, `README.md` | OD-4, option A or C |
| `packages/schema-contracts/openapi/openapi.yaml` | OD-8 (redacted response shape), OD-6 (extra endpoints) |
| `tools/local-dev-stack/docker-compose.yml`, `README.md` | OD-13 (SMTP sink service) |
| `packages/schema-contracts/events/v1/notification_dispatch_event.proto` | Not expected (§2.2); only via an approved additive change |

### 10.3 Frozen

- `Feature_Drift_Detection_Platform_EDD.md` and
  `docs/architecture/Feature_Drift_Detection_Platform_EDD.md`
- `docs/architecture/ADR-0001` … `ADR-0008`, and
  `Task_19_Decision_Addendum.md`
- `packages/db-schema/migrations/0001`–`0019`
- `workers/alert-engine/**`, `workers/stream-worker/**`,
  `workers/archival-worker/**`
- All other `apps/**` except `apps/notification-service`
- `packages/drift-engine/**`, `packages/auth-middleware/**`
- Other `packages/schema-contracts/events/**` files
- `apps/web-dashboard/**`, `sdks/**`, `infra/**`
- The root `README.md` (stale — see C-1 — but outside Task 20)

---

## 11. Completion criteria

| Level | Requirement | Resulting status |
|---|---|---|
| Local | NS-01 to NS-73 PASS (real PostgreSQL, in-process Kafka, in-process SMTP, `httptest` TLS) | "Task 20 implemented; pending external verification" |
| Real infrastructure | NS-74 to NS-78 PASS on a disposable stack (real Kafka, real SMTP sink, real HTTPS receiver) **and** Task 19 AE-55 PASS (NS-79) | "Task 20 complete" |
| Never sufficient | kfake, mocks, compilation, unit tests or kit self-tests for NS-74 to NS-79 | — |
| Independent of completion | Approval of migrations `0018`, `0019` and `0020` for deployment; ADR-0008 and ADR-0009 acceptance | Separate owner decisions |

---

## 12. Risks and unresolved owner decisions

### 12.1 Owner decisions required before implementation

| Id | Decision | Options | Recommendation |
|---|---|---|---|
| OD-1 | Task 20 identity | A: Notification Service (this proposal). B: baseline-statistics producer first. C: Alerts API first. | **A** (roadmap order). Schedule B and C next, in an owner-chosen order. |
| OD-2 | Start before the Task 19 real-Kafka gates pass? | A: start local implementation now; real-infra completion requires AE-55. B: wait for AE-55. | **A** |
| OD-3 | Develop `0020` on top of unapproved `0018`/`0019` | A: yes, non-deployable (the Task 19 precedent). B: wait for approvals. | **A** |
| OD-4 | RBAC for channels (`policy.yaml` has no resource) | A: add `notification_channel` with grants mirroring `alert_rule`. B: authorize with the existing `alert_rule` grants, without editing `policy.yaml`. C: add the resource, owner/admin only. | Owner choice. **B** avoids a policy change, but couples two concepts. **A** or **C** are cleaner but edit a Task 7 canonical file (an EDD §23 deviation). |
| OD-5 | Routing | A: every verified channel of the tenant receives every alert. B: a per-rule channel mapping (needs a table and an API not in §24, and reverses ADR-0007 D-5). | **A** for Task 20; B as a later task. A deviation from §21's "per-rule config" is recorded. |
| OD-6 | Channel endpoints beyond §24 (list, get, delete, disable) | A: §24 only. B: add list and delete. | **A** (scope control). Note: without delete, a channel cannot be removed. |
| OD-7 | Email verification meaning | A: SMTP acceptance of a test message. B: a confirmation token (needs an endpoint not in §24). | **A**, with the documented limitation that it does not prove mailbox ownership |
| OD-8 | Signing-secret storage and response shape | A: AES-256-GCM under a configured platform key with a key id; shown once; responses redacted (OpenAPI change). B: wait for KMS. | **A** |
| OD-9 | Egress policy | As §7.5 | Approve as written |
| OD-10 | Retry mechanics | A: PostgreSQL-scheduled retries (`available_at`) through the outbox. B: Kafka delay topics. Maximum attempts and backoff schedule (e.g. 8 attempts, 30 s base, ×2, jitter, 1 h cap). | **A**, with the schedule to be confirmed |
| OD-11 | Deliver reminders (Task 19 D5) as notifications | Yes / no | **Yes** — that is their purpose |
| OD-12 | Audit scope | Channel create and verify audited; deliveries not | Approve |
| OD-13 | Real SMTP sink for verification | A: add a Mailpit-class service to `tools/local-dev-stack`. B: kit-only container. | **B** (no repository change) |
| OD-14 | Service split | Router and relay in `apps/notification-service`, adapters and retry in `workers/notification-dispatch-worker` (EDD §12 vs §17.2/§18) | Approve |
| OD-15 | `notifications.dispatch` partitions, RF and key | Key `lower(tenant):lower(channel)`; partitions configurable (e.g. 6), RF configurable | Approve |

### 12.2 Risks

| Risk | Mitigation / residual |
|---|---|
| Duplicate deliveries (crash after send) | Idempotency header for webhooks; email duplicates are possible. Documented as at-least-once. |
| SSRF through tenant webhook URLs | §7.5 egress policy with connect-time checks; tests NS-10 and NS-44 |
| Secret leakage (logs, audit, API, Kafka) | Allowlisted audit fields, log-scan tests, ids-only events, one-time reveal |
| Interim key management without KMS | A single platform key from configuration; rotation is a later task |
| No alerts fire end to end (no baseline statistics) | Synthetic-event verification; schedule the producer (OD-1) |
| Reminder repetition without an Alerts API | Bounded by the suppression window; the Alerts API follows |
| Application-level tenant isolation; the relay role reads all tenants' outbox rows | Documented, consistent with ADR-0008. ADR-0005 remains the hardening path. |
| Growing real-infrastructure verification debt (Task 19 gates, AE-79, Task 20 gates) | NS-79 ties Task 20 completion to AE-55 |
| Unapproved migration chain (`0018` → `0019` → `0020`) | No deployment; explicit status in every report |
| Slow tenant endpoints causing backlog | Per-request timeouts, bounded concurrency, lag metrics |
| Email deliverability (SPF/DKIM) | Out of scope; platform SMTP relay responsibility |

---

## 13. Conflicts found and how they are handled

No conflicting requirement was silently overwritten.

| Id | Conflict | Handling |
|---|---|---|
| C-0 | **No existing Task 20 specification** in the repository. Outside the repository, the Task 19 scope specification's diagram labels the Notification Service "future Task 20" while asking the owner to confirm numbering. | Consistent with this proposal. Numbering confirmation is OD-1. |
| C-1 | The root `README.md` "Current Status" still says "Phase 0 … Task 1 and Task 2 are complete" | A stale document; outside Task 20 (frozen). Recommended for a separate documentation fix. |
| C-2 | EDD §21 routes "per-rule config"; ADR-0007 D-5 removed channel references from rules | OD-5 |
| C-3 | EDD §24 defines channel endpoints; `policy.yaml` (EDD §23) has no channel resource | OD-4 |
| C-4 | The OpenAPI `NotificationChannel` returns `config`, which could expose secrets, against EDD §28 | OD-8 (redacted response) |
| C-5 | EDD §18 puts a Dedup/Suppression Filter in the notification pool; ADR-0008 assigns suppression to the engine | Follow ADR-0008: the notification path deduplicates deliveries only |
| C-6 | EDD §17.2/§21 imply Kafka-driven retry; this proposal schedules retries in PostgreSQL | OD-10, recorded as a deviation in ADR-0009 |
| C-7 | `notification_dispatch_event.proto` says it is "produced by Notification Workers and consumed by channel adapters"; here the service's relay produces it and the dispatch worker hosts the adapters | Same topology at component granularity. The README tables are updated; the proto is unchanged. |

---

## 14. Evidence index

| Claim | Source |
|---|---|
| Phase 3 composition and order | EDD §33 |
| Notification responsibilities | EDD §12 (Notification Service), §18 (Notification Worker Pool), §21 (dispatch, retry, dead-letter) |
| Topics | EDD §17.2: `alerts.triggered`, `notifications.dispatch` |
| Endpoints | EDD §24 "Notification Channels"; `openapi.yaml` lines for `/notification-channels` |
| Signed webhooks; secrets | EDD §10 ("Webhook signature verification for outbound alerts"), §28 |
| Data model | EDD §15.2 `notification_channels`; §16 `NOTIFICATION_DISPATCH`; migration `0009`; RLS in `0013` |
| Scaffold status | `apps/notification-service/README.md`, `workers/notification-dispatch-worker/README.md` |
| Alert publication contract | ADR-0008 D11; `workers/alert-engine/README.md`; `alert_triggered_event.proto` |
| Downstream gaps | ADR-0008 "Consequences"; ADR-0003 §7 (no baseline statistics); `apps/baseline-service/README.md` ("No statistics") |
| ADR statuses | ADR-0001, ADR-0002, ADR-0003 Accepted; ADR-0004, ADR-0006, ADR-0007, ADR-0008 Proposed; ADR-0005 Draft |
| RBAC resources | `packages/rbac-policy/policy.yaml` |
| Audit registry | `packages/audit/schema.go` (`auditSchemas`) |
| CI paths already listing both components | `.github/workflows/go.yml`, `tools/verify-structure.sh` |

*No implementation, test, migration, configuration, workflow or EDD change
was made in preparing this proposal. Task 19 remains implemented, pending
external verification. Task 20 has not been started.*
