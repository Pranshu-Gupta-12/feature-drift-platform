# apps/notification-service

**Status:** Task 20 — **implemented and externally verified** (ADR-0009,
Accepted 2026-12-10). Not deployed. The real-infrastructure criteria
NS-81–NS-85 and Task 19 AE-55 pass (NS-86 PASS, most recently run #10).
Task 21 (ADR-0011, Accepted 2026-12-12) adds Slack and PagerDuty
channels: implemented 2026-11-04, ported onto the verified Task 20 code in
r13 as the re-baseline (owner decision 2026-12-11; E-1 met). **Complete**
(owner, 2026-12-12): Tier L and Tier R SP-35–SP-38 (real Kafka and
PostgreSQL, contract receivers) PASS, run #14. Not provider-verified
(SP-X not authorized). Not deployed.

**Task 22 (database hardening, migration `0024`, ADR-0012):** this service logs in as its own
database login, `fddp_notification`, with only the privileges its code uses (it no longer uses the
shared `fddp_app`, which stays only for the pinned verification kits). The tenant identity
(`app.tenant_id`) is still caller-settable: the holder of `fddp_notification`'s password can act as any
tenant on this service's tables until ADR-0005 candidate A (after the API Gateway).

**Task 25 (tenant assertions, migration `0026`, ADR-0015 Accepted; complete, owner 2026-12-15):** the channel API's
login `fddp_notification` is cut over: each API transaction presents the gateway's assertion
(`X-Fddp-Tenant-Assertion`) and sees only its verified tenant. The router has no request, so it runs as
its own login `fddp_notification_router` (`NOTIFICATION_ROUTER_POSTGRES_USER`) and keeps
`app.tenant_id`; it refuses to start as a cut-over login. Behind the gateway only: called directly, the
API cannot see its own tenant and answers 401.

**Task 30 (narrow worker logins, migration `0031`, ADR-0020; complete, owner 2026-12-20):** the router's
login `fddp_notification_router` has no table privilege. It routes through definer functions that take
the event tenant and check it against the stored rows: `router_alert_known`, `router_alert_channels`
(channel ids and types only, never configuration or secrets), `router_create_dispatch` (the alert and
the channel must be the tenant's; the attempt-1 outbox row is written with a new dispatch) and
`notification_quarantine_add`. A stolen router password can only route an alert of a tenant to that
tenant's own channels. The router therefore needs its own login: the API login cannot run them.

The Notification Service (EDD §12, §21; ADR-0009). One Go binary with
three independently enabled components:

| Component | Enable | What it does |
|---|---|---|
| Channel API | `NOTIFICATION_API_ENABLED` (default `true`) | Create, verify and soft-disable email, signed-webhook, Slack and PagerDuty channels |
| Router | `NOTIFICATION_ROUTER_ENABLED` (default `true`) | Group `notification-router` on `alerts.triggered` → `notification_dispatches` + `notification_outbox` |
| Relay | `NOTIFICATION_RELAY_ENABLED` (default `true`) | `notification_outbox` → `notifications.dispatch` as `fddp_notification_relay` |

Delivery is done by `workers/notification-dispatch-worker`. Shared
delivery code (egress guard, signer, SMTP, secret crypto, retry policy)
lives in `packages/notification-delivery`.

## Channel API

OIDC bearer through `packages/auth-middleware`; **API keys are not
accepted** (an API-key principal is rejected with 401). RBAC resource
`notification_channel`: **owner and admin only** (ADR-0009 OD-4; EDD §23
deviation). Order in every handler: 401 → 403 (before any SQL) → 400 (path
id, body) → database. The tenant comes only from the verified principal; a
body `tenant_id` is rejected. (r8) A principal whose tenant is missing or
suspended is rejected with 401 (`authmiddleware.RequireActiveTenant`, as in
the Task 0–18 services since r7).

| Endpoint | Action | Outcomes |
|---|---|---|
| `POST /v1/notification-channels` | create | 201 redacted channel (+ webhook `signing_secret` exactly once, `Cache-Control: no-store`; no secret for `slack`/`pagerduty`, whose credential is sealed and never returned); 400 |
| `GET /v1/notification-channels?limit=&cursor=` | read | 200 `{channels, next_cursor}` (Task 44, ADR-0036): the channels in use, newest first, redacted, 20 per page (at most 100); disabled ones are left out; 400 |
| `POST /v1/notification-channels/{id}/verify` | update | webhook: signed `"test": true` delivery, 200 or 422 `verification_failed` (`unreachable_or_blocked` / `rejected` / `timeout`); email: no body → 202 `code_sent` (429 within 60 s), `{"code"}` → 200 or 422 `invalid_code` / `code_exhausted` / `code_expired` / `no_pending_code`; slack: exactly `{"send_test_message": true}` → one fixed test message, never retried, 200 or 422; pagerduty: exactly `{"administrative_confirmation": true}` → 200, nothing sent; a key of another type → 400; verified → 200 no-op; disabled → 409 |
| `DELETE /v1/notification-channels/{id}` | delete | 204; the first call sets `disabled_at`, ends `pending` dispatches (`failed_permanent`, `channel_disabled`) and is audited; repeats are no-ops |

- Not found and another tenant's channel give the **identical 404**.
- Slack and PagerDuty (Task 21, ADR-0011): config `{"webhook_url"}`
  (`https://hooks.slack.com/services/…`, port 443, no userinfo, query or
  fragment) or `{"routing_key"}` (exactly 32 printable ASCII characters).
  The URL and key are credentials: sealed like webhook signing secrets,
  never returned, logged, audited or echoed in validation messages.
  Redacted config: Slack `{url_host}`, PagerDuty `{integration:
  "events_v2"}`; verified channels also show `verification_basis`
  (`slack_test_message` / `administrative_confirmation`).
- PagerDuty verification statement (proposal section 8.1, verbatim):
  PagerDuty channel verification is an administrative confirmation by a tenant Owner or Admin. FDDP sends nothing to PagerDuty when the channel is verified, and does not check that the routing key is valid or that the PagerDuty service exists or notifies anyone.
- Responses never contain URLs, full recipients, ciphertext or codes:
  `config` is `{recipient_masked}` or `{url_host}` only.
- Email codes: 8 base32 characters, keyed hash only, 15-minute expiry. The
  first five wrong codes answer `invalid_code` (the fifth also invalidates
  the code); any later attempt answers `code_exhausted` until a new code
  is requested.
- Audit (`packages/audit`) in the same transaction as each mutation:
  `notification_channel.created`, `.verified`, `.disabled`. Never
  recorded: config, URL, host, recipient, secret, ciphertext, code or hash.
  Failed verifications, no-ops and deliveries are not audited. An audit
  failure rolls the mutation back (500; after a failed create the secret
  is discarded).
- **No network I/O inside a transaction.** Verification sends happen
  between Tx V1/E1 and Tx V2/E2.

## Router (approved scope §7.2)

Per `alerts.triggered` record: validate (`event_id`, `tenant_id`,
`alert_id` UUIDs; status NEW or ESCALATED), then one transaction as
`fddp_notification` with `SET LOCAL app.tenant_id` = the event tenant: the alert
must be visible (else quarantine `unknown_alert`); every verified, enabled
email/webhook channel of the tenant gets one dispatch row (id =
UUIDv5(event, channel), `ON CONFLICT DO NOTHING`) and, when new, one
attempt-1 outbox row. Commit, then commit the offset. Zero channels → no
rows and `notification_unrouted`. Poison records → one
`notification_quarantine` row before the offset commit (`decode_error`,
`invalid_metadata`, `unsupported_status`, `unknown_alert`, ADR-0008 D15
classes). Database outages are retried indefinitely and never quarantined.

**Routing is tenant-wide (OD-5 A):** every verified, enabled channel of a
tenant receives every alert of that tenant, including feature names and
values. Per-rule routing is a later task. Reminders (a new Task 19 event
for the same alert) are new notifications (OD-11).

## Relay (§7.3)

Tx L1 selects due rows (`available_at <= now()`) in `(available_at, seq)`
order and commits; each row is produced with acks=all (key = hex SHA-256
of `lower(tenant):lower(channel)`, event id = UUIDv5(notification id,
attempt)); Tx L2 marks `published_at`. No lock is held across the produce:
a crash or a second relay can re-publish a row with the **same** event id;
the worker's attempt check makes that a no-op. A failed produce increments
`attempts` / `last_error` and stops the pass; a permanently invalid row is
quarantined in place (`quarantined_at`). The relay creates
`notifications.dispatch` only if missing (`NOTIFICATIONS_TOPIC_PARTITIONS`,
default 6; `NOTIFICATIONS_TOPIC_REPLICATION_FACTOR`, default 1 for local
use); an existing topic with another configuration is logged
(`topic_config_mismatch`) and never altered. `alerts.triggered` is never
created.

## Configuration

| Variable | Used by | Notes |
|---|---|---|
| `POSTGRES_HOST`, `POSTGRES_PORT`, `POSTGRES_DB`, `POSTGRES_USER` (default `fddp_notification`), `POSTGRES_PASSWORD` | API, router | |
| `NOTIFICATION_RELAY_POSTGRES_USER` (default `fddp_notification_relay`), `NOTIFICATION_RELAY_POSTGRES_PASSWORD` | relay | 0020 sets no password; set it out of band |
| `NOTIFICATION_ROUTER_POSTGRES_USER` (e.g. `fddp_notification_router`), `NOTIFICATION_ROUTER_POSTGRES_PASSWORD` | router | Task 25 (`0026`): the router's own login. Unset, the router uses `POSTGRES_USER`; it refuses to start as a login cut over to tenant assertions |
| `KAFKA_BOOTSTRAP_SERVERS`, `KAFKA_OPERATION_TIMEOUT` | router, relay | |
| `NOTIFICATIONS_TOPIC_PARTITIONS`, `NOTIFICATIONS_TOPIC_REPLICATION_FACTOR` | relay | Creation only |
| `NOTIFICATION_MAX_POLL_RECORDS`, `NOTIFICATION_RELAY_POLL_INTERVAL`, `NOTIFICATION_RELAY_MAX_IDLE`, `NOTIFICATION_DB_TIMEOUT` | | Tuning |
| `NOTIFICATION_SECRET_KEYS`, `NOTIFICATION_SECRET_ACTIVE_KEY_ID` | API | Missing or malformed → startup fails |
| `SMTP_HOST`, `SMTP_PORT` (587), `SMTP_USERNAME`, `SMTP_PASSWORD`, `SMTP_FROM`, `SMTP_MESSAGE_ID_DOMAIN`, `SMTP_REQUIRE_STARTTLS` | API | `false` only with `FDDP_ENVIRONMENT=test` |
| `NOTIFICATION_WEBHOOK_ALLOWED_PORTS` (443), `NOTIFICATION_EGRESS_TEST_OVERRIDE` | API | Override only with `FDDP_ENVIRONMENT=test` |
| `OIDC_ISSUER_URL`, `OIDC_CLIENT_ID`, `OIDC_TENANT_CLAIM`, `OIDC_ROLE_CLAIM`, `OIDC_SCOPE_CLAIM` | API | |
| `PORT` (8080) | API | |

Every startup error names variables, never values. Logs are structured
JSON with ids, classified result codes and trace ids only: never secrets,
ciphertext, codes or hashes, email addresses (full or masked), URLs or
hosts, bodies, payloads, credentials, DSNs or tokens. Log events:
`channel_created`, `channel_verified`, `channel_disabled`,
`notification_routed`, `notification_unrouted`, `notification_quarantined`,
`dispatch_event_published`, `topic_created`, `topic_config_mismatch`,
`notification_secret_error`. SIGTERM stops every component gracefully and
exits 0.

## Guarantees and limits

- Delivery is **at-least-once**, never exactly-once; email in particular
  can duplicate. No ordering across alerts or channels.
- **Tenant isolation is application-level, not a complete security
  boundary.** RLS filters by the caller-set `app.tenant_id`, which any
  `fddp_notification` session can set: it is defense in depth and does not prevent
  tenant spoofing by code that sets the wrong tenant. The composite foreign
  keys of `0020` make cross-tenant references impossible; they do not solve
  the caller-settable context, the `fddp_notification`, TimescaleDB chunk
  exposure or the relay role's cross-tenant read (ids only).
- The router trusts `metadata.tenant_id` **only to the extent that produce
  access to `alerts.triggered` is controlled**. Authenticated Kafka access
  and ACLs on `alerts.triggered` and `notifications.dispatch` are
  **production prerequisites** outside Task 20; the dev-stack broker is
  plaintext with no ACLs.
- Webhook secrets use configured-key AES-256-GCM, an **interim** measure
  until a KMS or secrets manager exists (EDD §28).
- Migration `0020` is **approved for deployment** (owner, 2026-12-10; see the
  "Deployment approval" table in `packages/db-schema/README.md`). It must be
  applied after `0018`/`0019`, and the `fddp_notification_relay` password is
  set out of band. Nothing has been deployed.

## Tests

```sh
# Disposable local PostgreSQL 16 only (the tests create and drop scratch
# databases); kfake, httptest and smtptest stand in for Kafka, HTTPS and
# SMTP — never evidence for NS-81–NS-85.
POSTGRES_PASSWORD=... go test -race ./...
```

`testdata/0020_reverse.sql` is the reviewed reverse script for disposable
databases (NS-67). It must never be placed under
`packages/db-schema/migrations/`.
