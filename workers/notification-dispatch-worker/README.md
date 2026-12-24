# workers/notification-dispatch-worker

**Status:** Task 20 — **implemented and externally verified** (ADR-0009,
Accepted 2026-12-10; NS-86 PASS). Not deployed. Task 21 (ADR-0011,
Accepted 2026-12-12) adds Slack and PagerDuty delivery: ported onto the
verified Task 20 code in r13; complete (owner, 2026-12-12; Tier L and
Tier R SP-35–SP-38 PASS, run #14); never contacted a real provider.

**Task 22 (database hardening, migration `0024`, ADR-0012):** this service logs in as its own
database login, `fddp_dispatch`, with only the privileges its code uses (it no longer uses the
shared `fddp_app`, which stays only for the pinned verification kits). The tenant identity
(`app.tenant_id`) is still caller-settable: the holder of `fddp_dispatch`'s password can act as any
tenant on this service's tables until ADR-0005 candidate A (after the API Gateway).

**Task 30 (narrow worker logins, migration `0031`, ADR-0020; complete, owner 2026-12-20):** `fddp_dispatch`
has no table privilege. Each step below runs a definer function given the event tenant:
`dispatch_lock`, `dispatch_channel` (the channel of this dispatch only, and only while it is pending or
in flight), `dispatch_fail_unsent`, `dispatch_claim`, `dispatch_record` (only this worker's in-flight
claim at this attempt), `dispatch_enqueue` and `notification_quarantine_add`. A stolen password can no
longer read other channels or other tenants' rows; it can still read the channel of a sendable
dispatch whose id it knows.

Consumes `NotificationDispatchEvent` (ids only) from
`notifications.dispatch` (consumer group `notification-dispatch`) and
delivers one signed webhook, one email, one Slack message or one
PagerDuty trigger event per event through
`packages/notification-delivery`, with PostgreSQL-scheduled retries and
dead-lettering (EDD §18, §21; ADR-0009). It never creates the topic and
exposes no HTTP surface.

## Dispatch cycle (approved scope §7.4)

1. **Validate** the event (UUIDs, attempt 1–8, event id =
   UUIDv5(notification id, attempt), channel type). Failures →
   `notification_quarantine` (`source='worker'`) before the offset commit.
2. **Tx A (claim)** as `fddp_dispatch` through the `0031` functions given
   `metadata.tenant_id`: lock the dispatch row `FOR NO KEY UPDATE` (not
   the tenant's or unknown → quarantine `unknown_dispatch`).
   - final status, or `attempt_number ≠ attempts + 1` → no-op;
   - disabled / unverified channel → `failed_permanent`
     (`channel_disabled` / `channel_unverified`) without sending;
   - webhook secret, Slack webhook URL or PagerDuty routing key that
     cannot be decrypted (unknown key id, AAD or tag failure) →
     `failed_permanent` (`secret_unavailable`) and
     `notification_secret_error` (fail closed);
   - otherwise `in_flight`, `claimed_until = now() + NOTIFICATION_CLAIM_TTL`.
3. **Send** with **no transaction open**.
4. **Tx B (record)**, then the offset commit: `delivered`; transient with
   attempts left → `pending`, `attempts + 1`, `next_attempt_at` (§9) and a
   new outbox row for attempt + 1 available at `next_attempt_at`;
   transient at attempt 8 → `dead_lettered` + `notification_dead_lettered`;
   permanent → `failed_permanent`.

**Live claims.** A row `in_flight` with a live claim held by another
worker is never sent concurrently. The record is re-evaluated (offset not
committed) with bounded, backing-off waits: 1 s, doubling, capped at 15 s,
and never sleeping past the claim's expiry. The holder recording its result
makes the record a stale no-op; an expired claim leads to one re-send. A
30–60 s claim therefore costs a handful of re-evaluations, not continuous
polling. The total wait for one record is bounded (10.5 min): a claim no
compliant worker could set (expiry beyond the 10-minute maximum claim TTL
plus 30 s skew), or a wait beyond the bound, is quarantined
(`claim_anomaly`, `dispatch_claim_anomaly` logged) rather than waited on
forever or sent concurrently (Task 20 Decision Addendum D-3).

**Crash recovery.** A crash after the send and before Tx B re-sends once
after the claim expires, with the same `X-FDDP-Notification-Id` (webhook)
or `Message-ID` (email) — **a possible duplicate**. A crash after Tx B and
before the offset commit is a stale no-op on redelivery.

## Retry policy (§9)

8 attempts including the first; after failed attempt *n* the delay is
`random(0, min(1 h, 30 s × 2^(n−1)))`, raised by a bounded `Retry-After`
(≤ 1 h). Webhook 408/429/5xx/timeout/connection errors and SMTP 4xx,
connection errors and timeouts are transient; other webhook 4xx, 3xx
(redirects are never followed), egress blocked, TLS failures and SMTP 5xx
are permanent.

## Configuration

| Variable | Notes |
|---|---|
| `POSTGRES_HOST`, `POSTGRES_PORT`, `POSTGRES_DB`, `POSTGRES_USER` (`fddp_dispatch`), `POSTGRES_PASSWORD` | |
| `KAFKA_BOOTSTRAP_SERVERS`, `KAFKA_OPERATION_TIMEOUT` | |
| `NOTIFICATION_SECRET_KEYS`, `NOTIFICATION_SECRET_ACTIVE_KEY_ID` | Same keyring as the service; missing or malformed → startup fails |
| `SMTP_HOST`, `SMTP_PORT`, `SMTP_USERNAME`, `SMTP_PASSWORD`, `SMTP_FROM`, `SMTP_MESSAGE_ID_DOMAIN`, `SMTP_REQUIRE_STARTTLS` | `false` only with `FDDP_ENVIRONMENT=test` |
| `NOTIFICATION_WEBHOOK_ALLOWED_PORTS` (443), `NOTIFICATION_EGRESS_TEST_OVERRIDE` | Override only with `FDDP_ENVIRONMENT=test` |
| `PAGERDUTY_EVENTS_URL` (default `https://events.pagerduty.com/v2/enqueue`) | Must be `https://events.pagerduty.com/v2/enqueue` or `https://events.eu.pagerduty.com/v2/enqueue`; a loopback address only with `FDDP_ENVIRONMENT=test`, where unset means PagerDuty is not configured (dispatches fail `pagerduty_not_configured` without sending). Any other value stops startup with an error naming the variable |
| `NOTIFICATION_CLAIM_TTL` (default 60 s; 35 s to 10 min) | Send timeout (30 s) + margin |
| `NOTIFICATION_MAX_POLL_RECORDS`, `NOTIFICATION_DB_TIMEOUT` | Tuning |

Startup errors name variables, never values. Log events (structured JSON;
ids, tenant id, trace id, attempt, result code, duration only):
`notification_delivered`, `notification_retry_scheduled`,
`notification_failed_permanent`, `notification_dead_lettered`,
`notification_quarantined`, `notification_secret_error`, `dispatch_noop`,
`dispatch_claim_wait`, `dispatch_claim_anomaly`, `transient_failure`. Never logged: secrets,
recipients (full or masked), URLs or hosts, response or request bodies,
payloads, credentials. SIGTERM: the send in flight finishes (bounded by
its timeout), completed records are committed, exit 0.

## Guarantees and limits

- At-least-once delivery; **email can duplicate**; no ordering across
  alerts or channels (events of one channel share a partition key).
- The event tenant is trustworthy only to the extent that produce access
  to `notifications.dispatch` is controlled: broker authentication and
  ACLs are **production prerequisites** outside Task 20. RLS on the
  caller-set `app.tenant_id` is defense in depth, not a complete security
  boundary.
- A slow endpoint delays other channels that share its partition (bounded
  by the timeouts).
- **Composite foreign keys** (`0020`) make it impossible for a dispatch or
  outbox row to reference another tenant's alert, channel or dispatch. They
  do not solve the caller-settable context, the `fddp_dispatch`, the
  relay role's cross-tenant read or TimescaleDB chunk exposure
  (ADR-0004/ADR-0005).
- **Routing exposure (OD-5).** The worker sends each alert to every
  verified, enabled channel of its tenant, and the content includes feature
  names and values; a tenant-controlled endpoint receives that tenant's
  alert data by design.
- **Interim key management.** The worker decrypts webhook signing secrets
  with configured AES-256-GCM keys from the runtime environment (never
  committed) to sign each delivery, until a KMS or secrets manager exists
  (EDD §28).

## Tests

`POSTGRES_PASSWORD=... go test -race ./...` — disposable scratch database
only; httptest TLS receivers, `smtptest` and kfake stand in for real
infrastructure and are never evidence for NS-81–NS-85.

**Concept-drift alerts (Task 29, ADR-0019; Task 39A, ADR-0029).** For the
accuracy metrics (for example `accuracy` or `cusum_accuracy`) the email says
"Label" instead of "Feature" and "Day" (the UTC prediction day) instead of
"Occurred at", which is in Indian Standard Time, as on the dashboard. The webhook body and the Slack and PagerDuty texts are as for
any alert. A critical alert arrives with severity `critical` on every
channel.

## Slack and PagerDuty (Task 21, ADR-0011)

- **Slack:** POST `{"text"}` to the decrypted webhook URL. The text is
  exactly `FDDP drift alert. Severity: <critical|warning|unspecified>.
  Alert ID: <uuid>. Notification ID: <uuid>.` with `&`, `<`, `>` escaped;
  no feature, metric, value, rule name or link (OD-14 B).
- **PagerDuty:** one Events API v2 `trigger` to `PAGERDUTY_EVENTS_URL`
  with `dedup_key` `fddp-alert-<alert_id>`, `source` `fddp`, severity
  `critical` or `warning`, and `custom_details` `{alert_id,
  notification_id}`.
- Classification, retries, `Retry-After` and dead-lettering are the Task
  20 rules unchanged. Redirects are never followed.
- **Provider lock:** with `FDDP_ENVIRONMENT=test` the provider clients
  dial loopback addresses only; otherwise blocked ranges are refused and
  the port must be 443.
