# Task 20 Decision Addendum: Notification Service

**Status:** Implementation record for the approved scope
[`Task_20_Final_Scope_Proposal_Notification_Service.md`](Task_20_Final_Scope_Proposal_Notification_Service.md)
(SHA-256 `c4e74a3b6fc8d071b477ddc7fe81fbc3b187c54e4b38f7a08337a42390239a45`,
approved by the owner). Companion to
[ADR-0009](ADR-0009-notification-service.md) (Proposed).
**Task 20 status:** implemented; **pending external verification**.
NS-81 to NS-85 (real infrastructure) and NS-86 (gate, requiring Task 19
AE-55) have **not** been run.
**Migration `0020`:** not approved for deployment; disposable databases
only; depends on the unapproved `0018`/`0019`.

This addendum records the decisions taken while implementing the approved
scope where the scope left a detail open or two of its statements had to
be reconciled, the reviewed reverse script (§10.3) and the unresolved
blockers. It changes no approved decision (OD-1 to OD-16).

## 1. Implementation decisions

| Id | Topic | Decision | Basis |
|---|---|---|---|
| D-1 | Email code attempts | Wrong codes 1 to 5 answer `invalid_code` and are counted; the fifth also invalidates the code. Any later attempt answers `code_exhausted` until a new code is requested (step 1, subject to the 60 s limit, resets attempts). | §5.3 "more than 5 failed attempts → `code_exhausted`; code invalidated" and NS-80 "at most 5 attempts" |
| D-2 | Email code send failure | Any failed code send answers 422 `verification_failed` with reason `unreachable_or_blocked`, whatever the SMTP class; the stored code becomes unusable at expiry. | §7.1 email step 1 |
| D-3 | Live claims in the worker | A row `in_flight` with a live claim is **never sent concurrently** (NS-49). Instead of committing the offset immediately, the worker re-evaluates Tx A with **bounded, backing-off waits**: 1 s, doubling, capped at 15 s, never sleeping past the claim's expiry (+250 ms). It stops when the holder records (→ stale or final no-op, offset committed) or the claim expires (→ one re-send). The total wait per record is bounded at 10.5 min; a claim whose expiry exceeds the 10-minute maximum claim TTL plus 30 s skew (impossible for a compliant worker), or a wait beyond the bound, is quarantined (`claim_anomaly`, `dispatch_claim_anomaly` logged) — never waited on forever, never sent concurrently. **Retained by owner instruction (2026-10-18)**; formalized in Amendment A2. | §7.4 lists "a live claim exists" as a no-op, while §7.4 step 5 and NS-50 require that a crash after the send is recovered by a re-send after the claim expires. A redelivered record usually arrives before the claim expires, so an immediate no-op would strand the row `in_flight` and break §7.5. |
| D-4 | Retry outbox row | The worker inserts the attempt + 1 outbox row **without** `ON CONFLICT`: `fddp_app` has no `SELECT` on `notification_outbox` (§10.1), which PostgreSQL requires for a conflict target. Exactly one Tx B can reach the insert per attempt (row lock plus the `in_flight` / `attempts` check), so the unique key cannot already exist. `0020`'s grants stay as approved. | §10.1 grants |
| D-5 | Relay locking | Tx L1 is one `SELECT` (no lock held across the produce); Tx L2 marks `published_at` only if still unpublished. Two relays, or a crash after the broker ack, can publish a row twice with the **same** event id; the worker's attempt check makes the duplicate a no-op. | §7.3 L1 / produce / L2 |
| D-6 | Verification delivery body | A webhook verification sends the full §5.4 key set with `"test": true` and `null` alert fields, signed and with the §5.4 headers, so receivers parse one schema. | §5.3, §5.4 |
| D-7 | Router validation | Besides the §7.2 checks, `alert_rule_id`, `model_id` and `model_version_id` must be UUIDs or empty (`invalid_metadata`); `feature_name` and `metric_type` are stripped of control characters and bounded to 256 bytes; non-finite numbers become `null` in the snapshot. Severity and status are mapped to the fixed lowercase vocabulary. | §5.4, §5.5 (no tenant control characters) |
| D-8 | Worker validation | The event id must equal UUIDv5(notification id, attempt), attempt 1–8, channel type EMAIL or WEBHOOK; a row whose alert, channel or type differs from the event is quarantined (`dispatch_mismatch`). An unreadable channel config → `failed_permanent` (`invalid_config`). Claim-time permanent outcomes (`channel_disabled`, `channel_unverified`, `secret_unavailable`) leave `attempts` unchanged (no delivery attempt was made). | §7.4 |
| D-9 | Claim TTL | `NOTIFICATION_CLAIM_TTL`, default 60 s = send timeout (30 s, the SMTP client's total timeout; webhooks use 10 s) + 30 s margin; values below 35 s or above 10 min are refused at startup (the upper bound makes D-3's anomaly check sound). | §7.4 "send timeout + margin" |
| D-10 | Email subject | `[FDDP] <Severity> drift alert <alert_id>` with Severity one of Warning, Critical or Unspecified — fixed text, the severity vocabulary and the alert UUID; never tenant text. | §5.5 |
| D-11 | API-key principals | Besides the OIDC-only authenticator, the handlers reject any principal whose `AuthMethod` is not `oidc` (401). | §4.2 "API keys are not accepted" |
| D-12 | DNS names at creation | Creation accepts any syntactically valid DNS name (including names such as `localhost`); every connection is checked at connect time, which blocks loopback, private and metadata addresses whatever the name resolves to. | §8.3 ("DNS answers are checked again at connect time") |
| D-13 | Additional log events | `dispatch_event_published`, `topic_created` (relay); `notification_retry_scheduled`, `dispatch_noop`, `dispatch_claim_wait`, `dispatch_claim_anomaly`, `transient_failure` (worker); `api_error` (API). They carry ids and classes only. | §8.4 allowed fields |
| D-14 | Test isolation of the relay role | Tests apply `0020` to scratch databases with `fddp_notification_relay` renamed to a per-run role (random password, dropped afterwards), so the cluster-wide real role is never altered or given a password. The real migration text is applied unchanged by the migration tests (NS-65) and by `packages/audit`'s migration-runner test (NS-69). | NS-37, NS-65, NS-67 |

## 2. Unresolved blockers

| Id | Blocker | Status |
|---|---|---|
| B-1 | Owner approval of the scope | **Resolved** — approved. |
| B-2 | Task 19 AE-55 (AE-65 to AE-68 on real Kafka) | Not run. Task 20 cannot complete before it passes (NS-86). |
| B-3 | Migrations `0018` (sign-off pending), `0019` (not approved), `0020` (not approved) | None deployable; disposable databases only. |
| B-4 | Baseline-statistics producer | Absent; verified with synthetic events only. |
| B-5 | AE-79 audit delivery on real Kafka + MinIO | Unverified; channel audit records use the same path. |
| B-6 | KMS / secrets manager | Absent; interim configured keys. |
| B-7 | Kafka authentication and ACLs | Production prerequisite. |
| B-8 | Alerts API | Absent. |
| B-9 | OpenAPI contract update | **Resolved by [Amendment A2](Task_20_Scope_Amendment_A2.md) §A2.1:** the §4 change is applied to `openapi.yaml` and `apps/web-dashboard/src/api/generated/**` is regenerated with the pinned generator (`@hey-api/openapi-ts` 0.99.0), generated output only. |
| B-11 | Frozen alert-engine migration test | **Resolved by [Amendment A2](Task_20_Scope_Amendment_A2.md) §A2.2:** only the migration-count assertion of `TestMigration0019_UpgradeFromTask18Database` changed; it still requires 0001–0018 skipped and 0019 applied, and now requires every later migration to be applied after 0019 and nothing else. |
| B-10 | Real-infrastructure verification kit for Task 20 | Not built in this task; NS-81 to NS-85 need a disposable stack with real Kafka, PostgreSQL/TimescaleDB, an SMTP sink and an HTTPS receiver. |

## 3. Reverse script for `0020` (disposable databases only)

Migrations are forward-only: `packages/db-schema/migrate.sh` has no down
step and applies **every** `*.sql` file under
`packages/db-schema/migrations/`, so this script must **never** be placed
there. It is kept only here and in
`apps/notification-service/testdata/0020_reverse.sql` (byte-identical;
NS-67 runs it against a scratch database and checks that the exact `0019`
catalog is restored). A rollback procedure for any shared environment is
part of a future deployment approval, not of Task 20.

```sql
-- Reverse script for migration 0020_notification_delivery.sql.
--
-- DISPOSABLE SCRATCH DATABASES ONLY. Migrations are forward-only:
-- packages/db-schema/migrate.sh has no down step and applies every *.sql
-- file under packages/db-schema/migrations/, so this file must NEVER be
-- placed there. It is kept only here (an integration-test fixture, NS-67)
-- and in docs/architecture/Task_20_Decision_Addendum.md. A rollback
-- procedure for any shared environment is part of a future deployment
-- approval, not of Task 20.
--
-- It drops the three new tables and their function, the two added UNIQUE
-- constraints, the webhook-secret CHECK, the nine added columns and the
-- relay role. DATA LOSS: delivery history, channel secrets, verification
-- state and quarantine evidence are destroyed. The role is cluster-wide:
-- DROP ROLE fails (and the whole script rolls back) while the role still
-- holds privileges in any other database.

BEGIN;

DROP TABLE IF EXISTS notification_outbox;
DROP TABLE IF EXISTS notification_dispatches;
DROP TABLE IF EXISTS notification_quarantine;
DROP FUNCTION IF EXISTS notification_quarantine_immutable();

ALTER TABLE alerts DROP CONSTRAINT IF EXISTS alerts_tenant_id_id_key;

ALTER TABLE notification_channels
    DROP CONSTRAINT IF EXISTS notification_channels_webhook_secret_check,
    DROP CONSTRAINT IF EXISTS notification_channels_tenant_id_id_key,
    DROP COLUMN IF EXISTS created_at,
    DROP COLUMN IF EXISTS verified_at,
    DROP COLUMN IF EXISTS disabled_at,
    DROP COLUMN IF EXISTS secret_ciphertext,
    DROP COLUMN IF EXISTS secret_key_id,
    DROP COLUMN IF EXISTS verification_code_hash,
    DROP COLUMN IF EXISTS verification_expires_at,
    DROP COLUMN IF EXISTS verification_attempts,
    DROP COLUMN IF EXISTS last_code_sent_at;

DROP ROLE IF EXISTS fddp_notification_relay;

COMMIT;
```

## 4. OpenAPI change (applied under Amendment A2)

Applied together with the regenerated dashboard client (Amendment A2
§A2.1).

```diff
--- a/packages/schema-contracts/openapi/openapi.yaml
+++ b/packages/schema-contracts/openapi/openapi.yaml
@@ -636,12 +636,21 @@
             application/json:
               schema: { $ref: "#/components/schemas/Error" }
 
-  # ---- Notification Channels (EDD §24) ----
+  # ---- Notification Channels (EDD §24; Task 20, ADR-0009) ----
   /notification-channels:
     post:
       tags: [Notification Channels]
-      summary: Create a notification channel (Slack/PagerDuty/webhook/email)
+      summary: Create an email or signed-webhook notification channel
       operationId: createNotificationChannel
+      description: >
+        OIDC bearer only (API keys are not accepted); RBAC resource
+        notification_channel, action create (owner and admin). The tenant
+        comes from the authenticated principal; a body tenant_id is
+        rejected. slack and pagerduty are not implemented in this phase
+        (501, nothing stored). The webhook signing_secret is returned
+        exactly once, in this response, after the transaction commits.
+      security:
+        - BearerAuth: []
       requestBody:
         required: true
         content:
@@ -649,27 +658,171 @@
             schema: { $ref: "#/components/schemas/NotificationChannelCreateRequest" }
       responses:
         "201":
-          description: Notification channel created
+          description: Channel created (unverified). Cache-Control is no-store.
+          headers:
+            Cache-Control:
+              schema: { type: string, enum: [no-store] }
           content:
             application/json:
-              schema: { $ref: "#/components/schemas/NotificationChannel" }
+              schema: { $ref: "#/components/schemas/NotificationChannelCreated" }
+        "400":
+          description: Validation failed (nothing stored)
+          content:
+            application/json:
+              schema: { $ref: "#/components/schemas/ValidationError" }
+        "401":
+          description: Missing or invalid bearer token (plain text `unauthorized`)
+          content:
+            text/plain:
+              schema: { type: string }
+        "403":
+          description: Authenticated but the role lacks this notification_channel action
+          content:
+            application/json:
+              schema: { $ref: "#/components/schemas/Error" }
+        "500":
+          description: Internal error, including a failed audit write (rolled back; no secret disclosed)
+          content:
+            application/json:
+              schema: { $ref: "#/components/schemas/Error" }
+        "501":
+          description: slack and pagerduty are not implemented in this phase
+          content:
+            application/json:
+              schema: { $ref: "#/components/schemas/Error" }
 
   /notification-channels/{id}/verify:
     post:
       tags: [Notification Channels]
       summary: Verify a notification channel
       operationId: verifyNotificationChannel
+      description: >
+        RBAC action update. Webhook — no body: a signed test delivery
+        ("test": true) answered 2xx verifies the channel. Email — step 1,
+        no body: a code is sent (202; another step 1 within 60 s → 429);
+        step 2, {"code"}: the code is checked (15-minute expiry, at most 5
+        failed attempts). An already verified channel → 200 no-op.
+      security:
+        - BearerAuth: []
       parameters:
         - name: id
           in: path
           required: true
           schema: { type: string, format: uuid }
+      requestBody:
+        required: false
+        content:
+          application/json:
+            schema: { $ref: "#/components/schemas/NotificationChannelVerifyRequest" }
       responses:
         "200":
-          description: Verification result
+          description: Verified (or already verified)
           content:
             application/json:
               schema: { $ref: "#/components/schemas/NotificationChannel" }
+        "202":
+          description: Email verification code sent
+          content:
+            application/json:
+              schema:
+                type: object
+                required: [status]
+                properties:
+                  status: { type: string, enum: [code_sent] }
+        "400":
+          description: Invalid id or body
+          content:
+            application/json:
+              schema: { $ref: "#/components/schemas/ValidationError" }
+        "401":
+          description: Missing or invalid bearer token (plain text `unauthorized`)
+          content:
+            text/plain:
+              schema: { type: string }
+        "403":
+          description: Authenticated but the role lacks this notification_channel action
+          content:
+            application/json:
+              schema: { $ref: "#/components/schemas/Error" }
+        "404":
+          description: >
+            Channel not found. Identical for nonexistent channels and
+            channels of another tenant.
+          content:
+            application/json:
+              schema: { $ref: "#/components/schemas/Error" }
+        "409":
+          description: The channel is disabled (`channel_disabled`)
+          content:
+            application/json:
+              schema: { $ref: "#/components/schemas/Error" }
+        "422":
+          description: >
+            Verification failed: `verification_failed` with a coarse reason
+            (blocked and unreachable destinations are deliberately merged),
+            or an email-code outcome (`invalid_code`, `code_exhausted`,
+            `code_expired`, `no_pending_code`).
+          content:
+            application/json:
+              schema: { $ref: "#/components/schemas/VerificationError" }
+        "429":
+          description: A verification code was sent less than 60 seconds ago
+          content:
+            application/json:
+              schema: { $ref: "#/components/schemas/Error" }
+        "500":
+          description: Internal error, including a failed audit write (rolled back)
+          content:
+            application/json:
+              schema: { $ref: "#/components/schemas/Error" }
+
+  /notification-channels/{id}:
+    delete:
+      tags: [Notification Channels]
+      summary: Disable (soft-delete) a notification channel
+      operationId: disableNotificationChannel
+      description: >
+        RBAC action delete. The first call sets disabled_at, ends the
+        channel's pending dispatches (failed_permanent, channel_disabled)
+        and is audited; repeats are no-ops (not audited). The row is kept
+        for delivery history; an in-flight send cannot be recalled.
+      security:
+        - BearerAuth: []
+      parameters:
+        - name: id
+          in: path
+          required: true
+          schema: { type: string, format: uuid }
+      responses:
+        "204":
+          description: Disabled (or already disabled)
+        "400":
+          description: Invalid id
+          content:
+            application/json:
+              schema: { $ref: "#/components/schemas/ValidationError" }
+        "401":
+          description: Missing or invalid bearer token (plain text `unauthorized`)
+          content:
+            text/plain:
+              schema: { type: string }
+        "403":
+          description: Authenticated but the role lacks this notification_channel action
+          content:
+            application/json:
+              schema: { $ref: "#/components/schemas/Error" }
+        "404":
+          description: >
+            Channel not found. Identical for nonexistent channels and
+            channels of another tenant.
+          content:
+            application/json:
+              schema: { $ref: "#/components/schemas/Error" }
+        "500":
+          description: Internal error, including a failed audit write (rolled back)
+          content:
+            application/json:
+              schema: { $ref: "#/components/schemas/Error" }
 
   # ---- Tenant & Users (EDD §24) ----
   /users/invite:
@@ -1234,22 +1387,83 @@
           type: object
           additionalProperties: true
 
-    # ---- Notification Channels (EDD §15.2 `notification_channels`) ----
+    # ---- Notification Channels (EDD §15.2 `notification_channels`; Task 20) ----
     NotificationChannel:
       type: object
+      description: >
+        Redacted channel view. The stored configuration, URL, full
+        recipient, signing secret and its ciphertext are never returned.
+      required: [id, type, verified, disabled, created_at, config]
       properties:
         id: { type: string, format: uuid }
-        tenant_id: { type: string, format: uuid }
         type: { type: string, enum: [slack, pagerduty, webhook, email] }
-        config: { type: object, additionalProperties: true }
         verified: { type: boolean }
+        disabled: { type: boolean }
+        created_at: { type: string, format: date-time }
+        config: { $ref: "#/components/schemas/NotificationChannelRedactedConfig" }
+
+    NotificationChannelRedactedConfig:
+      type: object
+      description: email → recipient_masked only; webhook → url_host only.
+      additionalProperties: false
+      properties:
+        recipient_masked: { type: string, example: "a***@example.com" }
+        url_host: { type: string, example: "hooks.example.com" }
+
+    NotificationChannelCreated:
+      description: >
+        The create response: the redacted channel plus, for webhook
+        channels only, the signing secret — disclosed exactly once.
+      allOf:
+        - $ref: "#/components/schemas/NotificationChannel"
+        - type: object
+          properties:
+            signing_secret:
+              type: string
+              description: whsec_ followed by base64url of 32 random bytes (webhook only)
+              pattern: "^whsec_[A-Za-z0-9_-]{43}$"
 
     NotificationChannelCreateRequest:
       type: object
       required: [type, config]
+      additionalProperties: false
       properties:
         type: { type: string, enum: [slack, pagerduty, webhook, email] }
-        config: { type: object, additionalProperties: true }
+        config:
+          description: >
+            email → exactly {"recipient": one address}; webhook → exactly
+            {"url": https URL on an allowed port, no userinfo or fragment,
+            at most 2,048 characters}. slack and pagerduty → 501.
+          oneOf:
+            - type: object
+              required: [recipient]
+              additionalProperties: false
+              properties:
+                recipient: { type: string, format: email, maxLength: 254 }
+            - type: object
+              required: [url]
+              additionalProperties: false
+              properties:
+                url: { type: string, format: uri, maxLength: 2048 }
+
+    NotificationChannelVerifyRequest:
+      type: object
+      additionalProperties: false
+      description: Email step 2 only; send no body for webhook verification and email step 1.
+      properties:
+        code: { type: string, minLength: 1, maxLength: 32 }
+
+    VerificationError:
+      type: object
+      required: [error]
+      properties:
+        error:
+          type: string
+          enum: [verification_failed, invalid_code, code_exhausted, code_expired, no_pending_code]
+        reason:
+          type: string
+          description: Present with verification_failed only.
+          enum: [unreachable_or_blocked, rejected, timeout]
 
     # ---- Tenant & Users (EDD §15.2 `tenants`, `users`) ----
     Tenant:
```
