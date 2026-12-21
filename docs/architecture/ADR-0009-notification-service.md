# ADR-0009: Notification Service (email and signed webhooks)

**Status:** Accepted (owner, 2026-12-10, review pack R-07, after run #10:
NS-86 PASS on real infrastructure). The owner earlier approved the
decisions for implementation by approving
[`Task_20_Final_Scope_Proposal_Notification_Service.md`](Task_20_Final_Scope_Proposal_Notification_Service.md)
(SHA-256 `c4e74a3b6fc8d071b477ddc7fe81fbc3b187c54e4b38f7a08337a42390239a45`).
**Date:** Task 20
**Scope:** `apps/notification-service`, `workers/notification-dispatch-worker`,
`packages/notification-delivery`, migration `0020`, RBAC resource
`notification_channel`, three audited actions in `packages/audit`.
**Task 20 status:** implemented and **externally verified** — NS-81 to
NS-85 pass on real infrastructure and Task 19 AE-55 passes (NS-86 PASS,
most recently in run #10, 2026-12-10).

## Context

EDD §33 Phase 3 calls for a Notification Service ("email + webhook first,
Slack/PagerDuty next"); FR-7 and §21 route alerts to channels with retry,
backoff and dead-lettering; §24 lists `POST /v1/notification-channels` and
`POST /v1/notification-channels/{id}/verify`. After Task 19 the alert
engine publishes `AlertTriggeredEvent` to `alerts.triggered`, but nothing
consumed it, `notification_channels` held only `type`, `config` and
`verified`, and `notifications.dispatch` had no producer or consumer.

## Decisions (OD-1 to OD-16, as approved)

| Id | Decision |
|---|---|
| OD-1 | Task 20 is the Notification Service for email and signed webhooks; Slack and PagerDuty answer 501 and store nothing. |
| OD-2 | Local development may start before Task 19 AE-55; Task 20 cannot complete before AE-55 passes (NS-86). |
| OD-3 (+A1) | Migration `0020` on top of the unapproved `0018`/`0019`, with composite tenant-aware foreign keys (`UNIQUE (tenant_id, id)` on `alerts` and `notification_channels`). Disposable databases only. *(Update: `0018`–`0020` were approved for deployment by the owner on 2026-12-10; see `packages/db-schema/README.md` "Deployment approval".)* |
| OD-4 | New RBAC resource `notification_channel`, owner and admin only (create, read, update, delete); other roles implicitly denied. |
| OD-5 | Tenant-wide routing: every verified, enabled email/webhook channel of a tenant receives every alert of that tenant. Per-rule routing is excluded. |
| OD-6 | `DELETE /v1/notification-channels/{id}`: audited, idempotent soft-disable; pending dispatches end `failed_permanent` (`channel_disabled`) in the same transaction; the worker re-checks at claim time. |
| OD-7 | One recipient per email channel; 8-character base32 code (≥ 40 bits), keyed hash only, 15-minute expiry, at most 5 failed attempts, constant-time comparison, 60 s resend limit; never logged, audited or returned. |
| OD-8 | 32-byte signing secret shown once after commit (`Cache-Control: no-store`); AES-256-GCM with random nonce, key id and AAD bound to tenant and channel; redacted responses; fail closed; interim until a KMS exists. |
| OD-9 | HTTPS only, operator port allowlist (default 443), no userinfo or fragment, ≤ 2,048 characters, no redirects, `Proxy = nil`, connect-time IP validation of the actual address; test override only with `FDDP_ENVIRONMENT=test`. |
| OD-10 | PostgreSQL-scheduled retries through the outbox: 8 attempts, 30 s base, ×2, full jitter, 1 h cap, bounded `Retry-After`; stable `X-FDDP-Notification-Id`; deterministic `Message-ID`; email is at-least-once. |
| OD-11 | Task 19 reminders (new event id, same alert) are delivered as new notifications. |
| OD-12 | Audit `notification_channel.created`, `.verified`, `.disabled`, each in the mutation's own transaction, with identifiers and status fields only. |
| OD-13 | A real SMTP sink only in the external verification kit; a minimal in-repository SMTP responder (`smtptest`) for local tests, never SMTP evidence. |
| OD-14 | API, router and relay in `apps/notification-service`; consumption, adapters and retries in `workers/notification-dispatch-worker`. |
| OD-15 | `notifications.dispatch`: configurable partitions (default 6) and RF (default 1); key = hex SHA-256 of `lower(tenant):lower(channel)`; created only if missing, never altered (`topic_config_mismatch` is logged). |
| OD-16 | Shared module `packages/notification-delivery` for signing, egress protection, secret crypto, SMTP and retry policy; no duplicated security code. |

Implementation decisions taken within this scope (D-1 to D-14) are
recorded in [`Task_20_Decision_Addendum.md`](Task_20_Decision_Addendum.md).

## Data flow and transaction boundaries

```text
alert-engine relay → alerts.triggered → router (Tx R) → notification_dispatches + notification_outbox
notification_outbox → relay (Tx L1 select; produce; Tx L2 mark) → notifications.dispatch
notifications.dispatch → worker (Tx A claim; send; Tx B record + next outbox row) → webhook / SMTP
channel API: Tx C | Tx V1, send, Tx V2 | Tx E1, send, Tx E2 | Tx D
```

**Invariant:** no HTTP, SMTP or Kafka produce happens while a database
transaction is open (verified by instrumented tests, NS-51). Kafka offsets
are committed only after the record's database work committed.

## Recorded EDD deviations

| Source | Says | Task 20 does | Reason |
|---|---|---|---|
| EDD §21 | Routing per rule config | Tenant-wide routing (OD-5) | Keeps ADR-0007 D-5; per-rule routing is a later task |
| EDD §21, §17.2 | Kafka-driven retry, dead-letter | PostgreSQL-scheduled retries through the outbox; dead-letter is a row status plus a log event | Deterministic scheduling (OD-10) |
| EDD §23 | Six resources | Seventh resource `notification_channel` (owner and admin) | OD-4; least privilege for outbound destinations |
| EDD §24 | Create and verify only | Adds `DELETE` (soft-disable) | OD-6; revocation |
| EDD §25 | Package list | Adds `packages/notification-delivery` | OD-16; precedent `packages/audit` |
| EDD §28 | Secrets in a secrets manager | Configured-key AES-256-GCM, interim | No KMS exists |
| EDD §18 | Dedup/suppression in the notification pool | The engine owns suppression; delivery deduplication only | ADR-0008 |
| OpenAPI | `NotificationChannel` returns `config` | Redacted config; one-time secret | EDD §28. The contract file update was **blocked** (Decision Addendum B-9); Amendment A2 resolved it, and `openapi.yaml` now carries the redacted config, the one-time `signing_secret` and the `DELETE` operation. |

## Isolation model and trust assumptions

- **Application-level tenant isolation is not a complete security
  boundary.** RLS on the new tables filters by `app.tenant_id`, which any
  `fddp_app` session can set (`0013`: "an application-layer contract"). RLS
  is defense in depth: it catches queries under the correct context that
  omit a tenant predicate; it does **not** prevent tenant spoofing by code
  that sets the wrong tenant, whether by a bug or a compromise.
- **Tenant authenticity.** The API takes the tenant only from
  signature-verified OIDC claims. The router and the worker take it from
  `metadata.tenant_id`, which is trustworthy **only to the extent that
  broker produce access is controlled**. The dev-stack broker is plaintext
  with no ACLs. **Authenticated Kafka access and ACLs restricting produce
  on `alerts.triggered` and `notifications.dispatch` are production
  prerequisites**, outside Task 20. The router's alert-visibility check
  (`unknown_alert`) and the worker's (`unknown_dispatch`) are consistency
  checks, not proof of authenticity.
- **Composite foreign keys** make it impossible for a dispatch or outbox
  row to reference another tenant's alert, channel or dispatch. They do
  not solve the caller-settable context, the shared `fddp_app`, TimescaleDB
  chunk exposure (ADR-0004/ADR-0005) or the relay role's cross-tenant
  read.
- **Relay role.** `fddp_notification_relay` reads every tenant's outbox
  rows, which contain ids only; it may update only the delivery columns.
- **Routing exposure (OD-5).** Every verified, enabled channel of a tenant
  receives every alert of that tenant, including feature names and values.
- **Interim key management.** Signing secrets are encrypted with
  configured keys from the runtime environment until a KMS or secrets
  manager exists (EDD §28); keys are never committed.
- **Email duplicates.** Delivery is at-least-once end to end; email in
  particular can duplicate after a crash between SMTP acceptance and
  recording, despite the deterministic `Message-ID`.

## Consequences

- Alerts reach tenants' verified email and webhook channels with signed,
  idempotency-keyed webhooks, SSRF-protected egress and bounded retries.
- Migration `0020` was **not approved for deployment** when Task 20 was
  built (it depends on `0018`/`0019`); it is now approved for deployment (owner, 2026-12-10; see the "Deployment approval" table in `packages/db-schema/README.md`).
  Its reverse script is for disposable databases only and lives only in the Decision Addendum and an
  `apps/notification-service` test fixture.
- Local evidence (kfake, `httptest`, `smtptest`) never counts for NS-81 to
  NS-85; Task 20 completion requires the external real-infrastructure run
  and Task 19 AE-55 (NS-86).
- Residual risks: duplicate deliveries after crashes; a tenant-controlled
  public endpoint receives that tenant's own alert data by design;
  head-of-line delay for channels sharing a partition; one verification
  mail per minute per channel.
