# Task 21 Scope Proposal - Notification Service: Slack and PagerDuty channels

> **Status: Proposed - revision 3, final text for owner approval.**
> Planning document only. Nothing is implemented.
>
> - The owner conditionally approved decisions OD-1 to OD-15 on
>   2026-10-26. This revision applies the corrections that approval
>   required (section 19). The decisions become final when the owner
>   approves this revision by its SHA-256.
> - **Task 21 implementation is BLOCKED** until entry criterion E-1
>   (section 6) holds: Task 20 NS-86 PASS on real infrastructure, and the
>   owner's review of the sanitized evidence. Approving or saving this
>   proposal does not start, authorize or unblock implementation.
> - Task 19 and Task 20 remain *implemented; pending external
>   verification*.
> - Migrations `0018` to `0021` are not approved for deployment. `0021`
>   does not exist yet. It may be created only after E-1 to E-5 hold, and
>   tested only on disposable databases.
> - No automated test, kit or verification step contacts Slack or
>   PagerDuty. Nothing in this proposal is, or produces, provider
>   verification.

## 1. Title and objective

**Task 21 - Notification Service: Slack and PagerDuty channels.**

Let tenant Owners and Admins create and verify `slack` and `pagerduty`
notification channels, and deliver triggered alerts to them through the
existing Task 20 path:

- router;
- outbox;
- relay;
- `notifications.dispatch`;
- dispatch worker, with retries and dead-lettering.

This replaces the 501 that Task 20 returns for these two types.

Content sent to Slack and PagerDuty is limited to alert identifiers,
severity and a fixed, link-free summary (OD-14 B, section 8.2). Email and
webhook behaviour, including the Task 20 email content, does not change.

## 2. Baseline and version control

| Item | Value | Status |
|---|---|---|
| Current reference baseline | `feature-drift-platform-task20-a2-applied-pending-verification.zip`, SHA-256 `4e5ec0411a5e752b6dfecd8bbf48e0763bcc533b1163286090d2955f5580ea81`, 415 files | Verified 2026-10-26: the inspected working copy is byte-identical to it |
| EDD | `docs/architecture/Feature_Drift_Detection_Platform_EDD.md`, SHA-256 `7e1b023119e78a84f67471f934991c257cc553294d73cfdbcb6524481e1e5e94`; the repository-root copy is identical | Verified; frozen |
| Prior Task 20 checkpoint | `feature-drift-platform-task20-implemented-pending-verification.zip`, SHA-256 `dee29c80325560fc3219e2dabf9dbe03b7d5106a7acbb7d3b534aa8ffd52c5a2` | Verified; unchanged |
| Task 20 external run package | `FDDP_Task20_Real_Infra_Run_Package_r2.zip`, SHA-256 `00b091856d822447db45bf9ce720e250d33f6a22ea4f4926e4d1c9d073ca5bec`; original `FDDP_Task20_Real_Infra_Run_Package.zip`, SHA-256 `bfc9404a05ea4813417f9da9caa2e38659caad469270c28cb35e482cd9f688d0` | Verified; unchanged; **not executed** |
| Version control | The inspected tree is **not a git repository**. No commit, branch or history baseline exists. | Limitation. No git repository or commit will be created (OD-11 A). |

**Baseline rule (entry criterion E-3):**

1. Implementation starts only from a clean working copy extracted from
   the Task 20 checkpoint that passed NS-86. That is the A2 checkpoint
   above, unless the Task 20 real run requires fixes.
2. If the Task 20 real run requires fixes, they produce a new Task 20
   checkpoint: a new ZIP, its SHA-256, a per-file SHA-256 manifest, and
   its own owner-reviewed NS-86 PASS. Task 21 then starts from that
   checkpoint, never from A2.
3. The only permitted difference between the working copy and that
   checkpoint is `docs/architecture/Task_21_Scope_Proposal.md`. It is
   present only if the owner has approved saving it, and it must be
   byte-identical to the approved revision.
4. Before the first change, the implementer records in the
   implementation report:
   - the checkpoint SHA-256;
   - a per-file SHA-256 manifest of the working copy;
   - proof that the working copy matches the checkpoint, with no
     difference other than item 3 and no extra files.
5. That manifest is the reference for the final allowlist diff (SP-28).
   No git repository, commit or branch is created (OD-11 A).

## 3. Why this is the next task (EDD)

**What the EDD requires.** Section 33, Phase 3: "Alert Rule Service, Alert
Engine (static thresholds, dedup/suppression), Notification Service (email
+ webhook first, Slack/PagerDuty next), audit logging via event bus."

**What is implemented:**

| Phase 3 item | Delivered by | Status |
|---|---|---|
| Alert Rule Service | Task 18, ADR-0007 | Implemented |
| Alert Engine | Task 19, ADR-0008 | Implemented; pending external verification |
| Notification Service, email and webhook | Task 20, ADR-0009 | Implemented; pending external verification |
| Audit logging via event bus | Audit capability, ADR-0006 | Implemented |

The only unbuilt Phase 3 item is "Slack/PagerDuty next" (OD-1 A).

**Other EDD references:**

- FR-7 lists Slack and PagerDuty among the alert channels.
- Section 17.2 shows "Channel Adapters (Slack/PagerDuty/Email)".
- Section 24 lists "`POST /v1/notification-channels` (Slack/PagerDuty/webhook/email)".

**Groundwork already in the repository:**

- Migration `0009` allows channel `type IN ('slack','pagerduty','webhook','email')`.
- `notification_dispatch_event.proto` defines the SLACK (2) and PAGERDUTY (3) channel types.
- The Task 20 scope excluded these adapters as the EDD section 33 "next" item.

**Ambiguity A-1.** The EDD names phases, not task numbers. OD-1 A records
the owner's choice.

## 4. In scope

1. **Channel API** (`apps/notification-service`), through the existing
   Task 20 channel endpoints:
   - create, verify and delete for `slack` and `pagerduty`;
   - OIDC only;
   - RBAC resource `notification_channel` (Owner and Admin);
   - checks in the Task 20 order: 401, then 403, then 400, then the
     database;
   - the same 404 for a missing channel and for another tenant's channel.
2. **Verification** (section 8.1):
   - **Slack** (OD-5 S A): only a deliberate Owner or Admin verify
     request carrying `"send_test_message": true` sends anything. It
     sends exactly one fixed test message (section 8.2) to the stored
     URL. Creating a channel sends nothing, and FDDP never verifies
     automatically or repeatedly.
   - **PagerDuty** (OD-5 P1): administrative confirmation only, by an
     Owner or Admin verify request carrying
     `"administrative_confirmation": true`. FDDP sends nothing to
     PagerDuty. This confirmation is not proof that the routing key is
     valid or that the PagerDuty service works.
3. **Credential handling:**
   - The Slack incoming-webhook URL and the PagerDuty routing key are
     both credentials.
   - Both are encrypted with the existing keyring: AES-256-GCM, with the
     additional authenticated data bound to the tenant and the channel.
   - They are stored in `secret_ciphertext` and `secret_key_id`.
   - They are never returned, logged, audited or put on Kafka.
   - API responses show a redacted `config` (OD-12 A).
4. **Routing.** Verified, enabled `slack` and `pagerduty` channels with a
   stored credential become routable. Dispatch and outbox rows, UUIDv5
   idempotency and quarantine behave as in Task 20.
5. **Delivery library** (`packages/notification-delivery`), standard
   library only:
   - a Slack incoming-webhook client and a PagerDuty Events API v2
     client;
   - URL validation locked to each provider;
   - result classification;
   - payload builders that emit only the section 8.2 content;
   - the existing Task 20 egress guard, plus a test-environment provider
     lock (section 10).
6. **Dispatch worker:** adapters for both types inside the Task 20 cycle
   (claim in Tx A, send with no transaction open, record in Tx B), with
   the same retries (8 attempts, full jitter, `Retry-After` capped at
   1 hour) and the same dead-lettering.
7. **Migration `0021`** (OD-15 A): created only after E-1 to E-5 hold,
   tested only on disposable databases, and not approved for deployment
   (section 12).
8. **OpenAPI contract:**
   - request and response shapes for both types, including the verify
     request bodies and the `verification_basis` response field;
   - removal of the wording that documents 501 for these types;
   - the committed dashboard client regenerated with the pinned
     generator (OD-10 A).
9. **Documentation:**
   - ADR-0010, recording the decisions and the official-documentation
     findings (section 9);
   - the READMEs of the changed components;
   - the architecture index;
   - `packages/db-schema/README.md`, marking `0021` "not approved for
     deployment".
10. **Tests** (sections 13 and 14), including updates to the two Task 20
    tests whose expected behaviour changes on purpose:
    - NS-11 expects 501 for `slack` and `pagerduty`;
    - NS-25 expects those channels never to be routed.

## 5. Out of scope

**Other features:**

- the Alerts API;
- acknowledging or resolving PagerDuty incidents from alert state, and
  auto-resolve;
- per-rule routing;
- channel list, get or update endpoints;
- secret rotation.

**Other Slack integration styles:** a Slack app, OAuth, bot tokens,
`chat.postMessage`, interactive messages or threads (OD-3 A).

**Additional message content (OD-14 B):** feature names, metric names or
values, baseline or threshold values, rule names, model names, tenant or
channel names, tenant ids, dashboard or any other links, and any other
tenant data beyond section 8.2 are never sent to Slack or PagerDuty.

**Infrastructure** (production prerequisites outside Task 21): a KMS or
secrets manager; Kafka authentication and ACLs; Redis; egress proxies.

**Any change to existing behaviour:**

- email or webhook delivery, including the Task 20 email content;
- the alert engine, stream worker, archival worker and other apps;
- the RBAC policy and the proto files;
- migrations `0001` to `0020`;
- the EDD, and ADR-0001 to ADR-0009;
- CI workflows (OD-9 A).

**Any contact with a real Slack workspace or PagerDuty service by a
test, kit or verification step.** The optional smoke tests SP-X-S and
SP-X-P are not authorized by this proposal (OD-8 A). Each would need the
owner's separate written authorization (E-6).

**Deployment and migration approval:** applying `0018` to `0021` to any
non-disposable database; changing Task 19 or Task 20 status.

**Version control:** creating a git repository, commit or branch
(OD-11 A).

**Later work:** writing the Task 21 external verification package
(proposed separately, after implementation, as for Task 20); Task 22 and
later.

## 6. Status definitions, dependencies and entry criteria

**Status words:**

| Status | Meaning |
|---|---|
| PASS | The gate's procedure ran on the required infrastructure and every check passed, with evidence |
| FAIL | It ran, and at least one check failed |
| NOT RUN | The gate's own procedure has not been executed |
| BLOCKED | The gate cannot be evaluated or started, because a prerequisite gate has not passed, or a required environment or authorization is missing |

NOT RUN and BLOCKED are never evidence of a defect, and never a PASS.

**Current state (2026-10-26):**

| Item | Status | Why |
|---|---|---|
| Task 20 NS-81 to NS-85 | NOT RUN | Not executed |
| Task 19 AE-65 to AE-68 | NOT RUN | Not executed |
| Task 19 AE-55 | BLOCKED | Waits on AE-65 to AE-68 |
| Task 20 NS-86 | BLOCKED | Waits on NS-81 to NS-85 and AE-55 |
| **Task 21 implementation** | **BLOCKED** | Waits on E-1 |
| Task 21 SP-01 to SP-39 | BLOCKED | Waits on implementation |
| Task 21 SP-X-S and SP-X-P | BLOCKED | Not authorized (OD-8 A, E-6) |

**Entry criteria.** E-1 to E-5 are all required before any implementation
work, including creating `0021`:

| # | Entry criterion | Evidence |
|---|---|---|
| E-1 | Task 20 **NS-86 PASS** on real infrastructure. This requires NS-81 to NS-85 PASS and Task 19 AE-55 PASS (AE-65 to AE-68). The owner has reviewed the sanitized evidence. | The sanitized run folder from the r2 package (or an approved successor), its SHA-256, `summary.json`, and the owner's written review |
| E-2 | This revision approved by its SHA-256 | Owner approval message naming the SHA-256 |
| E-3 | Clean, hash-verified working copy and recorded baseline (section 2) | Baseline manifest and checkpoint SHA-256 in the implementation report |
| E-4 | Every page in section 9 read; findings and access dates recorded in ADR-0010; every item marked [D] resolved, or settled by an owner-approved amendment | ADR-0010 section "Provider documentation findings" |
| E-5 | A disposable PostgreSQL 16 for local tests; the test configuration cannot name a shared or pre-existing database (SP-33) | Test harness log |
| E-6 | **Only for the optional SP-X-S or SP-X-P:** the owner's written authorization naming the Slack sandbox channel or the PagerDuty test service, the time window and the synthetic content | Authorization message |

Approving or saving this proposal does not satisfy E-1. Until E-1 to E-5
hold, no Task 21 code, test, migration or document change is made.

## 7. Expected file changes

Paths come from read-only inspection of the A2 baseline and are confirmed
again at E-3.

**Added before implementation, only with separate owner approval:**

- `docs/architecture/Task_21_Scope_Proposal.md` (this document,
  byte-identical to the approved revision)

**New during implementation** (names proposed):

- `packages/db-schema/migrations/0021_notification_slack_pagerduty.sql`
- `packages/notification-delivery/slack.go`, `pagerduty.go`, `slack_test.go`, `pagerduty_test.go`
- `apps/notification-service/testdata/0021_reverse.sql` (the reverse
  script; a test fixture, never placed under `migrations/`)
- `docs/architecture/ADR-0010-slack-pagerduty-channels.md`

**Modified during implementation:**

| File | What changes and where |
|---|---|
| `apps/notification-service/handlers.go` | The type switch that returns 501 (around line 230); `validateConfig`; the per-type verify request bodies |
| `apps/notification-service/channels.go` | Type constants; the redacted view; the derived `verification_basis` field |
| `apps/notification-service/router.go` | The routable-type filter `type IN ('email', 'webhook')` (line 75) |
| `apps/notification-service/event.go` | `channelTypeEnum` |
| `apps/notification-service/config.go` | Configuration for the new types |
| `apps/notification-service/` tests (`api_test.go`, `router_test.go`, `e2e_test.go`, `migration_test.go`, `helpers_test.go`) | New tests; the NS-11 and NS-25 updates |
| `apps/notification-service/README.md` | Documentation, including the section 8.1 statement |
| `workers/notification-dispatch-worker/dispatch.go` | The `send` type switch |
| `workers/notification-dispatch-worker/event.go` | Channel-type validation |
| `workers/notification-dispatch-worker/config.go` | `PAGERDUTY_EVENTS_URL` |
| `workers/notification-dispatch-worker/` tests (`worker_test.go`, `helpers_test.go`) and `README.md` | Tests and documentation |
| `packages/notification-delivery/egress.go`, `egress_test.go`, `README.md` | Provider host allowlists; the test-environment provider lock |
| `packages/schema-contracts/openapi/openapi.yaml` | The channel shapes; the verify bodies; `verification_basis`; the 501 wording at lines 649, 689 and 1436 |
| `packages/schema-contracts/README.md`, `packages/db-schema/README.md`, `docs/architecture/README.md` | Documentation |
| `apps/web-dashboard/src/api/generated/{index.ts,sdk.gen.ts,types.gen.ts}` | Pinned-generator output only (OD-10 A) |

**Expected unchanged:** every `go.mod` and `go.sum`; the standard library
is enough.

## 8. Contract impacts

### 8.1 Channel API

**Create** (validation and encryption only; no network call):

- Slack: `{"type":"slack","config":{"webhook_url":"<URL>"}}`. The URL must
  meet the OD-4 A rule (section 10).
- PagerDuty: `{"type":"pagerduty","config":{"routing_key":"<key>"}}`. The
  key must meet the OD-13 A rule (section 10).
- The `config` key names are FDDP's own choice.
- Responses never contain the URL path or the key. The redacted `config`
  (OD-12 A) is `{"url_host":"<host>"}` for Slack and
  `{"integration":"events_v2"}` for PagerDuty.

**Verify** (the existing Task 20 verify endpoint; Owner or Admin only):

| Type | Required request body | What FDDP does | Success response |
|---|---|---|---|
| `slack` | `{"send_test_message": true}` | Sends exactly one fixed test message (section 8.2) to the stored URL | 200, `verified: true`, `verification_basis: "slack_test_message"` |
| `pagerduty` | `{"administrative_confirmation": true}` | Sends nothing to anyone | 200, `verified: true`, `verification_basis: "administrative_confirmation"` |

- A missing body, a `false` value or any other body returns 400. Nothing
  is sent, and `verified` is unchanged.
- Slack: a provider result other than success (D-S1) returns 422
  `verification_failed` with a fixed reason code, and `verified` stays
  false. One verify request causes at most one message. FDDP never
  retries a verify send.
- The Slack verify send runs with no database transaction open. Its
  result is recorded afterwards in a separate transaction.
- Verifying a disabled channel returns 409, and nothing is sent.
- `verification_basis` is a response-only field derived from the channel
  type. It is not stored. It appears for `slack` and `pagerduty`
  channels whose `verified` is true. Email and webhook responses are
  unchanged from Task 20.

**Meaning of PagerDuty verification.** This statement appears verbatim
in the OpenAPI description of the verify operation, in
`apps/notification-service/README.md` and in ADR-0010:

"PagerDuty channel verification is an administrative confirmation by a
tenant Owner or Admin. FDDP sends nothing to PagerDuty when the channel
is verified, and does not check that the routing key is valid or that the
PagerDuty service exists or notifies anyone."

**Meaning of Slack verification.** A successful Slack verify shows only
that the Slack endpoint returned a success response (as defined under
D-S1) to one test message at that time. It is a tenant's production
action, not Task 21 provider verification (section 13.3).

### 8.2 Message content (OD-14 B)

**Permitted content, and nothing else:**

- the fixed platform text defined in this section;
- the alert's severity (the Task 19 severity value, read from stored
  alert data; the set of values is confirmed from the Task 19 schema at
  E-3);
- `alert_id` and `notification_id` (UUIDs).

Everything else is excluded, including every item listed under
"Additional message content" in section 5. No message contains a URL or
link.

**Slack delivery message text:**
`FDDP drift alert. Severity: <severity>. Alert ID: <alert_id>. Notification ID: <notification_id>.`

**Slack verification message text:**
`FDDP test message. This Slack channel was connected to FDDP alert notifications by a tenant administrator.`

- The JSON body shape (for example a single text field) follows D-S1
  [D]. No other content field is sent.
- The text is escaped as D-S3 specifies [D]. The templates carry no
  tenant free text, so escaping is defence in depth.

**PagerDuty trigger event.** The field names below are working
assumptions, not verified; D-P1 and D-P2 decide them [D].

| Field | Value |
|---|---|
| `routing_key` | The decrypted credential |
| `event_action` | `trigger` |
| `dedup_key` | `fddp-alert-<alert_id>` (OD-6 A) |
| `payload.summary` | `FDDP drift alert. Severity: <severity>. Alert ID: <alert_id>.` |
| `payload.severity` | Mapped from the FDDP severity; the mapping is fixed only after D-P2 confirms the accepted values |
| `payload.source` | The fixed text `fddp`, if D-P2 requires or permits a source field |
| `payload.custom_details` | `{"alert_id": "<alert_id>", "notification_id": "<notification_id>"}` |

No other field is sent: no links, images or client URL.

**Stop rule.** If D-S1 or D-P2 shows that a required field cannot be
filled from the permitted content, implementation of that adapter stops
and the owner decides by a proposal amendment.

**Length.** Every rendered message is checked against a cap below the
limits found under D-S5 and D-P2 [D]. The cap is enforced even though
the templates are short.

### 8.3 Database, events, worker configuration and audit

- **Database:** `0021` changes two CHECK constraints (section 12). No new
  table, column, role, grant or RLS policy. `verification_basis` is not
  stored.
- **Events:** none. `NotificationDispatchEvent` already carries the SLACK
  and PAGERDUTY types and contains ids only.
- **Worker configuration:** one new platform-level variable,
  `PAGERDUTY_EVENTS_URL`:
  - default: the official Events API v2 endpoint as recorded from D-P1
    [D];
  - its host must be in the OD-7 A allowlist, whose entries come only
    from the D-P1 and D-P4 findings; this proposal assumes no host;
  - with `FDDP_ENVIRONMENT=test` it must be a loopback address (SP-23);
  - tenants can never set it.
- **Audit:** the actions are unchanged (`notification_channel.created`,
  `.verified`, `.disabled`). Audit rows never contain a URL, path, key or
  host.

## 9. Official provider documentation (must be read before implementation)

**Status: NOT REVIEWED.**

- Searches located the official pages below. Their contents have not
  been read for this proposal.
- No provider response code, payload requirement, field name, size
  limit, rate limit, endpoint host, deduplication behaviour or
  routing-key behaviour is claimed as verified. Every such detail in this
  proposal is marked [D] and is a working assumption.
- Secondary sources consulted while drafting revision 1 (a third-party
  Slack webhook guide and a PagerDuty community forum thread) are not
  authoritative and are not a basis for any decision.

**Slack:**

| Id | Page | What to confirm |
|---|---|---|
| D-S1 | "Sending messages using incoming webhooks": https://docs.slack.dev/messaging/sending-messages-using-incoming-webhooks/ (older address: https://api.slack.com/messaging/webhooks) | URL format, host and path; request method and JSON body shape; the success response used by verify (SP-06); the URL's status as a credential |
| D-S2 | Incoming-webhook errors changelog: https://api.slack.com/changelog/2016-05-17-changes-to-errors-for-incoming-webhooks (on 2026-10-26 this redirected with HTTP 302 to docs.slack.dev/changelog/2016-05-17-changes-to-errors-for-incoming-webhooks/, which could not be fetched from this workspace) | HTTP status codes and error strings |
| D-S3 | "Formatting message text": https://docs.slack.dev/messaging/formatting-message-text/ | Which characters must be escaped and how; how mention and link sequences are neutralised |
| D-S4 | "Rate limits": https://docs.slack.dev/apis/web-api/rate-limits/ | Limits for incoming webhooks; 429 and `Retry-After` semantics |
| D-S5 | "Truncating really long messages": https://docs.slack.dev/changelog/2018-truncating-really-long-messages/ | Message length limits |
| D-S6 | Official page not yet identified | Whether incoming-webhook hosts other than the one in D-S1 exist (for example government or enterprise variants) |

**PagerDuty:**

| Id | Page | What to confirm |
|---|---|---|
| D-P1 | "Events API v2 Overview": https://developer.pagerduty.com/docs/events-api-v2 | Endpoint host and path; event actions; `dedup_key` semantics |
| D-P2 | "Sending an Alert Event": https://developer.pagerduty.com/docs/events-api-v2/trigger-events/index.html | Required and optional fields; whether every required field can be filled from section 8.2 content; accepted `severity` values; size limits |
| D-P3 | Events API v2 API reference: https://developer.pagerduty.com/api-reference/YXBpOjI3NDgyNjU-pager-duty-v2-events-api | Response codes and bodies |
| D-P4 | "Service Regions": https://support.pagerduty.com/main/docs/service-regions | EU and other regional endpoints |
| D-P5 | "Safelist IPs": https://support.pagerduty.com/main/docs/safelist-ips | Egress planning only |
| D-P6 | Official page not yet identified | The routing-key (integration-key) format, and whether an unknown key is rejected |
| D-P7 | Official page not yet identified | Events API v2 rate limits |

Every [D] item stays unresolved until ADR-0010 records the finding with
the page address and the access date (E-4).

## 10. Credential, SSRF and transport controls

**Confirmed in the Task 20 code at the A2 baseline
(`packages/notification-delivery`, read-only inspection):**

| Control | How it works |
|---|---|
| Connect-time address check | Every address the dialler tries is checked after DNS resolution. Loopback, private, link-local, CGNAT, documentation, multicast and reserved ranges are blocked, including the IPv4-mapped, NAT64 and 6to4 forms. |
| No proxy | The HTTP client ignores proxy settings (`Proxy: nil`) |
| No redirects | Redirects are never followed; a 3xx response is classified as permanent |
| TLS | TLS 1.2 or later; certificates are always verified |
| Bounded responses | At most 64 KiB of the response is read, then discarded |
| Timeouts | Connect, TLS handshake and request timeouts are 5 s, 5 s and 10 s |
| Test override | `NOTIFICATION_EGRESS_TEST_OVERRIDE` is honoured only with `FDDP_ENVIRONMENT=test`, and opens loopback only |
| Credential encryption | AES-256-GCM, additional authenticated data bound to the tenant and the channel |
| Retries | `Retry-After` is capped at 1 hour; 8 attempts with full jitter |
| Logging | Log fields are fixed result codes and ids |

**Task 21 design, and what each item depends on:**

| Item | Design | Depends on something unconfirmed? |
|---|---|---|
| Slack URL validation (OD-4 A) | Production rule: `https` only; port 443; no userinfo, query, fragment or IP literal; at most 2,048 characters; host exactly the allowlisted host; path within the documented prefix. Under the Task 20 test override (only with `FDDP_ENVIRONMENT=test`) exactly two rules are relaxed, for loopback only: the host may be a loopback IP literal, and the port may be any port. | **Yes [D-S1, D-S6].** `hooks.slack.com` and `/services/` are working assumptions until D-S1 is read. Adding any other official host found under D-S6 needs an amendment. |
| Deliberate verification | Slack sends only on an Owner or Admin verify request with `send_test_message: true`: at most one message per request; never on create; never automatic; never retried. PagerDuty verify sends nothing. | No |
| Test-environment provider lock | With `FDDP_ENVIRONMENT=test`, the Slack and PagerDuty clients may connect to loopback addresses only. Any other resolved address is refused before a connection is attempted (`egress_blocked`). The Task 20 webhook and email paths are unchanged. | No |
| Slack URL secrecy | Treated as a credential: encrypted; never in responses, logs, audit rows, Kafka records, `last_result_code` or `last_error`. Responses show `url_host` only (OD-12 A). | **Partly [D-S1].** Treating the URL as a credential is the safe default whatever the documentation says. |
| Error-string leakage | Go's `net/http` client errors (`*url.Error`) include the request URL, and the Slack URL is the credential. No error text is logged or stored; only fixed codes. Enforced by SP-24. | No. Standard Go library behaviour, re-checked by SP-24. |
| PagerDuty routing key (OD-13 A) | Encrypted; never returned or logged. Validated by the rule documented under D-P6, always bounded to at most 128 printable ASCII characters without whitespace. If no official rule is found, the bounded fallback alone applies: 1 to 128 printable ASCII characters, no whitespace. If D-P6 documents keys outside that bound, implementation stops for an amendment. | **Yes [D-P6]** |
| PagerDuty endpoint (OD-7 A) | Platform configuration only. The host must be in an allowlist built only from the D-P1 and D-P4 findings. Loopback only, and required, with `FDDP_ENVIRONMENT=test`. Tenants can never set it. | **Yes [D-P1, D-P4]** |
| Redirects, TLS, proxy | Task 20 behaviour reused unchanged | No |
| DNS rebinding | The connect-time address check applies to every resolved address | No |
| Response classification | **Generic rule, confirmed in the Task 20 code:** 2xx delivered; 408, 429, 5xx, timeouts and connection errors transient; any other 4xx, or a 3xx, permanent. Provider-specific refinements are added only from D-S2 and D-P3. | **Refinements only [D-S2, D-P3].** The generic rule stands without them. |
| Idempotency | PagerDuty: `dedup_key` (OD-6 A). Slack: none, so a crash can produce a duplicate, as for email. | **Yes [D-P1].** That a repeated `dedup_key` collapses into one incident is a provider claim to be confirmed. |
| Data minimization (OD-14 B) | Only the section 8.2 content leaves FDDP. The remaining third-party exposure is the severity and opaque UUIDs. | No |
| Escaping | Slack text escaped as D-S3 specifies, as defence in depth; length capped below the D-S5 limit | **Yes [D-S3, D-S5]** for the exact rules and limits |
| Logging | The Task 20 events, plus a `channel_type` field and fixed result codes | No |

## 11. Failure handling and observability

- **Transactions:** claim (Tx A), send with no transaction open, record
  (Tx B), as in Task 20. No database transaction is held open during
  network I/O, including the Slack verify send.
- **Retries and dead-letter:** unchanged from Task 20.
- **Crash between the send and Tx B:**
  - the record is re-sent once after the claim expires;
  - PagerDuty reuses the identical `dedup_key`;
  - Slack may duplicate (risk R-1).
- **A channel without a stored credential** (possible for rows created
  before `0021`, because `0009` already allowed these types):
  - it is never sent to;
  - the router excludes it, or the worker records `failed_permanent` with
    code `secret_unavailable` (SP-14).
- **PagerDuty after administrative confirmation:** the first contact with
  PagerDuty is the first real alert delivery. A rejected key is
  classified by the section 10 rules. Whether PagerDuty rejects an
  unknown key at all is unverified (D-P6); if it does not, FDDP cannot
  detect a wrong key (risk R-8).
- **Observability:** only fixed result codes. Provider-specific codes are
  added after E-4. Never logged: URLs, paths, hosts, keys, ciphertext,
  payloads, response bodies, error strings.

## 12. Migration `0021`: disposable databases only

**When:** created only after E-1 to E-5 hold. It does not exist now.

**Purpose:**

1. Widen the `notification_dispatches.channel_type` CHECK to
   `('email','webhook','slack','pagerduty')`.
2. Add a `NOT VALID` CHECK on `notification_channels` requiring
   `secret_ciphertext` and `secret_key_id` for `slack` and `pagerduty`
   channels. Because it is `NOT VALID`, it applies to new and updated
   rows only; existing rows without a credential stay and are handled by
   SP-14.

**Approval status:** not approved for deployment. It builds on `0018` to
`0020`, which are also unapproved. It is applied only to scratch
databases that a test creates and drops.

**Entry checks inside the migration** (fail closed: on any failure
nothing changes):

1. The `0020` objects are present: the table, and the constraint being
   replaced.
2. The constraint to replace is found by catalog lookup, never by an
   assumed name, and its definition must equal the `0020` definition.
   That `notification_dispatches_channel_type_check` is the generated
   name is an assumption (R-6).
3. The new channel constraint does not already exist.
4. Everything runs in one transaction.

**Test harness guards (SP-33):**

- tests run only against databases whose names match the scratch
  pattern and which the test itself created;
- they refuse `fddp` and any pre-existing database;
- they skip, and never fail, when no disposable PostgreSQL is available.

**Forward and rollback tests:**

| Test | Expected result |
|---|---|
| Fresh scratch database, `0001` to `0021` | Applies; a re-run applies nothing |
| Upgrade a populated `0020` scratch database | Row counts and per-table checksums preserved; the catalog diff shows only the two constraints changed |
| Pre-existing `slack` channel row without a credential | The migration succeeds; the row is kept; SP-14 holds for it |
| Unexpected definition of the constraint being replaced | The migration aborts with no change |
| Reverse script, no Slack or PagerDuty dispatches | Restores the exact pre-`0021` catalog |
| Reverse script, with Slack or PagerDuty dispatches | Refuses, with no change |
| Re-apply after a reverse | Succeeds |
| Downstream migration-count assertions | Still pass: Task 19 B-11 predicate, audit-package upgrade test, notification-service NS-65 |

## 13. Test strategy, tiers and claims

### 13.1 Rules for every automated test and kit

1. No test, fixture, kit or verification step contacts Slack or
   PagerDuty. They use local contract receivers on loopback only.
2. Every test that starts a Slack or PagerDuty client runs with
   `FDDP_ENVIRONMENT=test`, so the provider lock (section 10) is active.
   Pure-function tests (validators, payload builders, the escaper, the
   classifier) make no network call and may use production-mode rules.
3. Only synthetic credentials are used. They are defined in one test
   helper per module. No real Slack URL or PagerDuty key appears in any
   file.
4. The contract receivers emulate FDDP's reading of the official
   documentation as recorded in ADR-0010 (E-4). They are never treated as
   the provider.
5. The Tier R kit runs on an internal-only Docker network with no
   published ports, so it has no route to any provider.

### 13.2 Tiers

| Tier | Environment | Proves | Does not prove |
|---|---|---|---|
| Unit | In process | Validation, escaping, payload construction, classification tables, `dedup_key` derivation, encryption binding, the provider-lock address check | Anything about networks or providers |
| Tier L: local integration | Disposable PostgreSQL 16, kfake, loopback TLS contract receivers | API behaviour, persistence, routing, retry, dead-letter and crash paths, against FDDP's reading of the documented contracts | Real Kafka behaviour; any provider behaviour |
| Tier R: real Kafka and PostgreSQL | Disposable internal-only Docker stack (apache/kafka:3.7.0, postgres:16-alpine); standalone loopback TLS contract receivers on the runner | The real-broker and real-database path end to end, including crash and outage recovery | That Slack or PagerDuty accept, deliver or route anything |
| Tier P: optional real-provider smoke (SP-X) | Owner-authorized Slack sandbox channel and PagerDuty test service (E-6). Not authorized by this proposal. | That the named sandbox accepted one synthetic message or event at that time, confirmed by the owner | Production readiness; other workspaces or services; for PagerDuty, correct routing if D-P6 shows keys are not validated |
| Static and security | Toolchain | `go vet`, `gofmt`, `-race`, log and database scans, OpenAPI validation, docs lint, allowlist diff | Runtime behaviour |

Tier L and Tier R results never count as provider verification.

### 13.3 What may be claimed

| Evidence | May be claimed | Must not be claimed |
|---|---|---|
| Tier L PASS | The implementation behaves as specified against local contract receivers | Real Kafka or PostgreSQL behaviour; provider acceptance |
| Tier R PASS | The FDDP pipeline works end to end on real Kafka and PostgreSQL with contract receivers | Provider acceptance, delivery or routing |
| PagerDuty administrative confirmation (production) | An Owner or Admin confirmed the channel | That the routing key is valid, that the service exists, or that anyone is notified |
| Slack verify success (production, tenant action) | Slack's endpoint returned success for one test message at that time (D-S1) | Task 21 provider verification; success of later deliveries |
| SP-X-S or SP-X-P PASS (only under E-6) | One synthetic message or event was accepted by the named sandbox, confirmed by the owner | Production readiness; behaviour of other workspaces or services |

## 14. Acceptance criteria

SP-01 to SP-38 keep their revision 2 numbers. SP-39 is new in revision 3
and is numbered last so that no existing number changes. Tier L criteria
use only disposable databases, kfake and loopback contract receivers.
Tier R criteria use a disposable real Kafka and PostgreSQL stack and
loopback contract receivers. No criterion except the optional SP-X
requires access to a provider.

**Tier L - API**

- **SP-01** Creating a Slack channel with a URL that meets the OD-4 A
  rule returns 201. The response contains no part of the URL path;
  `config` contains only `url_host`; `verified` is false;
  `Cache-Control: no-store` is set. No outbound connection is made.
- **SP-02** Each invalid Slack URL returns 400 on `config.webhook_url`
  and stores 0 channel rows and 0 audit rows. Invalid means any of: the
  wrong host, `http`, a port other than 443, userinfo, a query, a
  fragment, an IP literal, a path outside the documented prefix, or more
  than 2,048 characters. Every case is tested on the production-mode
  validator (a pure function, no network). The cases the test override
  does not relax (wrong non-loopback host, `http`, userinfo, query,
  fragment, path, length) are also tested through the API.
- **SP-03** Creating a PagerDuty channel with a key that meets the OD-13
  A rule returns 201. `config` is `{"integration":"events_v2"}`; the key
  appears in no response; `verified` is false. No outbound connection is
  made.
- **SP-04** Each key that breaks the OD-13 A rule (including empty, more
  than 128 characters, whitespace, and non-printable or non-ASCII
  characters) returns 400 and stores 0 rows.
- **SP-05** Neither `slack` nor `pagerduty` returns 501. For the inputs
  used by NS-01 to NS-80, email and webhook responses are identical to
  Task 20's, with no `verification_basis` field.
- **SP-06** Slack verify (OD-5 S A), in the test environment against the
  Slack contract receiver:
  - with `{"send_test_message": true}` from an Owner or Admin, exactly 1
    request reaches the contract receiver, carrying exactly the section
    8.2 verification text;
  - a success response (as defined under D-S1; any 2xx until ADR-0010
    records it) gives 200 with `verified: true`,
    `verification_basis: "slack_test_message"` and `verified_at` set;
  - any other result gives 422 `verification_failed` with a fixed reason
    code, and `verified` stays false;
  - a missing body, `false`, or any other body gives 400, 0 requests,
    and no change to `verified`.
- **SP-07** PagerDuty verify by administrative confirmation (OD-5 P1):
  - `{"administrative_confirmation": true}` from an Owner or Admin gives
    200 with `verified: true` and
    `verification_basis: "administrative_confirmation"`;
  - the PagerDuty contract receiver records 0 requests, and the API
    process makes 0 outbound connections;
  - a missing body, `false`, or any other body gives 400, and `verified`
    stays false;
  - the OpenAPI description of the verify operation,
    `apps/notification-service/README.md` and ADR-0010 each contain the
    section 8.1 statement verbatim.
- **SP-08** Verifying a disabled channel returns 409 and sends nothing,
  for both types. Another tenant's channel returns a 404 byte-identical
  to that for a missing channel.
- **SP-09** Viewer, ML Engineer and Billing Admin get 403 before any
  SQL. An API-key principal gets 401.
- **SP-10** Credential encryption: the ciphertext never contains the
  plaintext; `secret_key_id` is recorded; decryption succeeds only with
  the original tenant and channel (a swapped tenant or channel fails).
- **SP-11** Audit: exactly 1 `.created` row per channel and 1 `.verified`
  row per verified channel. 0 audit rows contain the URL, its path, its
  host or the key.

**Tier L - Router and relay**

- **SP-12** Per alert event, each verified, enabled `slack` and
  `pagerduty` channel with a stored credential (including PagerDuty
  channels verified by administrative confirmation) gets exactly 1
  dispatch row and 1 attempt-1 outbox row. Unverified or disabled
  channels get 0.
- **SP-13** The outbox payload decodes to `NotificationDispatchEvent`
  with `channel_type` SLACK or PAGERDUTY. The Task 20 record-key and
  event-id rules still hold.
- **SP-14** A `slack` or `pagerduty` channel row without
  `secret_ciphertext` gets 0 outbound requests. It is either excluded by
  the router or recorded `failed_permanent` with code
  `secret_unavailable`.

**Tier L - Worker**

- **SP-15** Slack delivery content. One Slack dispatch sends exactly 1
  request to the Slack contract receiver, and:
  - the message text equals the section 8.2 delivery template rendered
    with the dispatch's severity, alert id and notification id, and the
    body carries no other content field;
  - unique sentinel strings and numbers are seeded into every other
    field of the alert and alert-rule rows used by the test (including
    feature name, metric name, metric and threshold values, and rule
    name); 0 sentinels appear in the request headers or body;
  - the body contains neither `http://` nor `https://`;
  - the body length is at or below the cap (section 8.2);
  - in a unit test, the escaper encodes every character D-S3 lists, for
    hostile inputs.
- **SP-16** PagerDuty delivery content. One PagerDuty dispatch sends
  exactly 1 request to `PAGERDUTY_EVENTS_URL` (the PagerDuty contract
  receiver), and:
  - the body contains only the section 8.2 fields;
  - `dedup_key` is `fddp-alert-<alert_id>`;
  - `payload.summary` equals the section 8.2 template;
  - `payload.custom_details` contains only `alert_id` and
    `notification_id`;
  - the severity mapping is the one fixed after D-P2;
  - the sentinel, no-link and length checks of SP-15 hold.
- **SP-17** Every entry in the final classification table holds case by
  case, and the generic rule of section 10 holds for unlisted statuses.
  The final table is the generic rule plus refinements from D-S2 and
  D-P3, recorded in ADR-0010.
- **SP-18** A 429 with `Retry-After: 120` gives `next_attempt_at` at
  least 120 s after the attempt. Values over 1 hour are capped at
  1 hour.
- **SP-19** A transient result on attempt 8 gives `dead_lettered` and
  exactly 1 `notification_dead_lettered` log event.
- **SP-20** After a crash between the send and Tx B, the record is
  re-sent once after the claim expires. PagerDuty reuses the identical
  `dedup_key`; Slack carries the identical notification id. Nothing is
  ever sent concurrently.
- **SP-21** A credential that cannot be decrypted gives
  `failed_permanent` with code `secret_unavailable`, and 0 requests.
- **SP-22** Transport failures are each permanent, with no request
  beyond the first: a 3xx is not followed; an unknown certificate
  authority gives `tls_error`; a DNS answer resolving to a private or
  loopback address, outside the test environment, gives
  `egress_blocked`.
- **SP-23** Worker startup fails, naming the variable, if
  `PAGERDUTY_EVENTS_URL`:
  - has a host outside the OD-7 A allowlist;
  - points to a loopback or private address without
    `FDDP_ENVIRONMENT=test`; or
  - is not a loopback address while `FDDP_ENVIRONMENT=test`.

**Tier L and static - Security**

- **SP-24** Scans of every captured Tier L and Tier R log, and of
  `last_result_code` and `last_error` in every table, find 0 occurrences
  of: a Slack URL or its path; a routing key; ciphertext; a request or
  response body; a Go error string.
- **SP-25** `go vet` passes, `gofmt -l` prints nothing, and
  `go test -race` passes with 0 data races, for the three changed Go
  modules.
- **SP-26** `openapi-spec-validator` passes, and the dashboard client
  regenerated by the pinned generator is byte-identical to the committed
  one (OD-10 A).
- **SP-27** Docs lint shows no findings beyond the 57-finding baseline.
  `tools/verify-structure.sh` reports 0 failures.
- **SP-28** Diff against the E-3 baseline manifest: every changed path is
  in section 7; 0 changed paths are in section 18; no build output or
  backup files are present.

**Tier L - Migration** (disposable databases only)

- **SP-29** On a fresh scratch database, `0001` to `0021` apply, and a
  re-run applies nothing.
- **SP-30** Upgrading a populated `0020` scratch database preserves row
  counts and per-table checksums. The catalog diff shows only the two
  constraints changed.
- **SP-31** Constraint behaviour:
  - a `slack` dispatch insert fails before `0021` and succeeds after it;
  - after `0021`, a new `slack` or `pagerduty` channel row without a
    credential is rejected;
  - a pre-existing such row survives the migration;
  - an unexpected definition of the constraint being replaced makes the
    migration abort with no change.
- **SP-32** The reverse script restores the exact pre-`0021` catalog;
  refuses, with no change, when Slack or PagerDuty dispatches exist; and
  re-applying afterwards succeeds.
- **SP-33** The test harness touches only scratch databases it created.
  Its log shows 0 statements against `fddp` or any pre-existing database.

**Tier L - Regression**

- **SP-34** Every existing suite passes: all Go modules, pytest, the
  dashboard tests, and the Task 19 and Task 20 tests. The only changed
  existing tests are NS-11 and NS-25, with the expected-behaviour diff
  recorded.

**Tier R - Real Kafka and PostgreSQL** (gating; disposable internal-only
stack; loopback contract receivers; never counted as provider
verification)

- **SP-35** On real Kafka and PostgreSQL, a real Task 19 alert reaches,
  through real `alerts.triggered` and `notifications.dispatch`:
  - one Slack channel verified through `send_test_message` against the
    loopback Slack contract receiver; and
  - one PagerDuty channel verified by administrative confirmation.

  Each gets exactly 1 dispatch, `delivered`, and exactly 1 delivery
  request at its contract receiver. The recorded content matches section
  8.2, with 0 sentinels. Router and dispatch consumer lag are 0.
- **SP-36** On the real broker: a crash re-send carries the identical
  `dedup_key`; a 429 with `Retry-After`, then a 2xx, gives delivery on
  attempt 2; 0 rows are quarantined.
- **SP-37** During a broker outage, confirmed unreachable, while
  dispatching: everything drains after recovery, with 0
  `failed_permanent` and 0 `dead_lettered`.
- **SP-38** **Gate:**
  - SP-35 to SP-37 PASS;
  - Task 20 NS-86 PASS on the same or an earlier real run;
  - the kit's isolation and identity checks pass: internal-only network,
    no published ports, `FDDP_ENVIRONMENT=test` for every FDDP process,
    and 0 non-loopback connection attempts by the Slack and PagerDuty
    clients.

  A PASS of SP-38 is never reported as Slack or PagerDuty verification.

**Tier L, unit and static - Test isolation**

- **SP-39** Test-environment provider lock and test isolation:
  - called directly, with no connection attempted, the provider clients'
    address check accepts loopback addresses and refuses private and
    public addresses when `FDDP_ENVIRONMENT=test`;
  - across the whole Tier L run, the provider clients record 0
    connection attempts to non-loopback addresses;
  - a scan finds no Slack URL or routing-key literal in test code outside
    the one synthetic-credentials helper per module.

**Tier P - Optional real-provider smoke** (not authorized by this
proposal; BLOCKED unless E-6; never part of SP-38 or completion)

- **SP-X-S** One synthetic message, with section 8.2 content, to the
  authorized Slack sandbox channel; the owner confirms it arrived.
- **SP-X-P** One synthetic trigger event, with section 8.2 content, to
  the authorized PagerDuty test service; the owner confirms the incident
  and resolves it in PagerDuty.

## 15. Verification matrix

| Criteria | Unit | Tier L | Tier R | Tier P | Static |
|---|---|---|---|---|---|
| SP-01, SP-03, SP-05, SP-06, SP-08, SP-09, SP-11 | | yes | | | |
| SP-02, SP-04, SP-10 | yes | yes | | | |
| SP-07 | | yes | | | yes |
| SP-12, SP-13, SP-14 | | yes | | | |
| SP-15, SP-16, SP-17, SP-18 | yes | yes | | | |
| SP-19 to SP-23 | | yes | | | |
| SP-24 to SP-28 | | | | | yes |
| SP-29 to SP-33 | | yes (disposable databases) | | | |
| SP-34 | yes | yes | | | |
| SP-35 to SP-38 | | | yes | | |
| SP-39 | yes | yes | | | yes |
| SP-X-S, SP-X-P | | | | yes (optional; E-6 required) | |

## 16. Decisions, risks and remaining owner actions

### 16.1 Decision record

Conditionally approved by the owner on 2026-10-26; final when this
revision is approved by its SHA-256.

| Id | Decision | Approved option | Consequence | Reopened only if |
|---|---|---|---|---|
| OD-1 | Task identity | A: Slack and PagerDuty channels | Completes EDD Phase 3; touches Task 20 modules, hence E-1 | - |
| OD-2 | Start condition | Settled by owner instruction: BLOCKED until E-1 | No implementation before NS-86 PASS and owner review | - |
| OD-3 | Slack mechanism | A: incoming webhook URL | Small scope; the URL is the credential | - |
| OD-4 | Slack URL rule | A: exactly the host and path prefix documented under D-S1 | Smallest SSRF surface; may exclude variants | D-S6 finds other official hosts |
| OD-5 S | Slack verify | A: one fixed test message, only on a deliberate Owner or Admin request with `send_test_message: true` | Proves only that Slack returned success once; tests use contract receivers only | - |
| OD-5 P | PagerDuty verify | P1: administrative confirmation, no network call | Never pages anyone; proves nothing about the key or the service (R-8) | - |
| OD-6 | `dedup_key` | A: `fddp-alert-<alert_id>` | One incident per alert, if D-P1 confirms the deduplication semantics | D-P1 contradicts the assumed semantics |
| OD-7 | PagerDuty endpoint | A: one platform-configured endpoint; host allowlist from the D-P1 and D-P4 findings | Supports regional accounts if documented | - |
| OD-8 | Real-provider smoke | A: none for completion | Provider acceptance stays unproven; SP-X stays BLOCKED unless E-6 | The owner grants E-6 (non-gating either way) |
| OD-9 | CI path gap | A: keep workflows frozen; record the gap | Changes confined to `packages/notification-delivery` do not trigger CI (R-7) | - |
| OD-10 | Dashboard client | A: frozen-file exception for generator output only | CI sync stays green | - |
| OD-11 | Baseline | A: hash manifest only; no git | No repository change | - |
| OD-12 | Redacted config | A: Slack `{url_host}`; PagerDuty `{integration: "events_v2"}` | Minimal exposure | - |
| OD-13 | Routing-key rule | A: the D-P6 rule, bounded; otherwise the fallback of 1 to 128 printable ASCII characters, no whitespace | Bounded input either way | D-P6 documents keys outside the bound |
| OD-14 | Message content | B: identifiers, severity and a fixed link-free summary only | Minimal third-party exposure; less context in the message | D-S1 or D-P2 requires a field that cannot be filled from permitted content |
| OD-15 | Migration `0021` | A: created after E-1 to E-5; disposable databases only; not approved for deployment | Enables Slack and PagerDuty dispatch rows | - |

No decision remains open. A reopened decision is settled only by an
owner-approved amendment to this proposal.

### 16.2 Risks

- **R-1** Slack duplicates after a crash between the send and Tx B.
- **R-2** Third-party exposure, reduced by OD-14 B to the severity and
  opaque UUIDs.
- **R-3** Provider APIs change; ADR-0010 records documentation access
  dates.
- **R-4** Provider acceptance stays unproven without SP-X (OD-8 A).
- **R-5** If the Task 20 real run forces fixes, Task 21 waits for a new
  checkpoint.
- **R-6** The `0020` constraint name is assumed; `0021` resolves it by
  catalog lookup.
- **R-7** CI does not run for changes confined to
  `packages/notification-delivery` (OD-9 A); SP-25 runs those tests
  locally.
- **R-8** With administrative confirmation, a wrong PagerDuty key first
  surfaces at the first real alert. If PagerDuty accepts unknown keys
  (D-P6, unverified), FDDP cannot detect it.

### 16.3 Remaining owner actions

1. Approve this revision by its SHA-256 (E-2).
2. Separately, approve saving it as
   `docs/architecture/Task_21_Scope_Proposal.md`. That approval does not
   start implementation.
3. After the Task 20 real run: review the sanitized evidence and confirm
   NS-86 PASS (E-1), or approve a new checkpoint if fixes were needed.
4. Optional, at any time: E-6 authorization for SP-X-S or SP-X-P.

## 17. Completion definition

Task 21 is complete only when all of these hold:

1. E-1 to E-5 held before implementation started.
2. Tier L: SP-01 to SP-34 and SP-39 PASS, with commands and outputs
   recorded.
3. Tier R: SP-35 to SP-38 PASS on real Kafka and PostgreSQL, with
   sanitized evidence reviewed by the owner.
4. The owner approves completion.

Notes:

- SP-X-S and SP-X-P are never required for completion and never count
  toward it.
- Task 21 documents may claim only what section 13.3 allows. No document
  may state that Slack or PagerDuty delivery is provider-verified unless
  SP-X-S or SP-X-P passed under E-6, and then only at smoke level for the
  named sandbox.
- `0018` to `0021` still need separate deployment approval.
- Until item 3 holds, the status is *implemented; pending external
  verification*.

## 18. Must remain unchanged

- Both EDD copies; ADR-0001 to ADR-0009.
- Migrations `0001` to `0020`.
- `workers/alert-engine/**`, `workers/stream-worker/**`,
  `workers/archival-worker/**`.
- All apps other than `apps/notification-service`, except the OD-10
  generated files.
- `packages/rbac-policy/**`, `packages/schema-contracts/events/**`,
  `packages/auth-middleware/**`, `packages/audit/**`,
  `packages/drift-engine/**`.
- `.github/workflows/**`.
- Email and webhook delivery behaviour, including the Task 20 email
  content.
- Task 19 and Task 20 status.
- Both Task 20 checkpoint ZIPs, both Task 20 run packages, the Task 19
  kits and the Task 19 run package.

## 19. Revision history

| Revision | Date | Summary |
|---|---|---|
| 1 | 2026-10-26 | Initial scope proposal. Presented for review; not saved. |
| 2 | 2026-10-26 | Task 20 blocker and status words; PagerDuty send safety; disposable-only `0021` with rollback tests; official documentation list; credential and SSRF review; baseline rule; SP-01 to SP-38; decision table. Presented for review; not saved. |
| 3 | 2026-10-26 | Owner's conditional approvals recorded, with the corrections below. Presented for review; not saved. |

**Revision 3 corrections:**

1. PagerDuty verification is described everywhere as administrative
   confirmation, with a fixed statement in the API contract and the docs
   (section 8.1, SP-07). Option P2 is removed.
2. Slack sends only on a deliberate verify request with
   `send_test_message: true`. Tests and kits use loopback contract
   receivers only. A test-environment provider lock is added (sections
   10 and 13.1; SP-23, SP-38, SP-39).
3. OD-14 B is applied: message content is limited to identifiers,
   severity and fixed link-free text (section 8.2). SP-15, SP-16 and
   SP-35 now check that excluded tenant data never appears.
4. Consistency fixes:
   - `verification_basis` is defined once and used throughout;
   - OD-10 is approved, so SP-26 is unconditional;
   - the saved proposal file is reconciled with the baseline rule
     (section 2) and SP-28;
   - the `0021` pre-check no longer contradicts its `NOT VALID`
     constraint (section 12, SP-31);
   - the decision table is replaced by the decision record.
5. Implementation stays BLOCKED until E-1.
6. `0018` to `0021` stay unapproved for deployment. `0021` is created
   only after E-1 to E-5.
7. Frozen paths and artifacts are unchanged (section 18).
8. Tiers L, R and P are distinguished (section 13), and SP-01 to SP-38
   keep their numbers.
9. No official-documentation finding is recorded. Every provider detail
   stays marked [D].
