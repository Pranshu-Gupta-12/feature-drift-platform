# ADR-0011: Slack and PagerDuty notification channels

**Status:** Accepted (owner, 2026-12-12, review pack T21-01, after Tier L
and Tier R SP-35–SP-38 PASS in run #14). The owner approved revision 3 of
[`Task_21_Scope_Proposal.md`](Task_21_Scope_Proposal.md) by its SHA-256
`6929330cd88619dcc965c2414b5887868afa537a24a78e3aacbab38a38691a0e` (E-2).
**Numbering:** the approved proposal calls this ADR **ADR-0010** and the
migration **`0021`**. Both numbers were taken by r7/r8 (ADR-0010 baseline
statistics worker; `0021` tenant consistency), so they were renumbered to
**ADR-0011** and **`0023`** when Task 21 was ported onto r11 (owner decision
D1, 2026-12-11). The proposal itself is kept byte-identical (D2).
**Date:** Task 21 (provider documentation read 2026-11-04); ported onto the
verified Task 20 code in r13 (2026-12-11)
**Scope:** `packages/notification-delivery` (Slack and PagerDuty clients,
provider egress), `apps/notification-service` (channel API, router),
`workers/notification-dispatch-worker` (delivery), migration `0023`, the
OpenAPI channel shapes and the regenerated dashboard client.
**Task 21 status:** **complete** (owner, 2026-12-12, review pack T21-03):
ported onto r11 (r13); Tier L and Tier R SP-35–SP-38 PASS (run #14); not
provider-verified (SP-X not authorized).

## Entry-criteria disclosure

The proposal requires E-1 to E-5 before any implementation work. **E-1
(Task 20 NS-86 PASS on real infrastructure, reviewed by the owner) is NOT
MET.** NS-81 to NS-86 and Task 19 AE-55 / AE-65 to AE-68 are NOT RUN. When
asked whether to wait for E-1 the owner gave no preference; the work was
then carried out and is labelled *implemented before E-1*. That is **not**
a waiver of E-1, and completion item 1 of proposal section 17 ("E-1 to E-5
held before implementation started") is therefore **not satisfied**. The
owner must decide whether to accept this implementation, re-baseline it
after the Task 20 real run, or discard it (R-5).

**Owner decision D3 (2026-12-11):** Task 20 passed NS-86 in every real run
since run #4 and was accepted, so **E-1 is met**. The port of this
implementation onto the verified Task 20 code (r11 → r13) is the
re-baseline R-5 provides for; the code is kept, and CI plus the owner's
review decide acceptance.

| # | Status |
|---|---|
| E-1 | NOT MET when implemented (2026-11-04; no waiver). MET 2026-12-11; re-baseline accepted (D3) |
| E-2 | Met: approval of revision 3 by SHA-256 |
| E-3 | Met: hash-verified working copy of the A2 checkpoint, manifest recorded; re-based onto the r11 checkpoint in r13 |
| E-4 | Met for every page in section 9 that could be read; findings below. D-S6 records an owner decision point |
| E-5 | Met: disposable PostgreSQL 16 clusters; SP-33 guards scratch database names |
| E-6 | Not granted (owner decision D6, 2026-12-11); SP-X-S and SP-X-P are BLOCKED |

## Context

ADR-0009 (Task 20) delivered email and signed-webhook channels; `slack` and
`pagerduty` answered 501 and stored nothing. EDD section 33 Phase 3 names
Slack and PagerDuty as the next channels. Task 21 adds them on the Task 20
pipeline (router → outbox → relay → `notifications.dispatch` → dispatch
worker) without changing email or webhook behaviour.

## Decisions (OD-1 to OD-15, as approved)

| Id | Decision |
|---|---|
| OD-1 | Task 21 is Slack and PagerDuty channels. |
| OD-2 | BLOCKED until E-1. **Not honoured: see the disclosure above.** Resolved by the re-baseline (D3). |
| OD-3 | Slack uses incoming webhooks. The webhook URL is the credential. |
| OD-4 | The Slack URL must be `https://hooks.slack.com/services/<a>/<b>/<c>`, port 443 or none, no userinfo, query, fragment or encoded path, each segment 1 to 128 of `[A-Za-z0-9_-]`, at most 2,048 characters. |
| OD-5 S | Slack verify sends exactly one fixed test message, only on `{"send_test_message": true}` from an Owner or Admin, never retried, with no database transaction open. A 2xx response verifies the channel. |
| OD-5 P | PagerDuty verify is an administrative confirmation `{"administrative_confirmation": true}`; nothing is sent. |
| OD-6 | PagerDuty `dedup_key` is `fddp-alert-<alert_id>`. |
| OD-7 | One platform-configured PagerDuty endpoint, `PAGERDUTY_EVENTS_URL` (default `https://events.pagerduty.com/v2/enqueue`); allowed hosts `events.pagerduty.com` and `events.eu.pagerduty.com`, path `/v2/enqueue`, port 443; a loopback address only with `FDDP_ENVIRONMENT=test`. |
| OD-8 | No real-provider smoke test for completion. |
| OD-9 | Workflows stay frozen; the CI path gap is recorded (R-7). |
| OD-10 | The dashboard client is regenerated with the pinned generator; generated output only. |
| OD-11 | Hash-manifest baseline; no git. |
| OD-12 | Redacted config: Slack `{url_host}`, PagerDuty `{integration: "events_v2"}`. `verification_basis` is response-only. |
| OD-13 | Routing key: exactly 32 printable ASCII characters (D-P6). |
| OD-14 B | Message content is limited to the severity, the alert id and the notification id, in a fixed link-free sentence. |
| OD-15 | Migration `0023` (`0021` in the proposal), disposable databases only, not approved for deployment. Approved for deployment by the owner on 2026-12-12 (review pack T21-02; db-schema README, "Deployment approval"). |

### Verification statement (proposal section 8.1, verbatim)

PagerDuty channel verification is an administrative confirmation by a tenant Owner or Admin. FDDP sends nothing to PagerDuty when the channel is verified, and does not check that the routing key is valid or that the PagerDuty service exists or notifies anyone.

## Design

- **Credentials.** The Slack URL and the routing key are sealed with the
  Task 20 keyring (AES-256-GCM, random nonce, key id, AAD bound to tenant
  and channel) into `secret_ciphertext` / `secret_key_id`. They are never
  returned, logged, audited or put in validation messages; the create
  response carries no `signing_secret` for these types.
- **Router.** Slack and PagerDuty channels are routed only when verified,
  enabled **and** a credential is stored. Migration `0023` adds a
  `NOT VALID` check that new or updated rows carry a credential; rows that
  existed before `0023` without one are excluded by the router (SP-14).
- **Delivery.** The worker decrypts the credential in Tx A, sends with no
  transaction open, and records in Tx B (Task 20 D-3 unchanged). Slack
  receives `{"text": "FDDP drift alert. Severity: <s>. Alert ID: <uuid>.
  Notification ID: <uuid>."}` with `&`, `<`, `>` escaped. PagerDuty
  receives a `trigger` event with `source` `fddp`, `severity` `critical`
  for critical alerts and `warning` otherwise (including unspecified), the
  same fixed summary without the notification id, and `custom_details`
  `{alert_id, notification_id}`.
- **Classification and retries.** The Task 20 table applies unchanged: 2xx
  delivered; 408, 429 and 5xx transient (8 attempts, full jitter,
  `Retry-After` capped at 1 hour); other 4xx and 3xx permanent (redirects
  are never followed); TLS, blocked-address and DNS failures permanent.
  A decryption failure is `secret_unavailable` with no request. With
  `FDDP_ENVIRONMENT=test` and no `PAGERDUTY_EVENTS_URL`, PagerDuty is not
  configured and dispatches fail closed (`pagerduty_not_configured`).
- **Provider lock.** Provider clients dial through a control that, with
  `FDDP_ENVIRONMENT=test`, allows loopback addresses only; otherwise
  blocked ranges are refused and the port must be 443. A process-wide
  counter records allowed loopback and non-loopback dials, which tests
  assert to be 0 non-loopback (SP-39).
- **Idempotency.** A crash after the send and before Tx B re-sends once
  after the claim expires, with the same notification id (Slack text) and
  the same `dedup_key` (PagerDuty), never concurrently (SP-20). Slack has
  no deduplication: R-1 stands.

## Provider documentation findings (E-4, accessed 2026-11-04)

Pages were read with the workspace's web-fetch tool on 2026-11-04. Nothing
here was confirmed against a live provider (OD-8 A).

| Id | Page | Finding | Effect |
|---|---|---|---|
| D-S1 | <https://docs.slack.dev/messaging/sending-messages-using-incoming-webhooks/> | URLs are `https://hooks.slack.com/services/T…/B…/…`; POST a JSON body with `text`; success is HTTP 200 with body `ok`; the URL contains a secret and must be kept private. An OAuth-generated example without `/services/` exists and is excluded by OD-4 A. | OD-3, OD-4 confirmed; any 2xx counts as success |
| D-S2 | Incoming-webhook errors (docs.slack.dev changelog, 2016-05-17) | 400 `invalid_payload` / `user_not_found`, 403 `action_prohibited`, 404 `channel_not_found`, 410 `channel_is_archived`, 500 `rollup_error`. | The generic classification covers every case |
| D-S3 | <https://docs.slack.dev/messaging/formatting-message-text/> | `&`, `<`, `>` must be escaped as `&amp;`, `&lt;`, `&gt;`; mentions and links use `<…>` sequences, which escaping neutralises. | `SlackEscape` |
| D-S4 | <https://docs.slack.dev/apis/web-api/rate-limits/> | Incoming webhooks: about 1 message per second per channel, short bursts allowed; HTTP 429 with `Retry-After`. | Task 20 `Retry-After` handling |
| D-S5 | <https://docs.slack.dev/changelog/2018-truncating-really-long-messages/> | Text beyond 40,000 characters is truncated. | FDDP caps text at 4,000 characters |
| D-S6 | Official pages (government workspaces) | Slack documents a separate `slack-gov.com` domain for GovSlack. | **Not added.** OD-4 A allows only `hooks.slack.com`; adding it needs an owner-approved amendment. Owner decision D4 (2026-12-11): keep refused |
| D-P1 | <https://developer.pagerduty.com/docs/events-api-v2> | Endpoint `https://events.pagerduty.com/v2/enqueue`; actions `trigger`, `acknowledge`, `resolve`; an event with the `dedup_key` of an open alert is applied to it; after resolve the same key opens a new alert; the key is scoped to the routing key. | OD-6 confirmed |
| D-P2 | Sending an alert event | `routing_key` (32-character integration key), `event_action`, `payload.summary` (≤ 1,024), `payload.source`, `payload.severity` (`critical`, `error`, `warning`, `info`) required; `dedup_key` ≤ 255; `custom_details` optional. Every required field is filled from OD-14 B content. | Body built by `PagerDutyTriggerBody` |
| D-P3 | Events API v2 reference | 202 `{"status":"success","message":"Event processed","dedup_key":…}`; 400 invalid event (do not retry); 429 retry with backoff; 5xx retry. | Equals the generic classification |
| D-P4 | <https://support.pagerduty.com/main/docs/service-regions> | US and EU service regions; the EU events host is `events.eu.pagerduty.com`. | OD-7 host allowlist |
| D-P5 | <https://support.pagerduty.com/main/docs/safelist-ips> | Events are received on port 443 at DNS-resolved addresses that change; IP pinning is not offered. | Egress planning only; FDDP validates the dialled address |
| D-P6 | Events API v2 documentation (integration keys) | Integration keys are 32 characters; ruleset keys begin with `R` and are also 32 characters. Whether an unknown key is rejected is **not documented**. | OD-13 = 32 printable ASCII; R-8 stands |
| D-P7 | Events API v2 rate limits | Dynamic throttling answered with 429; payload limit 512 KB. | FDDP bodies are capped at 4,096 bytes |

## Consequences

- Slack and PagerDuty delivery is implemented and tested against loopback
  **contract receivers** that emulate FDDP's reading of the pages above.
  It is **not provider-verified** (no SP-X under E-6).
- Tier R criteria SP-35 to SP-38 run on real Kafka and PostgreSQL in the
  extended Task 20 Run B kit (r13, owner decision D5): all PASS in run #14
  (r14, 2026-12-11).
- Migrations `0018` to `0023` are approved for deployment (db-schema README,
  "Deployment approval"; `0023` on 2026-12-12).
- Changes confined to `packages/notification-delivery` do not trigger the
  product repository's CI (R-7); the verification repository's acceptance
  job runs every module's tests on every run.
- Task 21 is complete under proposal section 17 (owner approval
  2026-12-12): Tier L and Tier R PASS, E-1 met since 2026-12-11 (D3), the
  change scope accepted with its recorded deviations (SP-28).
