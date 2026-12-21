# Task 20 Final Scope Proposal: Notification Service (email and signed webhooks)

> **Status: Approved by the owner** as the authoritative Task 20 scope
> (approved text SHA-256
> `c4e74a3b6fc8d071b477ddc7fe81fbc3b187c54e4b38f7a08337a42390239a45`; this
> status note is the only later change). **Task 20: implemented; pending
> external verification** — NS-81 to NS-85 and NS-86 (Task 19 AE-55) have
> not been run. Implementation decisions and blockers are in
> `Task_20_Decision_Addendum.md`. **Amended by
> `Task_20_Scope_Amendment_A2.md`** (B-9, B-11 and D-3), which narrowly
> extends §12.1 and adds two §12.2 exceptions.
> Task 19 remains **implemented; pending external verification**.

| Field | Value |
|---|---|
| Task | Task 20 — Notification Service: tenant notification channels (email, signed webhook) and at-least-once alert delivery |
| EDD basis | §33 Phase 3 "Notification Service (email + webhook first, Slack/PagerDuty next)"; FR-7; FR-11; §10; §12; §16; §17.2; §18; §21; §23; §24 "Notification Channels"; §28; §29 |
| Source baseline | `FDDP_Task19_Complete_Source.zip`, SHA-256 `480a9e66cd550f94e950d74d79b52239e28b3f760f03d0db897f101396e54b19` (353 files) |
| Authoritative EDD | `docs/architecture/Feature_Drift_Detection_Platform_EDD.md`, SHA-256 `7e1b023119e78a84f67471f934991c257cc553294d73cfdbcb6524481e1e5e94`, byte-identical to the root copy; both frozen |
| Supersedes for approval | `Task_20_Scope_Proposal_Notification_Service.md` (SHA-256 `fde964c0…5fe295fe59`) and `Task_20_Scope_Proposal_Amendment_A1.md` (SHA-256 `effda682…fea5e259`). Both are **preserved unchanged** as historical review artifacts. |
| Task 19 gates | AE-65, AE-66, AE-67, AE-68, AE-55 and the separate AE-79 have **not** been run on real infrastructure |
| Migrations | `0018` awaits sign-off; `0019` is not approved for deployment; `0020` is **proposed only**, does not exist, and may be tested **only against disposable databases** until separately approved |
| Prepared | 2026-10-17, by repository inspection. No source, test, generated, migration, workflow or EDD file was changed. Nothing was applied, started, deployed or committed. |

---

## 1. Objective and rationale

Task 20 delivers the last unbuilt Phase 3 component of EDD §33:

1. **Channels.** Tenant Owners and Admins register, verify and disable
   notification channels of type **email** (one recipient) and **webhook**
   (HTTPS, HMAC-signed).
2. **Routing.** Every `AlertTriggeredEvent` on `alerts.triggered`,
   including Task 19 reminders, is routed to all verified, enabled channels
   of the alert's tenant. Each routing creates a durable delivery record.
3. **Delivery.** A dispatch worker delivers each record with retries
   scheduled in PostgreSQL, exponential backoff, dead-lettering and an ops
   signal.

### Why this task comes next

- EDD §33 Phase 3 has four items. Three already exist in the repository:
  - Alert Rule Service — Task 18, ADR-0007 (Proposed);
  - Alert Engine — Task 19, ADR-0008 (Proposed; pending external
    verification);
  - audit logging via the event bus — ADR-0006 (Proposed).
- `apps/notification-service` and `workers/notification-dispatch-worker`
  are empty scaffolds.
- `alerts.triggered` has a producer but no consumer.
- The full evidence is in §1 and §14 of the original proposal, which is
  preserved.

---

## 2. Recorded owner decisions

These are the owner's **selected preferences**. They take effect only
when this document is approved.

| Id | Selected | Summary |
|---|---|---|
| OD-1 | A | Task 20 = Notification Service (email and signed webhooks) |
| OD-2 | A | Local development may begin before Task 19 AE-55 passes; Task 20 cannot be declared complete until AE-55 passes (NS-86) |
| OD-3 | A + A1 | Migration `0020` is developed on top of `0018`/`0019` (not approved for deployment), with composite tenant-aware foreign keys |
| OD-4 | C | A new RBAC resource, `notification_channel`; **Owner and Admin only** |
| OD-5 | A | Tenant-wide routing to verified, enabled email and webhook channels; limitation documented; per-rule routing excluded |
| OD-6 | B | Audited, idempotent soft-disable endpoint; pending deliveries end `failed_permanent` without sending |
| OD-7 | B | One recipient per email channel; confirmation code (hash only, 15-min expiry, 5 attempts, constant-time comparison); never logged or audited |
| OD-8 | A | 32-byte secret, shown once after commit; AES-256-GCM with random nonce, key id and tenant/channel-bound AAD; redacted responses; fail closed; interim until a KMS exists |
| OD-9 | A | HTTPS only, port policy, no userinfo, no redirects, environment proxies ignored, connect-time IP validation, blocked ranges; the test override is unavailable in production |
| OD-10 | A | PostgreSQL-scheduled retries through the outbox: 8 attempts, 30 s exponential base, full jitter, 1 h cap, bounded `Retry-After`; stable idempotency key; deterministic `Message-ID`; email at-least-once |
| OD-11 | Yes | Task 19 reminders are delivered as notifications |
| OD-12 | Yes | Audit create, successful verify and disable, each in the mutation's own transaction; identifiers and status fields only |
| OD-13 | A | Real SMTP sink only in the external verification kit; a minimal in-repository SMTP responder for local tests (not SMTP evidence) |
| OD-14 | A | API, router and relay in `apps/notification-service`; consumption, adapters and retries in `workers/notification-dispatch-worker` |
| OD-15 | A | `notifications.dispatch`: configurable partitions and RF; tenant/channel key; created only if missing; never altered |
| OD-16 | A | Shared module `packages/notification-delivery` for signing, egress protection, secret encryption and the SMTP client; no duplicated security code |

---

## 3. Baseline Task 20 builds on (verified)

| Item | Location | Fact relied on |
|---|---|---|
| `notification_channels` | Migration `0009`; RLS in `0013` | `id`, `tenant_id`, `type` CHECK (`slack`, `pagerduty`, `webhook`, `email`), `config` JSONB NOT NULL, `verified`. Policy `tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid`. `fddp_app` has SELECT/INSERT/UPDATE/**DELETE** (`0013`). |
| `alerts` | `0008`, `0019` | Read-only for Task 20. Task 19 columns are untouched. |
| `AlertTriggeredEvent`, `NotificationDispatchEvent` | `packages/schema-contracts/events/v1/` | Unchanged. The dispatch event carries ids only. |
| Tenant context pattern | `apps/alert-rule-service/repository_pgx.go` | Begin → `SET LOCAL app.tenant_id` → work → `audit.Record(ctx, tx, …)` → commit |
| Audit registry | `packages/audit/schema.go` (`auditSchemas`); `redaction_test.go` `TestAUD02_EveryRegisteredActionAccepted` compares the registry size with `validEvents()` | New actions need matching test entries |
| RBAC | `packages/rbac-policy/policy.yaml` (embedded by `policy.go`), `validate_policy.py` (pins `EXPECTED_RESOURCES` and `EXPECTED_MATRIX`; "30 cells"), `policy_test.go`, `README.md` ("5 roles × 6 resource types") | There is no `policy_test.py`. `policy.yaml`'s header comment contains a stale reference to that name. |
| Outbox/relay and quarantine SQL patterns | `0019` (`alert_event_outbox` with `alert_event_outbox_insert` / `alert_event_outbox_relay` policies; `alert_engine_quarantine` append-only with an immutability trigger) | Reused as patterns, not modified |
| Migration runner test | `packages/audit/integration_test.go` `migrationFiles(t)` | Derives files from the directory; no change needed for `0020` |
| CI | `.github/workflows/go.yml` lines 11–14 | Discovers `go.mod` files automatically; **no workflow change** |
| Structure check | `tools/verify-structure.sh` | `LEAF_DIRS` and `ALLOWED_GO_MODULES` are explicit lists; both need entries |
| Observability | — | No metrics library exists in the repository; Task 20 emits **structured log events** (EDD §29 metrics backends remain future work) |
| Kafka (dev stack) | `tools/local-dev-stack/README.md` | Plaintext; no authentication or ACLs |

---

## 4. In-scope work

### 4.1 `packages/notification-delivery` (new Go module, OD-16)

It is a pure library: no `main`, no database or Kafka access, and no
dependency on any `apps/*` or `workers/*` (EDD §25 rule).

| Area | Contents |
|---|---|
| Egress guard | URL validation and a connect-time IP check in `net.Dialer.Control` (§8.3) |
| Webhook client | `http.Client` with `Transport.Proxy = nil`, a `CheckRedirect` that never follows, timeouts, a response cap, and result classification |
| Signer | `X-FDDP-Signature` generation and verification helpers (§5.4) |
| Secret crypto | Generation (`crypto/rand`), AES-256-GCM sealing and opening with key id and AAD, keyring parsing, fail-closed errors (§8.2) |
| SMTP client | `net/smtp`; STARTTLS required outside tests; message builder with CR/LF-safe headers, deterministic `Message-ID`, plain text (§5.5) |
| Retry policy | Pure function for backoff, full jitter, cap and `Retry-After` bounding (§9) |
| Verification code | Generation (8 base32 characters, 40 bits, `crypto/rand`); hash = `0x01 ‖ key_id ‖ 0x00 ‖ HMAC-SHA-256(K_code, tenant_id ‖ 0x00 ‖ channel_id ‖ 0x00 ‖ code)` with `K_code = SHA-256("fddp/verification-code/v1" ‖ K)` derived from the keyring key `K` (domain-separated from secret encryption); `hmac.Equal` comparison |

**Dependencies:** standard library only. No new third-party modules are
expected; adding one requires owner approval.

### 4.2 `apps/notification-service` (new Go module, OD-14)

1. **Channel API** — OIDC bearer through `packages/auth-middleware`, as in
   `apps/alert-rule-service`. API keys are not accepted. The endpoints are
   in §5.
2. **Router loop** — consumer group `notification-router` on
   `alerts.triggered`; enabled separately (§7.2).
3. **Outbox relay loop** — role `fddp_notification_relay`; enabled
   separately; publishes `NotificationDispatchEvent` to
   `notifications.dispatch` (§7.3).
4. **Topic creation** for `notifications.dispatch` only if it is missing
   (OD-15):
   - `NOTIFICATIONS_TOPIC_PARTITIONS` (default 6) and
     `NOTIFICATIONS_TOPIC_REPLICATION_FACTOR` (default 1, for local use);
   - an existing topic with a different configuration is logged
     (`topic_config_mismatch`) and **never altered**;
   - `alerts.triggered` is never created by Task 20.
5. Module-local generated protobuf code (`gen/eventsv1`, `gen/generate.sh`),
   as the existing workers do.

### 4.3 `workers/notification-dispatch-worker` (new Go module, OD-14)

- Consumer group `notification-dispatch` on `notifications.dispatch`.
- The claim → send → record cycle in §7.4, using
  `packages/notification-delivery` adapters.
- Retry scheduling (§9), dead-lettering and ops log events.

### 4.4 RBAC (OD-4 = C)

Add resource `notification_channel`:

| Role | Grants on `notification_channel` |
|---|---|
| owner | create, read, update, delete |
| admin | create, read, update, delete |
| ml_engineer, viewer, billing_admin | none (implicit deny) |

**Endpoint → action mapping:**

| Endpoint | Action |
|---|---|
| `POST /v1/notification-channels` | `create` |
| `POST /v1/notification-channels/{id}/verify` | `update` |
| `DELETE /v1/notification-channels/{id}` | `delete` |

`read` is granted for completeness, but no read endpoint is in scope.

**Files that change:**

- `policy.yaml` — the resource and grants; correct the stale
  `policy_test.py` comment to `validate_policy.py`;
- `validate_policy.py` — `EXPECTED_RESOURCES`, `EXPECTED_MATRIX`, and the
  docstring's cell count "30 (5 roles x 6 resources)" → 35, 6 → 7
  resources;
- `policy_test.go` — new tests for the resource;
- `README.md` — "5 roles × 6 resource types" → 7, plus the deviation note.

This is a recorded **EDD §23 deviation** (in ADR-0009). Grants on the
existing six resources are unchanged, which NS-08 checks.

### 4.5 Audit (OD-12)

Register resource `notification_channel` in `packages/audit/schema.go`:

| Action | Payload sides and fields |
|---|---|
| `notification_channel.created` | snapshot (after): `id`, `type`, `verified`, `disabled`, `created_at` |
| `notification_channel.verified` | before `{verified:false, verified_at:null}`; after `{verified:true, verified_at}` |
| `notification_channel.disabled` | before `{disabled_at:null}`; after `{disabled_at}` |

- **Summaries** are fixed strings with no tenant text.
- **The principal** is the OIDC principal.
- **Never recorded:** `config`, URLs, hosts, recipients (masked or not),
  secrets, ciphertext, verification codes or hashes, message bodies.
- **Not audited:** failed verifications, repeated no-op calls and
  deliveries.

### 4.6 Migration `0020_notification_delivery.sql` (OD-3)

See §10. It is proposed only and is not created until approval.

### 4.7 Documentation

- `docs/architecture/ADR-0009-notification-service.md` (Proposed).
- `docs/architecture/Task_20_Decision_Addendum.md`, which carries the
  reverse script (§10.3).
- READMEs of the three new modules, `packages/db-schema`, `packages/audit`,
  `packages/rbac-policy` and `packages/schema-contracts`.
- The `docs/architecture/README.md` index.

---

## 5. API contract changes (`openapi.yaml`, notification-channel paths only)

### 5.1 Common rules

- **Tenant:** taken only from the verified OIDC principal; any
  `tenant_id` in a request body is rejected (400) and never used.
- **Status codes:**

  | Condition | Status |
  |---|---|
  | Missing or invalid token | 401 |
  | Role lacks the action | 403 (checked before any SQL) |
  | Not found, or another tenant's | 404 — identical body and timing class |
  | Validation failure | 400 with the existing `{"errors":[{"field","message"}]}` shape |
  | Any internal fault, including an audit failure | 500 with a generic message |
- **Response bodies never contain** a secret (except §5.2), URL, full
  recipient, ciphertext or code.

### 5.2 `POST /v1/notification-channels` (`create`)

| Type | `config` (exact keys) | Rules |
|---|---|---|
| `email` | `{ "recipient": "<address>" }` | One address, ≤ 254 chars, parsed by `net/mail`, no display name, no CR/LF |
| `webhook` | `{ "url": "https://…" }` | §8.3 URL rules, checked at creation (syntax, scheme, port, userinfo, length; DNS answers are checked again at connect time) |
| `slack`, `pagerduty` | — | **501**, nothing stored |

**201** — `NotificationChannelCreated`:

- `id`, `type`, `verified:false`, `disabled:false`, `created_at`;
- `config` **redacted**: email `{ "recipient_masked": "a***@example.com" }`,
  webhook `{ "url_host": "hooks.example.com" }`;
- webhook only: `signing_secret` (`whsec_` + base64url of 32 bytes).

**Disclosure rules:**

- The secret is returned **exactly once**, after the transaction commits.
- Response header `Cache-Control: no-store`.
- No other response, log, audit record or Kafka message ever contains it.

### 5.3 `POST /v1/notification-channels/{id}/verify` (`update`)

**Webhook** (no body):

| Outcome | Response |
|---|---|
| Signed test delivery (§5.4, `"test": true`) answered 2xx | **200** redacted `NotificationChannel` with `verified:true` |
| Failure | **422** `verification_failed` with a coarse class only: `unreachable_or_blocked`, `rejected` (non-2xx), `timeout`. Blocked and unreachable are deliberately merged to avoid an internal-address oracle. |

**Email:**

- **Step 1, no body.** Generates a code (8 characters, base32, ≥ 40 bits of
  entropy), stores only its hash, sets expiry to now + 15 min and resets
  attempts to 0, then sends the code. Response: **202**
  `{ "status": "code_sent" }`. A new step 1 within 60 s of the previous
  one → **429**.
- **Step 2, `{ "code": "…" }`.** Compared in constant time:

  | Outcome | Response |
  |---|---|
  | Match within expiry and attempts | **200**, verified |
  | Wrong code | **422** `invalid_code`; attempts incremented |
  | More than 5 failed attempts | **422** `code_exhausted`; code invalidated |
  | Expired | **422** `code_expired` |
  | No pending code | **422** `no_pending_code` |

**Either type:**

- Already verified → **200** no-op (not audited).
- Disabled → **409** `channel_disabled`.

### 5.4 Webhook request format (worker deliveries and verification)

**Request:** `POST` with `Content-Type: application/json`, a fixed
`User-Agent: FDDP-Notifications/1`, and these headers:

| Header | Content |
|---|---|
| `X-FDDP-Notification-Id` | Stable idempotency key across all attempts |
| `X-FDDP-Event-Id` | The alert event id |
| `X-FDDP-Delivery-Attempt` | The attempt number |
| `X-FDDP-Trace-Id` | Propagated trace id |
| `X-FDDP-Signature` | `t=<unix seconds>,v1=<hex HMAC-SHA-256(secret, t + "." + raw body)>`. Receivers are advised a 5-minute tolerance. |

**Body:** `schema_version`, `notification_id`, `event_id`, `alert_id`,
`alert_rule_id`, `model_id`, `model_version_id`, `feature_name`,
`metric_type`, `threshold`, `observed_value`, `consecutive_breach_count`,
`severity`, `status`, `occurred_at`, `test`.

### 5.5 Email message format

| Element | Content |
|---|---|
| From | Platform-configured |
| To | The single recipient |
| Subject | Fixed text plus severity and alert id; no tenant-defined text |
| Headers | `Date`, `Auto-Submitted: auto-generated`, `Message-ID: <{notification_id}@{SMTP_MESSAGE_ID_DOMAIN}>` (deterministic per notification) |
| Body | `text/plain; charset=utf-8`; the same fields as §5.4, with control characters stripped from tenant-derived values. Verification mail contains the code in the body only. |

### 5.6 `DELETE /v1/notification-channels/{id}` (`delete`, OD-6)

- **204** on the first call: sets `disabled_at`, records the audit entry,
  and marks the channel's `pending` dispatches `failed_permanent`
  (`channel_disabled`), all in one transaction.
- **204** on repeats: no-op, not audited.
- A dispatch already `in_flight` cannot be recalled. The worker re-checks
  at claim time (§7.4).
- The row is retained for delivery history.

---

## 6. Explicit exclusions

| Excluded | Reason |
|---|---|
| Slack and PagerDuty adapters (API returns 501) | EDD §33 "next" |
| Per-rule routing, rule → channel mappings | OD-5; keeps ADR-0007 D-5 |
| Channel list, get or update endpoints; secret rotation endpoint | Not selected (OD-6 = B only). A lost secret → disable and create a new channel. |
| Alerts API, acknowledge/resolve | Separate task; needs an RBAC `alert` resource |
| Baseline-statistics producer | Separate task; an end-to-end dependency only |
| Any change to `workers/alert-engine`, `workers/stream-worker` or `workers/archival-worker`; escalation, auto-resolve, dynamic thresholds, consecutive-breach rules | Frozen; Task 19 decisions |
| Suppression/dedup of alerts in the notification path | ADR-0008: the engine owns suppression; Task 20 deduplicates deliveries only |
| HTML email, templates, localization, attachments, per-tenant SMTP | Not in the EDD |
| Redis, rate limiting beyond the 60 s code-resend limit, quotas | Phase 5; PostgreSQL is authoritative |
| KMS / secrets-manager integration | EDD §28 target; the interim key handling is in §8.2 |
| Metrics backend, tracing exporter | No observability library exists; log events only |
| Kafka authentication and ACLs | A production prerequisite (§8.1), outside Task 20 |
| API gateway, RBAC service, dashboard, SDKs, infra | Other components |
| Applying `0018`, `0019` or `0020` anywhere but disposable test databases; any deployment | Unapproved |
| Task 21 or later | — |

---

## 7. Data flow and transaction boundaries

```mermaid
flowchart LR
    AE["alert-engine relay (Task 19)"] -->|"AlertTriggeredEvent"| T1["alerts.triggered"]
    T1 --> R["router (notification-service)<br/>group notification-router"]
    R -->|"Tx R"| PG[("PostgreSQL")]
    API["channel API (notification-service)"] -->|"Tx C / Tx V / Tx D"| PG
    PG --> RL["relay (notification-service)<br/>fddp_notification_relay"]
    RL -->|"NotificationDispatchEvent (ids only)"| T2["notifications.dispatch"]
    T2 --> W["dispatch worker<br/>group notification-dispatch"]
    W -->|"Tx A claim / Tx B record"| PG
    W -->|"HTTPS + HMAC (no tx open)"| WH["tenant webhook"]
    W -->|"SMTP (no tx open)"| SM["SMTP relay"]
    API -->|"verification send (no tx open)"| WH
    API -->|"verification code (no tx open)"| SM
```

**Invariant (all components): no network I/O — HTTP, SMTP or Kafka produce
— happens while a database transaction is open.** Kafka offsets are
committed only after the database work for the record has committed.

### 7.1 Channel API

Every transaction runs as `fddp_app` and begins with
`SET LOCAL app.tenant_id = <principal tenant>`.

| Operation | Sequence |
|---|---|
| Create | **Tx C:** insert the channel (webhook: `secret_ciphertext`, `secret_key_id`) + `audit.Record(created)` → commit → respond 201 (secret revealed only now). If the commit or the audit fails → 500, the secret is discarded and never disclosed. |
| Verify, webhook | **Tx V1:** read the channel; check enabled and unverified → commit. **Send** the signed test delivery (no tx). **Tx V2:** `UPDATE … SET verified = true, verified_at = now() WHERE id = $1 AND verified = false AND disabled_at IS NULL` + `audit.Record(verified)` if one row changed → commit. |
| Verify, email step 1 | **Tx E1:** store the code hash, expiry and attempts = 0; check the 60 s resend limit → commit. **Send** the code (no tx). If the send fails, the stored code stays unusable once expired; the response is 422 `verification_failed` (`unreachable_or_blocked`). |
| Verify, email step 2 | **Tx E2:** lock the row `FOR NO KEY UPDATE`; check expiry and attempts; constant-time compare; on match set `verified`, `verified_at`, clear the code fields + `audit.Record(verified)`; on mismatch increment attempts → commit. |
| Disable | **Tx D:** `UPDATE … SET disabled_at = now() WHERE … AND disabled_at IS NULL`; if one row changed, mark pending dispatches failed + `audit.Record(disabled)` → commit. |

### 7.2 Router — one transaction per `alerts.triggered` record

1. **Decode and validate.** `metadata.event_id`, `metadata.tenant_id` and
   `alert_id` must be UUIDs; `status` ∈ {NEW, ESCALATED}. Failures are
   quarantined: one `notification_quarantine` row, `source='router'`,
   reasons `decode_error`, `invalid_metadata`, `unsupported_status`.
2. **Tx R**, as `fddp_app` with `SET LOCAL app.tenant_id` = the validated
   event tenant:
   1. The alert must be visible in that context (otherwise quarantine
      `unknown_alert`).
   2. Select channels with `verified AND disabled_at IS NULL AND type IN
      ('email','webhook')` (OD-5).
   3. For each channel insert a `notification_dispatches` row:
      - `id` = UUIDv5(`event_id`, `channel_id`);
      - `alert_snapshot` = the event fields of §5.4;
      - `ON CONFLICT (alert_event_id, notification_channel_id) DO NOTHING`.
   4. For each **newly inserted** row insert a `notification_outbox` row:
      attempt 1, `available_at = now()`.
   5. With zero channels, write no rows and emit a `notification_unrouted`
      log event.
3. **Commit, then commit the offset.**
   - Database outage or transient error: retried indefinitely; never
     quarantined; offset not committed.
   - Permanent classes follow ADR-0008 D15 (SQLSTATE class 22, 23514,
     42501).

### 7.3 Relay

- **Tx L1** selects due rows, ordered by `(available_at, seq)`:
  `published_at IS NULL AND quarantined_at IS NULL AND available_at <=
  now()`. Then commit.
- **Produce** with acks=all:
  - key = hex SHA-256 of `lower(tenant):lower(channel_id)`;
  - event id = UUIDv5(`notification_id`, `attempt_number`), stable across
    relay retries.
- **Tx L2** marks `published_at`. Producing happens before marking.
- A failed produce increments `attempts` / `last_error` (classified). A
  permanently invalid row is quarantined, using the D15 classification.

### 7.4 Dispatch worker — two short transactions around one network call

1. **Validate** the `NotificationDispatchEvent`. Failures go to
   quarantine (`source='worker'`).
2. **Tx A (claim)**, as `fddp_app` with the tenant from
   `metadata.tenant_id`:
   - Lock the dispatch row `FOR NO KEY UPDATE`. If it is not visible in
     that context → quarantine `unknown_dispatch`.
   - No-op (commit, then commit the offset) when the status is final, or
     `attempt_number ≠ attempts + 1` (stale or duplicate), or a live claim
     exists.
   - If the channel is disabled or unverified → `failed_permanent`
     (`channel_disabled` / `channel_unverified`) without sending.
   - Otherwise set `in_flight` and `claimed_until = now() + send timeout +
     margin`.
   - Decrypt the webhook secret in memory. An unknown key id or a failed
     decryption → `failed_permanent` (`secret_unavailable`) plus a
     `notification_secret_error` log event (fail closed).
   - Commit.
3. **Send** through the adapter, with no transaction open.
4. **Tx B (record)**, then commit, then commit the offset:

   | Outcome | Recorded as |
   |---|---|
   | delivered | `delivered`, `delivered_at`, result code |
   | transient, attempts remain | `pending`; `attempts + 1`; `next_attempt_at` (§9); a new outbox row with attempt + 1 and `available_at = next_attempt_at` |
   | transient, attempts exhausted | `dead_lettered` and a `notification_dead_lettered` log event |
   | permanent | `failed_permanent` |

5. **Crash recovery.**
   - **Crash after the send, before Tx B:** the claim expires and
     redelivery re-sends — **a possible duplicate**. Webhooks carry the
     same `X-FDDP-Notification-Id`; email carries the same `Message-ID`
     but can still be duplicated.
   - **Crash after Tx B, before the offset commit:** redelivery is a stale
     no-op.

### 7.5 Guarantees

- **Delivery** is at-least-once end to end. It is never exactly-once, and
  email in particular can duplicate.
- **Ordering:** none across alerts or channels. Per channel, events share a
  partition key.
- **Reminders** are separate notifications (OD-11).

---

## 8. Security and tenancy requirements

### 8.1 Isolation model — application-level, not a complete security boundary

#### What RLS does and does not do

- PostgreSQL RLS on the new tables filters by `app.tenant_id`.
- That setting is **chosen by the session**: any `fddp_app` connection can
  set any tenant (`0013`: "an application-layer contract").
- RLS therefore catches queries that run under the correct tenant context
  but omit a tenant predicate.
- It does **not** prevent tenant spoofing by code that sets the wrong
  tenant, whether through a bug or a compromise.

#### Where tenant authenticity comes from

| Component | Source of the tenant | Limit |
|---|---|---|
| API | Signature-verified OIDC claims (`packages/auth-middleware`) | — |
| Router and worker | `metadata.tenant_id`, written by the producer | Trustworthy **only to the extent that broker produce access is controlled**. The dev-stack broker is plaintext with no ACLs. **Authenticated Kafka access and ACLs restricting produce on `alerts.triggered` and `notifications.dispatch` are production prerequisites**, outside Task 20. |

#### Composite foreign keys (OD-3 A1)

- They make it impossible for a dispatch or outbox row to reference
  another tenant's alert, channel or dispatch.
- They do **not** solve the other risks: caller-settable context, shared
  `fddp_app`, TimescaleDB chunk exposure (ADR-0004 / ADR-0005), and the
  relay role's cross-tenant read.

**Relay role.** `fddp_notification_relay` reads every tenant's outbox rows,
which contain ids only. This is accepted and documented, like
`fddp_alert_relay`.

**Routing exposure (OD-5).** Every verified, enabled channel of a tenant
receives every alert of that tenant, including feature names and values.
This is less granular than per-rule routing and is documented.

### 8.2 Secrets (OD-8)

#### Generation and disclosure

- 32 bytes from `crypto/rand`.
- Disclosed once (§5.2).

#### Storage format

- Ciphertext = `0x01 ‖ nonce(12, random) ‖ AES-256-GCM(ciphertext ‖ tag)`.
- AAD = `"fddp/notification-channel-secret/v1|" ‖ tenant_id ‖ "|" ‖ channel_id`.
- `secret_key_id` is stored alongside.

#### Keyring configuration

- `NOTIFICATION_SECRET_KEYS` (`keyid:base64(32 bytes)`, comma-separated)
  and `NOTIFICATION_SECRET_ACTIVE_KEY_ID`.
- Both the service and the worker need them.
- Missing or malformed configuration → **startup fails** with a
  non-revealing message.
- Unknown key id or authentication failure at use → **fail closed**.

**Interim status.** Configured-key encryption is an **interim measure**
until a KMS or secrets manager exists (EDD §28). Keys come from the runtime
environment and are **never committed** to the repository.

#### Other secret material

| Material | Handling |
|---|---|
| Verification codes | Keyed hash only (§4.1), so a database leak alone does not allow offline guessing; constant-time comparison; never logged, audited or returned |
| SMTP credentials | Platform configuration only (`SMTP_HOST`, `SMTP_PORT`, `SMTP_USERNAME`, `SMTP_PASSWORD`, `SMTP_FROM`, `SMTP_MESSAGE_ID_DOMAIN`, `SMTP_REQUIRE_STARTTLS`). `SMTP_REQUIRE_STARTTLS=false` is honoured only when `FDDP_ENVIRONMENT=test`. |

### 8.3 Egress protection — SSRF and DNS rebinding (OD-9)

#### URL rules

- Scheme `https` only.
- Port in the operator-configured allowlist `NOTIFICATION_WEBHOOK_ALLOWED_PORTS`
  (default `443`; never tenant-configurable).
- No userinfo, no fragment, length ≤ 2,048 characters.
- The host is a DNS name or a public IP literal.

**Connect-time IP check.** A `net.Dialer.Control` hook rejects the
**actual connect address** if it falls in any of these ranges:

- `0.0.0.0/8`, `10.0.0.0/8`, `100.64.0.0/10`, `127.0.0.0/8`,
  `169.254.0.0/16` (including metadata 169.254.169.254), `172.16.0.0/12`,
  `192.0.0.0/24`, `192.0.2.0/24`, `192.168.0.0/16`, `198.18.0.0/15`,
  `198.51.100.0/24`, `203.0.113.0/24`, `224.0.0.0/4`, `240.0.0.0/4`,
  `255.255.255.255/32`;
- `::/128`, `::1/128`, `fc00::/7`, `fe80::/10`, `ff00::/8`, `2001:db8::/32`;
- IPv4-mapped (`::ffff:0:0/96`), NAT64 (`64:ff9b::/96`) and 6to4
  (`2002::/16`) forms of any blocked IPv4 range.

This defeats DNS rebinding, because the check applies to the address
actually dialled.

#### Client settings

| Setting | Value |
|---|---|
| Proxy | `Transport.Proxy = nil`: `HTTP_PROXY`/`HTTPS_PROXY` are ignored |
| Redirects | Never followed; a 3xx is a permanent failure (`redirect`) |
| Timeouts | Connect 5 s, TLS 5 s, total 10 s |
| Response | Body read up to 64 KiB, never logged |
| TLS | Certificates verified; no `InsecureSkipVerify` |

**Test override.** `NOTIFICATION_EGRESS_TEST_OVERRIDE=true` allows `http`
and loopback. It is honoured **only** when `FDDP_ENVIRONMENT=test`. With any
other value, or unset, startup fails if the override is set. **The
override is unavailable in production.**

### 8.4 Logging and data handling

**Never logged:** secrets, ciphertext, codes or their hashes, email
addresses (full or masked), webhook URLs or hosts, response bodies, request
bodies, message payloads, SMTP credentials, DSNs, tokens.

**Log fields allowed:** ids, tenant id, classified result codes, attempt
numbers, durations, trace id.

**Log events:**

- `channel_created`, `channel_verified`, `channel_disabled`;
- `notification_routed`, `notification_unrouted`;
- `notification_delivered`, `notification_failed_permanent`,
  `notification_dead_lettered`;
- `notification_quarantined`, `notification_secret_error`,
  `topic_config_mismatch`.

**Kafka payloads** (`NotificationDispatchEvent`) carry ids only.

### 8.5 Failure handling

| Failure | Behaviour |
|---|---|
| Database outage | Offsets not committed; retried; never quarantined |
| Broker outage | Relay retries; rows stay unpublished; lag grows |
| Endpoint outage | Backoff, then `dead_lettered` |
| Poison record | Quarantined before its offset commits; never silently dropped |
| Graceful shutdown (SIGTERM) | Finish or abandon the in-flight send; claims expire; exit 0 |

---

## 9. Retry policy and idempotency (OD-10)

### Attempts and delay

- `max_attempts = 8`, including the first send, so 7 retries at most.
- After failed attempt *n* (1 to 7): `delay = random(0, min(3600 s, 30 s ×
  2^(n−1)))` (full jitter).
- The upper bounds sum to ≈ 3,810 s (≈ 64 min).

**`Retry-After`** (HTTP 429 or 503; delta-seconds or HTTP-date)

- `delay = max(jittered delay, min(Retry-After, 3600 s))`.
- Negative or unparseable values are ignored.

### Classification

| Channel | Transient | Permanent |
|---|---|---|
| Webhook | 408, 429, 5xx, timeout, connection error | Other 4xx, 3xx, egress blocked at connect, TLS verification failure |
| Email | SMTP 4xx, connection error, timeout | SMTP 5xx |

### Idempotency

| Layer | Mechanism |
|---|---|
| Router | `UNIQUE (alert_event_id, notification_channel_id)` |
| Worker | `notification_id` stable across attempts; stale `attempt_number` → no-op |
| Kafka | Event id = UUIDv5(`notification_id`, attempt) |
| Webhook receiver | `X-FDDP-Notification-Id` |
| Email | Deterministic `Message-ID` |

**Email delivery is at-least-once.** A crash between the SMTP accept and
Tx B can produce a duplicate. This is documented and accepted; at-most-once
was not selected.

---

## 10. Migration `0020` design and rollback restrictions

**Status:** proposed; **not created**; **not approved for deployment**.

- Developed on top of `0001`–`0019`. If `0018` or `0019` changes or is
  renumbered, `0020` is renumbered and re-verified.
- May be applied **only to disposable scratch databases** created by tests
  or the external verification kit, until separately approved.
- Must never be applied to shared, staging or production databases.

### 10.1 Objects (all additive)

| Object | Definition |
|---|---|
| `notification_channels` (ALTER) | Add: `created_at TIMESTAMPTZ NOT NULL DEFAULT now()`, `verified_at TIMESTAMPTZ`, `disabled_at TIMESTAMPTZ`, `secret_ciphertext BYTEA`, `secret_key_id TEXT`, `verification_code_hash BYTEA`, `verification_expires_at TIMESTAMPTZ`, `verification_attempts SMALLINT NOT NULL DEFAULT 0 CHECK (verification_attempts BETWEEN 0 AND 6)`, `last_code_sent_at TIMESTAMPTZ`; `UNIQUE (tenant_id, id)`; `CHECK ((type <> 'webhook') OR (secret_ciphertext IS NOT NULL AND secret_key_id IS NOT NULL)) NOT VALID` (guards new and updated rows without failing on any pre-existing row). The existing columns, the type CHECK, RLS and grants are unchanged. |
| `alerts` (ALTER) | `UNIQUE (tenant_id, id)` only (needed by the composite FK). No other change. |
| `notification_dispatches` (new) | `id UUID PRIMARY KEY` (= `notification_id`), `tenant_id UUID NOT NULL`, `alert_id UUID NOT NULL`, `alert_event_id UUID NOT NULL`, `notification_channel_id UUID NOT NULL`, `channel_type TEXT NOT NULL CHECK (channel_type IN ('email','webhook'))`, `alert_snapshot JSONB NOT NULL`, `status TEXT NOT NULL CHECK (status IN ('pending','in_flight','delivered','failed_permanent','dead_lettered'))`, `attempts INTEGER NOT NULL DEFAULT 0`, `next_attempt_at`, `claimed_until`, `last_result_code TEXT`, `delivered_at`, `created_at`; `FOREIGN KEY (tenant_id, alert_id) REFERENCES alerts (tenant_id, id)`; `FOREIGN KEY (tenant_id, notification_channel_id) REFERENCES notification_channels (tenant_id, id)`; `UNIQUE (alert_event_id, notification_channel_id)`; `UNIQUE (tenant_id, id)`; RLS `tenant_isolation` (the `0013` expression); `fddp_app`: SELECT, INSERT, UPDATE — **no DELETE** |
| `notification_outbox` (new) | The `alert_event_outbox` pattern: `seq BIGSERIAL`, `event_id UUID UNIQUE`, `tenant_id`, `notification_id`, `attempt_number INTEGER CHECK (attempt_number BETWEEN 1 AND 8)`, `payload BYTEA`, `available_at`, `created_at`, `published_at`, `attempts`, `last_error`, `quarantined_at`; `FOREIGN KEY (tenant_id, notification_id) REFERENCES notification_dispatches (tenant_id, id)`; RLS insert policy for `fddp_app`; relay policy for `fddp_notification_relay`; `fddp_app`: INSERT and sequence USAGE only |
| `notification_quarantine` (new) | The `alert_engine_quarantine` pattern: append-only for runtime roles (immutability trigger), `source CHECK (source IN ('router','relay','worker'))`, topic/partition/offset/sha256 uniqueness, untrusted decoded ids stored as text and never used for access control, column-limited SELECT |
| Role `fddp_notification_relay` | Created if absent: `LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS`; no password set by the migration; **fail-closed** if a pre-existing role has unsafe attributes or memberships (the `0019` pattern); outbox SELECT plus UPDATE of `published_at`, `attempts`, `last_error`, `quarantined_at` only |

### 10.2 Unchanged by `0020`

Every object of `0001`–`0019` other than the two additive ALTERs above.
No existing column, constraint, policy or grant is modified or dropped.

### 10.3 Rollback restrictions

**The repository's migrations are forward-only.** `migrate.sh` has no
down step and applies **every `*.sql` file** under
`packages/db-schema/migrations/`.

**The reverse script:**

- **Content:** drops the three new tables and the role, the two added
  UNIQUE constraints, the CHECK, and the nine added columns.
- **Location:** kept **only** in `docs/architecture/Task_20_Decision_Addendum.md`
  and in an `apps/notification-service` integration-test fixture.
- **Never** placed under `packages/db-schema/migrations/` (or any path that
  `migrate.sh` reads).
- **Use:** only against disposable scratch databases (NS-67).

**Approval.** A rollback procedure for any shared environment is part of a
future deployment approval, not of Task 20.

---

## 11. Test plan and acceptance criteria

### 11.1 Test levels and boundaries

| Level | Infrastructure | Counts as |
|---|---|---|
| Unit | none | Local evidence |
| Integration | Real PostgreSQL 16 (scratch databases); **kfake** in-process Kafka; `httptest` TLS receivers; the in-repository minimal SMTP responder | Local evidence. **Not** real-broker or real-SMTP evidence. |
| Regression | Every existing suite | Local evidence |
| Real infrastructure | External kit on a disposable stack: real Kafka (`apache/kafka:3.7.0`), real PostgreSQL/TimescaleDB, a real SMTP sink (OD-13), a real HTTPS receiver | The only evidence for NS-81 to NS-85 |

Every criterion is reported as PASS, FAIL or NOT RUN. A conditional
criterion is reported as **NOT APPLICABLE** only when its decision is not
selected. With the decisions in §2, **all criteria apply**.

### 11.2 Acceptance criteria NS-01 to NS-86

| Id | Criterion | Level |
|---|---|---|
| NS-01 | Both EDD copies, ADR-0001 to ADR-0008, `Task_19_Decision_Addendum.md`, migrations `0001`–`0019`, `workers/alert-engine/**`, `workers/stream-worker/**` and `workers/archival-worker/**` are byte-identical to the baseline | Regression |
| NS-02 | Only §12.1-allowlisted paths changed, checked against the baseline tree; nothing in §12.2 changed | Regression |
| NS-03 | ADR-0009 (Proposed) records every EDD deviation (§13) and every OD-1 to OD-16 decision | Review |
| NS-04 | The READMEs of the three new modules document configuration, guarantees and limits | Review |
| NS-05 | `tools/verify-structure.sh` passes with the new `LEAF_DIRS` and `ALLOWED_GO_MODULES` entries; the docs lint passes | CI |
| NS-06 | Create email → 201, one `recipient`, `verified:false`, redacted `recipient_masked`; tenant from the principal; audit `created` in the same transaction | Integration |
| NS-07 | Create webhook → 201 with `signing_secret` exactly once and `Cache-Control: no-store`; stored as ciphertext with a key id; redacted `url_host` | Integration |
| NS-08 | RBAC (OD-4 C): owner and admin may create, verify and disable; ml_engineer, viewer and billing_admin → 403 before any SQL; `validate_policy.py` and `policy_test.go` pass with 7 resources, 35 cells; existing grants unchanged | Unit + Integration |
| NS-09 | Invalid type, missing or extra config keys, more than one recipient, an invalid or CR/LF-bearing address, a body `tenant_id` → 400; nothing stored | Unit + Integration |
| NS-10 | A webhook URL that is not HTTPS, has a disallowed port, userinfo or a fragment, or is over-length → 400; nothing stored | Unit + Integration |
| NS-11 | `slack` / `pagerduty` → 501; nothing stored | Integration |
| NS-12 | Unauthenticated → 401; an API key is not accepted; nothing stored | Integration |
| NS-13 | Webhook verify success: a signed `"test": true` request is received; `verified`, `verified_at` set; audit `verified` in Tx V2 | Integration |
| NS-14 | Webhook verify failure (5xx, timeout, blocked address, redirect) → 422 with a coarse class only; unchanged; not audited; no URL or host in the response | Integration |
| NS-15 | Verify on an already verified channel → 200 no-op, not audited; verify on a disabled channel → 409 | Integration |
| NS-16 | Verify or disable on another tenant's channel or an unknown id → identical 404 | Integration |
| NS-17 | Audit payloads for `created`, `verified` and `disabled` contain only the §4.5 fields; never config, URL, host, recipient, secret, ciphertext, code or hash | Unit + Integration |
| NS-18 | An audit failure in Tx C, V2, E2 or D rolls back the mutation (500); after a failed Tx C no secret is disclosed | Integration |
| NS-19 | No response after creation ever contains the secret or ciphertext | Integration |
| NS-20 | API logs contain none of the §8.4 forbidden items (log-scan test using planted values) | Integration |
| NS-21 | Router: a NEW event with two verified, enabled channels → two dispatch rows (with snapshot) and two outbox rows; offset committed after the database commit | Integration (kfake) |
| NS-22 | Router: an ESCALATED event is routed like NEW | Integration |
| NS-23 | Router: a redelivered event → no new rows | Integration |
| NS-24 | Router: a Task 19 reminder (new event id, same `alert_id`) → new dispatch rows (OD-11) | Integration |
| NS-25 | Router: unverified, disabled, `slack` and `pagerduty` channels are never routed | Integration |
| NS-26 | Router: zero routable channels → no rows, `notification_unrouted` logged, offset committed | Integration |
| NS-27 | Router: undecodable record, invalid UUIDs, unsupported status → quarantined before the offset commit; no dispatch | Integration |
| NS-28 | Router: an `alert_id` not visible with `app.tenant_id` set to the event's tenant → quarantined (`unknown_alert`), no rows. *(Verifies the consistency check; it does not establish that the event's tenant is authentic — §8.1.)* | Integration |
| NS-29 | Router: a database outage → retried, not quarantined, offset not committed; applied exactly once after recovery | Integration |
| NS-30 | Router: the tenant comes only from the validated `metadata.tenant_id`, applied with `SET LOCAL`; a malformed tenant is quarantined; no other source is used | Integration |
| NS-31 | Router: two instances with a rebalance → each (event, channel) dispatched once | Integration (kfake) |
| NS-32 | Router: routing is tenant-wide exactly as OD-5 A (all verified, enabled email/webhook channels of the tenant; no per-rule filter) | Integration |
| NS-33 | Relay: publishes due rows in `(available_at, seq)` order, acks=all, with the §7.3 key | Integration (kfake) |
| NS-34 | Relay: rows with `available_at` in the future are not published early | Integration |
| NS-35 | Relay: broker outage → retries; nothing marked published; drains after recovery | Integration (kfake) |
| NS-36 | Relay: the event id is stable across relay retries and differs per attempt number | Unit + Integration |
| NS-37 | Relay role: only outbox SELECT and delivery-column UPDATE; fail-closed on unsafe pre-existing attributes or memberships | Integration |
| NS-38 | Relay: a permanently invalid outbox row is quarantined per D15, not retried forever | Integration |
| NS-39 | Worker: webhook 2xx → `delivered`; the request carries the §5.4 headers and a signature that verifies over the exact body | Integration |
| NS-40 | Signature: verifies with the channel secret; fails with another secret, a tampered body or a tampered timestamp | Unit |
| NS-41 | Worker: webhook 408, 429, 5xx, timeout → `pending`, attempts + 1, §9 delay (including bounded `Retry-After`), a new outbox row with attempt + 1 | Unit + Integration |
| NS-42 | Worker: webhook other 4xx, 3xx, TLS failure → `failed_permanent`; no retry | Integration |
| NS-43 | Worker: attempt 8 fails transiently → `dead_lettered`, `notification_dead_lettered` logged | Integration |
| NS-44 | Worker: redirects not followed; a hostname resolving first to a public and then to a blocked address is refused at connect (rebinding test) | Integration |
| NS-45 | Worker: email 2xx accept → `delivered`; one recipient, fixed subject, deterministic `Message-ID`, plain text | Integration |
| NS-46 | Worker: SMTP 4xx → transient; SMTP 5xx → permanent | Integration |
| NS-47 | Worker: duplicate or stale `attempt_number` → no send; offset committed | Integration |
| NS-48 | Worker: a row already `delivered`, `failed_permanent` or `dead_lettered` → no send | Integration |
| NS-49 | Worker: a live claim held elsewhere → no concurrent send | Integration |
| NS-50 | Worker: crash between send and Tx B → at most one re-send after the claim expires, with the same idempotency key / `Message-ID` | Integration |
| NS-51 | No database transaction is open during any network send in the API verify path or the worker (instrumented test) | Integration |
| NS-52 | Worker: a database outage in Tx A or Tx B → retried; no quarantine; correct after recovery | Integration |
| NS-53 | Worker: the dispatch row is read with `app.tenant_id` set from the event; a row not visible in that context → quarantined (`unknown_dispatch`), no send | Integration |
| NS-54 | Worker logs contain none of the §8.4 forbidden items (log-scan test) | Integration |
| NS-55 | The webhook response body is read up to 64 KiB and never logged | Unit |
| NS-56 | RLS defense-in-depth check: a `fddp_app` session with `app.tenant_id` = A sees none of tenant B's rows in `notification_dispatches` / `notification_outbox` (or channels), and an unset context sees none. *(Verifies the policies only; because the context is caller-settable, it is not evidence of isolation against code that sets the wrong tenant — §8.1.)* | Integration |
| NS-57 | `fddp_app` has no DELETE on the new tables; quarantine is append-only for runtime roles | Integration |
| NS-58 | Keyring: missing or malformed `NOTIFICATION_SECRET_KEYS` / active key id → startup fails non-revealingly; a non-active listed key still decrypts | Unit |
| NS-59 | Missing or invalid SMTP configuration → startup fails non-revealingly; `SMTP_REQUIRE_STARTTLS=false` is refused unless `FDDP_ENVIRONMENT=test` | Unit |
| NS-60 | The egress test override is honoured only with `FDDP_ENVIRONMENT=test`; with any other value or unset, startup fails | Unit |
| NS-61 | `NotificationDispatchEvent` payloads carry ids only | Unit |
| NS-62 | The trace id propagates from `alerts.triggered` to `X-FDDP-Trace-Id` and to the log events | Integration |
| NS-63 | SIGTERM of the router, relay and worker → exit 0; offsets committed only for completed work | Integration |
| NS-64 | The §8.4 log events are emitted for each outcome (structured logs; no metrics backend exists) | Integration |
| NS-65 | `0020` applies on `0001`–`0019` in a scratch database; re-running the runner is a no-op | Integration |
| NS-66 | `0020` is additive: apart from §10.1's two ALTERs, no `0001`–`0019` object changes; existing grants and policies are unchanged | Integration |
| NS-67 | The reverse script (from the test fixture) removes every `0020` object in a scratch database; no reverse script exists under `packages/db-schema/migrations/` | Integration |
| NS-68 | `0020` and all reports state "not approved for deployment; disposable databases only; depends on unapproved `0018`/`0019`" | Review |
| NS-69 | `TestIntegration_MigrationRunner` passes unchanged with `0020` present | Regression |
| NS-70 | All existing Go and Python suites pass (with `-race` where the repository already uses it) | Regression |
| NS-71 | The `workers/alert-engine` suites pass unchanged | Regression |
| NS-72 | `packages/audit` suites pass, with `validEvents()` covering the three new actions (`TestAUD02_EveryRegisteredActionAccepted`) | Regression |
| NS-73 | `go vet` and the existing CI workflows pass for the three new modules without workflow changes | CI |
| NS-74 | ADR-0009 and the READMEs state the §8.1 isolation model and trust assumptions (caller-settable context; broker auth/ACLs as a production prerequisite; composite-FK scope; routing exposure; interim key management) | Review |
| NS-75 | Tenant consistency: inserting a dispatch row that references another tenant's alert or channel, or an outbox row that references another tenant's dispatch, fails on the composite FKs (OD-3 A1) | Integration |
| NS-76 | Egress: proxy environment variables are ignored; every §8.3 blocked range, including IPv4-mapped, NAT64 and 6to4 forms, is refused at connect time; TLS verification is enforced | Unit + Integration |
| NS-77 | Email: CR/LF and control characters in tenant-derived values never reach headers; subject has no tenant text; one recipient | Unit + Integration |
| NS-78 | Secret crypto: ciphertext moved to another channel's or tenant's row fails to decrypt (AAD); an unknown key id fails closed (`secret_unavailable`, no send) | Unit + Integration |
| NS-79 | Disable (OD-6 B): 204 and audited on the first call; 204 without audit on repeats; the router stops routing to the channel; `pending` dispatches end `failed_permanent` (`channel_disabled`) in Tx D; the worker re-check prevents a send. *Applicable — OD-6 = B selected; would be NOT APPLICABLE otherwise.* | Integration |
| NS-80 | Email verification code (OD-7 B): hash only; 15-min expiry; at most 5 attempts then `code_exhausted`; constant-time comparison; a 60 s resend limit → 429; the code never appears in logs, audit, responses or Kafka. *Applicable — OD-7 = B selected; would be NOT APPLICABLE otherwise.* | Integration |
| NS-81 | **Real Kafka:** the router consumes real `alerts.triggered` written by the Task 19 relay; the relay creates and publishes to real `notifications.dispatch` with the configured partitions and RF | Real infra |
| NS-82 | **Real Kafka:** the `notification-dispatch` group commits offsets and resumes after a worker restart with no loss and no duplicates beyond §7.4 | Real infra |
| NS-83 | **Real Kafka:** a broker outage during relay and dispatch → recovery and full drain; nothing quarantined | Real infra |
| NS-84 | **Real HTTPS receiver:** signed delivery and webhook verification against a TLS receiver on the disposable stack | Real infra |
| NS-85 | **Real SMTP sink:** delivery and the email verification code to a real SMTP server on the disposable stack (OD-13) | Real infra |
| NS-86 | **Completion gate:** NS-81 to NS-85 PASS **and** Task 19 AE-55 PASS (AE-65 to AE-68 on a real broker), on the same or an earlier real-infrastructure run | Gate |

NS-01 to NS-86 is contiguous. NS-01 to NS-80 are local; NS-81 to NS-85
are real-infrastructure; NS-86 is the gate.

---

## 12. File allowlist and frozen files

### 12.1 May change (after approval)

| Path | Change |
|---|---|
| `packages/notification-delivery/**` | New Go module: code, tests, `go.mod`, `go.sum`, `README.md` |
| `apps/notification-service/**` | New module: code, tests, `gen/`, `go.mod`, `go.sum`; `README.md` replaces the scaffold |
| `workers/notification-dispatch-worker/**` | New module, as above |
| `packages/db-schema/migrations/0020_notification_delivery.sql` | New; forward migration only; not approved for deployment |
| `packages/db-schema/README.md` | Document `0020`, the roles and the status |
| `packages/audit/schema.go` | Register the three `notification_channel` actions only |
| `packages/audit/notification_actions_test.go` | New |
| `packages/audit/redaction_test.go` | Add `validEvents()` entries and cases only |
| `packages/audit/README.md` | Document the new actions |
| `packages/rbac-policy/policy.yaml` | Add `notification_channel` and grants (§4.4); fix the stale comment |
| `packages/rbac-policy/validate_policy.py` | `EXPECTED_RESOURCES`, `EXPECTED_MATRIX`, docstring counts |
| `packages/rbac-policy/policy_test.go` | New tests for the resource |
| `packages/rbac-policy/README.md` | Resource count and deviation note |
| `packages/schema-contracts/openapi/openapi.yaml` | `/notification-channels` paths and `NotificationChannel*` schemas only (§5) |
| `packages/schema-contracts/README.md` | Producer and consumer columns for `alerts.triggered` and `notifications.dispatch` |
| `tools/verify-structure.sh` | `LEAF_DIRS` += `packages/notification-delivery`; `ALLOWED_GO_MODULES` += three `go.mod` files; the matching OK message |
| `docs/architecture/ADR-0009-notification-service.md` | New, Proposed |
| `docs/architecture/Task_20_Decision_Addendum.md` | New; includes the reverse script (§10.3) |
| `docs/architecture/README.md` | Index entries |
| `docs/architecture/Task_20_Final_Scope_Proposal_Notification_Service.md` | This document; status updates only |

### 12.2 Frozen (must remain byte-identical)

- **EDD and decision records:**
  - `Feature_Drift_Detection_Platform_EDD.md` and
    `docs/architecture/Feature_Drift_Detection_Platform_EDD.md`;
  - `docs/architecture/ADR-0001` … `ADR-0008`;
  - `docs/architecture/Task_19_Decision_Addendum.md`;
  - `docs/architecture/Task_20_Scope_Proposal_Notification_Service.md` and
    `docs/architecture/Task_20_Scope_Proposal_Amendment_A1.md` (historical
    artifacts).
- **Migrations and runner:** `packages/db-schema/migrations/0001`–`0019`
  and `packages/db-schema/migrate.sh`, `packages/db-schema/timeseries/**`.
- **Workers:** `workers/alert-engine/**`, `workers/stream-worker/**`,
  `workers/archival-worker/**`, `workers/batch-worker/**`,
  `workers/backfill-worker/**`.
- **Apps:** `apps/**`, except `apps/notification-service/**`.
- **Packages:**
  - `packages/drift-engine/**`, `packages/auth-middleware/**`;
  - `packages/audit/` files not listed in §12.1;
  - `packages/rbac-policy/policy.go`, `go.mod`, `go.sum`.
- **Contracts:** `packages/schema-contracts/events/**` (all protos).
- **Workflows and tooling:** `.github/workflows/**` (all workflows),
  `tools/local-dev-stack/**`, `tools/schema-codegen/**`.
- **Other:** `sdks/**`, `infra/**`, the root `README.md`, `Makefile`,
  `.gitignore`, `.markdownlint-cli2.jsonc`.

**Conflict check:** no path appears in both §12.1 and §12.2. The
`packages/audit/**` and `packages/rbac-policy/**` entries are partitioned
file by file; `apps/**` excludes `apps/notification-service/**`
explicitly.

---

## 13. Recorded deviations (for ADR-0009)

| Source | Says | Task 20 does | Reason |
|---|---|---|---|
| EDD §21 | Routing per rule config | Tenant-wide routing (OD-5) | Keeps ADR-0007 D-5; per-rule is a later task |
| EDD §21, §17.2 | Kafka-driven retry, dead-letter | PostgreSQL-scheduled retries through the outbox; dead-letter is a row status plus a log event | Deterministic scheduling (OD-10) |
| EDD §23 | Six resources | Seventh resource, `notification_channel` (owner and admin) | OD-4; least privilege for outbound destinations |
| EDD §24 | Create and verify only | Adds `DELETE` (soft-disable) | OD-6; revocation |
| EDD §25 | Package list | Adds `packages/notification-delivery` | OD-16; precedent `packages/audit` |
| EDD §28 | Secrets in a secrets manager | Configured-key AES-256-GCM, interim | No KMS exists |
| EDD §18 | Dedup/suppression in the notification pool | Engine owns suppression; delivery dedup only | ADR-0008 |
| OpenAPI | `NotificationChannel` returns `config` | Redacted config; one-time secret | EDD §28 |

---

## 14. Dependencies and blockers

| Id | Item | Status / handling |
|---|---|---|
| B-1 | **Owner approval of this document** | **Required before any implementation** |
| B-2 | Task 19 AE-55 (AE-65–AE-68 on real Kafka) | Not run. Local work may start (OD-2); **Task 20 cannot complete before AE-55 PASS** (NS-86). |
| B-3 | Migrations `0018` (sign-off pending), `0019` (not approved), `0020` (proposed) | None deployable; disposable databases only |
| B-4 | Baseline-statistics producer | Absent: no alert fires end to end in a deployment; Task 20 is verified with synthetic and Task 19-produced events |
| B-5 | AE-79 audit delivery on real Kafka + MinIO | Unverified; channel audit records use the same path |
| B-6 | KMS / secrets manager | Absent; interim configured keys (§8.2) |
| B-7 | Kafka authentication and ACLs | Production prerequisite (§8.1) |
| B-8 | Alerts API | Absent; reminders repeat per suppression window |

---

## 15. Completion criteria

| Level | Requirement | Status it allows |
|---|---|---|
| Local | NS-01 to NS-80 PASS | "Task 20 implemented; pending external verification" |
| Real infrastructure | NS-81 to NS-85 PASS on a disposable stack **and** Task 19 AE-55 PASS (NS-86) | "Task 20 complete" |
| Never sufficient for NS-81–NS-86 | kfake, mocks, the in-repository SMTP responder, `httptest`, compilation, unit tests, kit self-tests | — |
| Separate owner decisions | Approval of `0018`, `0019`, `0020` for deployment; acceptance of ADR-0008 and ADR-0009; AE-79 | Not part of Task 20 completion |

---

## 16. Residual risks

| Risk | Mitigation / residual |
|---|---|
| Duplicate deliveries after a crash | Idempotency key, `Message-ID`; email duplicates remain possible (documented) |
| SSRF / DNS rebinding | §8.3, NS-44, NS-76; residual: a public endpoint the tenant controls receives the tenant's own alert data, by design |
| Secret exposure | One-time disclosure, AAD-bound ciphertext, log scans, audit allowlist; residual: configured keys until a KMS exists |
| Tenant spoofing via caller-settable context or forged Kafka events | §8.1; composite FKs; broker auth/ACLs as a production prerequisite; ADR-0005 path |
| Routing exposure to every channel | Documented (OD-5); per-rule routing later |
| Head-of-line blocking by a slow endpoint | Timeouts, per-channel partitioning; residual delay for channels sharing a partition |
| Verification-email abuse | Code confirmation, a 60 s resend limit; residual: one code mail per minute per channel |
| Unapproved migration chain | No deployment; explicit status in every report |
| Growing real-infrastructure verification debt | NS-86 ties completion to AE-55; AE-79 is tracked separately |

---

## 17. Consistency review (performed for this document)

| Check | Result |
|---|---|
| Decision references | Every OD-1 to OD-16 cited in §§4–16 matches §2 |
| Criterion numbering | NS-01 to NS-86, contiguous, each defined once; §11, §14 and §15 references agree |
| Allowlist vs frozen | No overlap (§12) |
| Rollback script | Never under `packages/db-schema/migrations/` (§10.3, NS-67) |
| Network I/O vs transactions | No transaction open during HTTP, SMTP or Kafka produce (§7, NS-51) |
| Redaction and one-time secret | §5.2, §5.3, NS-07, NS-17, NS-19 |
| SSRF, retry, audit, idempotency, recovery | §8.3, §9, §4.5, §7.4, NS-39 to NS-55, NS-76 to NS-78 |
| Local vs real infrastructure | §11.1, §15 |
| Task 19 dependency | NS-86, B-2 |
| Status claims | No claim that Task 19, Task 20, AE-55, AE-79 or any real-infrastructure verification is complete |

---

## 18. Changes from the original proposal and Amendment A1

1. **Decisions:** OD-1 to OD-16 recorded as selected (§2), including OD-16
   (`packages/notification-delivery`).
2. **Tenant isolation:** the A1 isolation model and the owner's
   qualifications are adopted (§8.1); NS-28, NS-30, NS-53 and NS-56 are
   reworded.
3. **RBAC:** real file names (`validate_policy.py`, `policy_test.go`);
   explicit grants and action mapping (§4.4).
4. **API contract:** fully specified, including the single email recipient,
   two-step email verification, the soft-disable endpoint, redacted
   responses and the one-time secret (§5).
5. **Transaction boundaries:** specified for every API operation, the
   router, relay and worker (§7).
6. **Migration `0020`:** composite FKs, `UNIQUE (tenant_id, id)` on
   `alerts` and `notification_channels`, verification and disable columns,
   a `NOT VALID` webhook-secret CHECK, an `alert_snapshot` column, and
   rollback restrictions (§10).
7. **Allowlist:** `openapi.yaml` moved into the main allowlist; workflows
   frozen; the shared package added; the original proposal and A1 frozen as
   historical artifacts (§12).
8. **Criteria:** A1 renumbering applied (local NS-01 to NS-80, real
   infrastructure NS-81 to NS-85, gate NS-86). NS-64 is limited to log
   events, because no metrics backend exists.
9. **Observability:** structured log events only.

*No implementation, test, generated code, migration, workflow or EDD change
was made. No migration was applied, no service started, nothing deployed
or committed. Task 19 remains implemented; pending external verification.
Task 20 has not been started and awaits explicit owner approval of this
document.*
