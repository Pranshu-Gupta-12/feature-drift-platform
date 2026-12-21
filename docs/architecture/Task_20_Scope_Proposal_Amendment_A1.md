# Task 20 Scope Proposal — Amendment A1 (decisions and corrections)

> **Status: Proposed — Not Approved.** This amendment proposes changes to
> `Task_20_Scope_Proposal_Notification_Service.md`. It has **not** been
> applied to that document, and it authorizes nothing. Task 20 has not
> been started. Task 19 remains *implemented; pending external
> verification*.

| Field | Value |
|---|---|
| Amends | `docs/architecture/Task_20_Scope_Proposal_Notification_Service.md` (unchanged, SHA-256 `fde964c0231a8034cd86f91d560a3683614ff54ffd8ca1d5b566df5fe295fe59`) |
| Baseline verified against | `FDDP_Task19_Complete_Source.zip`, SHA-256 `480a9e66cd550f94e950d74d79b52239e28b3f760f03d0db897f101396e54b19` |
| Prepared | 2026-10-17. Inspection only; no source, test, migration, workflow or EDD change. |

---

## 1. Verification of the proposal's assumptions

### 1.1 Confirmed

| Assumption | Evidence |
|---|---|
| `notification_channels` exists with RLS | `0009`; `0013` lines 88–90: `USING/WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)` |
| `fddp_app` can read alerts and channels | `0013` line 125: `GRANT SELECT, INSERT, UPDATE, DELETE` on `alerts`, `notification_channels`, … |
| Audit is written in the caller's transaction | `packages/audit/audit.go` `Record(ctx, tx, …)`; `apps/alert-rule-service/repository_pgx.go` begins a transaction and calls `Record` inside it |
| The migration-runner test needs no change for `0020` | `packages/audit/integration_test.go` `migrationFiles(t)` derives the files from the directory (the Task 19 exception) |
| CI runs new Go modules without a workflow change | `.github/workflows/go.yml` lines 11–14: the jobs discover `go.mod` files automatically |
| `verify-structure.sh` must allow each new `go.mod` | `ALLOWED_GO_MODULES` (lines 152–163) is an explicit list |
| Adding audit actions requires matching test entries | `packages/audit/redaction_test.go` `TestAUD02_EveryRegisteredActionAccepted` compares the registry size with `validEvents()` |
| Implementing tasks update the OpenAPI paths they serve | `openapi.yaml`: alert-rule paths carry 400/401/403/404/500 (Task 18) and query paths cite Task 17 |
| Kafka in the dev stack is unauthenticated | `tools/local-dev-stack/README.md`: "plaintext, local only"; no SASL or ACLs |

### 1.2 Corrections needed

| # | Finding | Effect on the proposal |
|---|---|---|
| F-1 | **`app.tenant_id` is settable by any `fddp_app` session**, and `0013` says that correct use "is an application-layer contract". RLS cannot detect a wrong tenant set by buggy or compromised code, nor a forged tenant in a Kafka event. | NS-28, NS-30, NS-53, NS-56, §7.1, B-9 and §12.2 overstate the protection → **A1** |
| F-2 | `alerts.triggered` carries the tenant in `metadata.tenant_id`, written by the producer. The broker has no authentication, so **any client with network access to the broker can produce an event with an arbitrary tenant**. | The router's tenant is only as trustworthy as broker access control → **A1** |
| F-3 | The conditional allowlist names `packages/rbac-policy/policy_test.py`, which **does not exist**. The real files are `validate_policy.py` (which pins `EXPECTED_RESOURCES` and a 30-cell matrix), `policy_test.go` and `README.md`. (`policy.yaml`'s own header comment carries the same stale name.) | **A2** |
| F-4 | `openapi.yaml` is listed as conditional, but the channel endpoints need it anyway: error responses (400/401/403/404/500/501) and a redacted `NotificationChannel` (the current schema returns full `config`). | **A2** |
| F-5 | `.github/workflows/go.yml` is in the allowlist "only if needed". It is **not** needed (F-1.1 above). | Remove it; workflows stay frozen → **A2** |
| F-6 | §3.1 verifies channels **synchronously in the API**, and §3.2 puts the adapters in the worker. There is no shared location for the egress guard, the signer and the SMTP client, so they would be duplicated. | New decision **OD-16** → **A2** |
| F-7 | The rollback text does not say where the reverse script lives. `migrate.sh` applies **every** `*.sql` file under `migrations/`, so a reverse script placed there would be executed. | **A6** |
| F-8 | Without a delete or disable endpoint (OD-6 option A), a leaked or compromised webhook destination **cannot be revoked**; it keeps receiving tenant alert data. | OD-6 recommendation changed to B → **A4** |
| F-9 | §3.1 does not state the API's transaction boundaries (secret disclosure, network call during verify). | **A3** |
| F-10 | Email verification by SMTP acceptance (OD-7 option A) lets a tenant send alert mail to **unconsenting third parties**. | OD-7 recommendation changed to B → **A4** |

### 1.3 Internal consistency after A1–A7

| Check | Result |
|---|---|
| Allowlist ↔ frozen list | Consistent after A2. No path is in both; workflows, the EDD copies, ADR-0001–0008, `0001`–`0019`, `workers/alert-engine/**` and `workers/stream-worker/**` remain frozen. |
| Allowlist ↔ data flow | Consistent after A2. Every component in §6 has an allowlisted home (`apps/notification-service`, `workers/notification-dispatch-worker`, `packages/notification-delivery` if OD-16 = A). The router only *reads* `alerts` (frozen schema, no write). |
| Data flow ↔ transactions | Consistent after A3. No network I/O inside a database transaction anywhere (API, router, relay, worker). |
| Rollback ↔ restrictions | Consistent after A6. Forward-only migrations. The reverse script lives in the addendum and a test fixture, never under `migrations/`, and is only for disposable databases. |
| Criteria ↔ completion | Consistent after A7. Local NS-01–NS-80; real infrastructure NS-81–NS-85; gate NS-86. Contiguous; conditional criteria are recorded as NOT APPLICABLE when their decision is not chosen. |

---

## 2. Owner decision table (OD-1 to OD-16)

Recommendations are safe defaults for review, **not approvals**.
"Blocks" says whether implementation can start without the decision.

| Id | Question | Options | Recommended | Consequences (security · compatibility · implementation) | Blocks |
|---|---|---|---|---|---|
| OD-1 | What is Task 20? | A Notification Service · B baseline-statistics producer · C Alerts API | **A** | **Sec:** none. **Compat:** follows EDD §33 order. **Impl:** no alert fires end to end until B exists; tested with synthetic events. | Yes |
| OD-2 | Start before Task 19 AE-55 passes? | A start local work; real-infra completion needs AE-55 · B wait | **A** | **Sec:** none. **Compat:** if AE-68 exposes a relay defect, the consumer may need rework. **Impl:** NS-86 gate enforces the order. | Yes |
| OD-3 | Develop `0020` on unapproved `0018`/`0019`? Add tenant-consistent FKs? | A yes, non-deployable · B wait. FK: A1 composite `(tenant_id, id)` FKs · A2 application checks only | **A + A1** | **Sec:** composite FKs make a cross-tenant reference impossible at the database level for the new table. **Compat:** additive `UNIQUE (tenant_id, id)` on `alerts` and `notification_channels`; renumber if `0018`/`0019` change. **Impl:** small. | Yes |
| OD-4 | RBAC for channels (no resource in `policy.yaml`) | A new `notification_channel` mirroring `alert_rule` · B reuse `alert_rule` grants · C new resource, **owner + admin only** | **C** | **Sec:** a channel is an outbound data destination; C stops ML engineers and viewers from creating exfiltration endpoints. **Compat:** an EDD §23 deviation; edits a Task 7 canonical file (`policy.yaml`, `validate_policy.py`, `policy_test.go`, README); other services re-embed it with unchanged grants. **Impl:** small. | Yes |
| OD-5 | Routing | A tenant-wide (all verified, enabled channels) · B per-rule mapping table and API | **A** | **Sec:** A sends every alert (feature names, values) to every channel — data minimization is weaker; documented. **Compat:** A deviates from EDD §21 "per-rule config" but keeps ADR-0007 D-5; B reverses D-5 and adds a non-§24 API. **Impl:** A small; B a later task. | Yes |
| OD-6 | Endpoints beyond §24 | A §24 only · **B add `DELETE /v1/notification-channels/{id}` (soft-disable, audited)** · C B plus list/get | **B** | **Sec:** revocation of compromised or obsolete destinations (F-8). **Compat:** non-§24 endpoint; OpenAPI addition; `disabled_at` column; pending deliveries to a disabled channel end `failed_permanent` (`channel_disabled`). **Impl:** small. | Yes |
| OD-7 | Email verification | A SMTP acceptance of a test mail · **B one recipient per channel plus code confirmation through the same verify endpoint** (call 1 sends a code; call 2 with `{ "code" }` confirms) | **B** | **Sec:** B proves recipient consent; the code is stored hashed, expires in 15 min, at most 5 attempts, compared in constant time. A enables mail to unconsenting third parties (F-10). **Compat:** optional request body on the §24 verify endpoint (OpenAPI change); one recipient per channel. **Impl:** moderate. | Yes |
| OD-8 | Signing secret: generation, storage, disclosure | **A** 32 bytes from `crypto/rand`, shown once (201, `Cache-Control: no-store`), stored AES-256-GCM with a random nonce and **AAD = tenant id + channel id**, key id, keys from runtime configuration · A′ asymmetric sealing (API holds the public key only) · B wait for KMS | **A** (A′ as later hardening) | **Sec:** AAD binding stops ciphertext swapping between tenants or rows; a lost secret means creating a new channel and deleting the old one (OD-6); the runtime key is interim versus EDD §28 KMS. **Compat:** redacted `NotificationChannel` response (OpenAPI). **Impl:** stdlib only. | Yes |
| OD-9 | SSRF and DNS rebinding | **A** HTTPS only; port 443 plus an owner-approved allowlist; no userinfo; URL ≤ 2,048 characters; deny-list checked **in `net.Dialer.Control` on the actual connect address**; `Transport.Proxy = nil`; no redirects (3xx is permanent); a test-only override refused when the production marker is set · B allowlist of destinations per tenant | **A** | **Sec:** connect-time checks defeat rebinding; ignoring the proxy prevents bypass through `HTTP(S)_PROXY`. **Compat:** tenants cannot use private endpoints. **Impl:** small. | Yes |
| OD-10 | Retry, idempotency, duplicates | **A** PostgreSQL-scheduled retries: 8 attempts, 30 s base ×2, full jitter, 1 h cap (≈ 64 min until dead-letter), honour `Retry-After` up to the cap; webhook idempotency header; email deterministic `Message-ID: <notification_id@…>`; email **at-least-once** · A″ email at-most-once (`unknown_outcome`, no re-send) · B Kafka delay topics | **A** | **Sec:** none new. **Compat:** a recorded deviation from Kafka-driven retry (EDD §21). **Impl:** duplicate email after a crash between send and record is possible and documented; A″ trades duplicates for possible loss. | Yes |
| OD-11 | Notify on Task 19 reminders? | Yes · No | **Yes** | **Sec:** none. **Compat:** matches ADR-0008 D5 intent. **Impl:** reminders repeat each suppression window until an Alerts API exists. | No (default Yes) |
| OD-12 | Audit scope | Audit channel `created`, `verified` and `disabled` (OD-6) in the **same transaction** as the change; payloads `id`, `type`, `verified`, `verified_at`, `disabled_at` only; failed verifications and deliveries not audited | **As stated** | **Sec:** no config, URL, recipient, secret, code or tenant text in audit; `packages/audit` rejects credential-like content (AUD-D16). **Compat:** same pattern as ADR-0006 and ADR-0007. **Impl:** registry and test entries. | No (default as stated) |
| OD-13 | SMTP test infrastructure | **A** real SMTP sink (Mailpit-class, pinned) **in the verification kit only**; local tests use an in-repo minimal SMTP responder (no new third-party module) · B add the sink to `tools/local-dev-stack` | **A** | **Sec:** the kit binds to 127.0.0.1. **Compat:** no repository change. **Impl:** a test helper. | No (blocks only NS-85) |
| OD-14 | Component split | Router and relay in `apps/notification-service`; adapters and retry in `workers/notification-dispatch-worker` | **Approve** | **Sec:** egress concentrated in the worker (plus API verify, see OD-16). **Compat:** EDD §12/§17.2/§18. **Impl:** two modules. | Yes |
| OD-15 | `notifications.dispatch` topic | Key `sha256(lower(tenant):lower(channel))`; partitions 6 and RF 1 locally, configurable; created if missing, never altered | **Approve** | **Sec:** none. **Compat:** a slow channel can delay others on the same partition (head-of-line). **Impl:** small. | No (default) |
| **OD-16** (new) | Where verification and adapter code live (F-6) | **A** new shared Go module `packages/notification-delivery` (egress guard, signer, SMTP client, secret crypto) used by the API (synchronous verify, OpenAPI 200) and the worker · B verify asynchronously via the worker (202, plus a GET endpoint) · C duplicate the code | **A** | **Sec:** one audited egress implementation; but the API also holds the secret key and SMTP credentials. B keeps them in the worker only. **Compat:** A adds a `packages/` directory beyond EDD §25 (precedent: `packages/audit`) and a `verify-structure.sh` entry; B changes the OpenAPI response semantics. **Impl:** A moderate; C rejected. | Yes |

**Decisions you would approve:** OD-1 to OD-16. Implementation can begin only after explicit approval of all those marked *Blocks: Yes*. OD-11, OD-12 and OD-15 need confirmation of their defaults; OD-13 only blocks the real SMTP criterion.

---

## 3. Topics examined

| Topic | Position after A1 |
|---|---|
| RBAC | OD-4 C. Every handler calls `Authorize(role, "notification_channel", action)`. Unauthenticated → 401; denied → 403 before any SQL. |
| Routing | OD-5 A. Only `verified AND disabled_at IS NULL AND type IN ('email','webhook')`. Zero channels → `notification_unrouted` (log and metric), no rows. |
| Signing secret | OD-8 A. Generated server-side; returned exactly once after commit; never logged, audited, placed in Kafka or returned again. Key ids allow rotation (decrypt with any listed key, encrypt with the active one). A missing or unknown key fails closed. |
| SSRF / DNS rebinding | OD-9 A, applied identically by the API verify path and the worker through OD-16. Denied ranges include 0.0.0.0/8, 10/8, 100.64/10, 127/8, 169.254/16 (metadata), 172.16/12, 192.0.0/24, 192.168/16, 198.18/15, 224/4, 240/4, ::/128, ::1, fc00::/7, fe80::/10, ff00::/8, and IPv4-mapped, NAT64 and 6to4 forms of any of them. |
| Retry, idempotency, duplicates | OD-10 A. `notification_id` is stable across attempts. The Kafka event id is UUIDv5(`notification_id`, attempt). Stale or duplicate attempts are no-ops. Email header injection prevented: CR/LF removed from every tenant-derived value; subject is fixed text plus ids. |
| Audit boundaries | OD-12. Create: one transaction (insert channel, audit record) → commit → reveal secret. Verify: network send **outside** any transaction, then one transaction (update and audit). Disable: one transaction. An audit failure rolls the mutation back (500), as in `apps/alert-rule-service`. |
| SMTP testing | OD-13 A. In-repo minimal SMTP responder for local tests (not real-SMTP evidence); a real SMTP sink only in the external verification kit (NS-85). |
| Task 19 dependency | OD-2 A. Task 20 is never complete before AE-55 PASS (NS-86). Task 20's real-infrastructure run must use a stack where the Task 19 kit has passed. |
| Migration chain | `0018` (sign-off pending) → `0019` (not approved) → `0020` (proposed, not approved): developed on top, applied only to disposable scratch databases, never deployed. If `0018` or `0019` changes, `0020` is renumbered and re-verified. |
| Tenant isolation | Application-level only (A1). RLS is a second layer conditional on correct `app.tenant_id` use; it does not stop tenant spoofing. |

---

## 4. Amendments

Each amendment lists the target section of the proposal, the change and
the reason.

### A1 — Tenant-isolation statements (F-1, F-2)

**§7.1**: replace the three bullets with:

> - **Isolation model (application-level, not a complete security boundary).**
>   PostgreSQL RLS policies on the new tables filter rows by
>   `app.tenant_id`, but that setting is chosen by the application session;
>   any `fddp_app` connection can set any tenant (`0013`: "an
>   application-layer contract"). RLS therefore catches queries that run
>   under the correct tenant context but omit a tenant predicate. It does
>   **not** prevent tenant spoofing by buggy or compromised code, or by a
>   forged Kafka event.
> - **Where tenant authenticity comes from.**
>   - The API: signature-verified OIDC claims (`packages/auth-middleware`).
>     A client-supplied tenant is never used.
>   - The router and worker: `metadata.tenant_id` as written by the
>     producer (the Task 19 relay). This is trusted **only to the extent
>     that broker produce access is restricted**. The dev stack's Kafka is
>     plaintext with no ACLs; production broker authentication and ACLs are
>     outside Task 20 and recorded as a deployment prerequisite.
> - **Consistency checks.** Every router or worker transaction sets
>   `SET LOCAL app.tenant_id` to the validated event tenant, requires the
>   referenced alert or dispatch row to be visible in that context, and
>   writes only rows with that tenant. With OD-3 A1, composite foreign keys
>   additionally make it impossible for a dispatch row to reference another
>   tenant's alert or channel.
> - **Relay role.** `fddp_notification_relay` reads every tenant's outbox
>   rows (ids only), like `fddp_alert_relay`. This is an accepted, documented
>   limitation.

**B-9**: replace the effect text with "Notification code inherits the same
limits. RLS is a second layer conditional on correct `app.tenant_id` use
and does not prevent tenant spoofing (§7.1)."

**§12.2**: replace the isolation risk row with "Application-level isolation:
caller-settable tenant context; unauthenticated dev broker; relay reads all
tenants' outbox ids | Composite FKs (OD-3 A1), consistency tests (NS-75),
documented production prerequisite (broker auth/ACLs), ADR-0005 path."

**Criteria rewording:**

| Id | New text |
|---|---|
| NS-28 | Router: an `alert_id` not visible with `app.tenant_id` set to the event's tenant → quarantined (`unknown_alert`), no dispatch rows. *(Verifies the consistency check; it does not establish that the event's tenant is authentic.)* |
| NS-30 | Router: the tenant comes only from the validated `metadata.tenant_id`, applied with `SET LOCAL`. A malformed tenant is quarantined. No other source is used. |
| NS-53 | Worker: the dispatch row is read with `app.tenant_id` set from the event. A row not visible in that context (absent, or another tenant's) → quarantined, no send. |
| NS-56 | RLS defense-in-depth check: a `fddp_app` session with `app.tenant_id` = A sees none of tenant B's rows in the new tables, and an unset context sees none. *(This verifies the policies only. Because the context is caller-settable, it is not evidence of isolation against code that sets the wrong tenant.)* |

### A2 — Allowlist corrections (F-3 to F-6)

| Change to §10 | New content |
|---|---|
| Move `packages/schema-contracts/openapi/openapi.yaml` from 10.2 to **10.1** | Limited to `/notification-channels` paths and the `NotificationChannel*` schemas: error responses, redacted response, one-time `signing_secret` on 201, the optional verify `code` (OD-7 B) and `DELETE` (OD-6 B) |
| Replace `policy.yaml`, `policy_test.py`, `README.md` in 10.2 | `packages/rbac-policy/policy.yaml`, `validate_policy.py`, `policy_test.go`, `README.md` (OD-4 A or C only). The stale `policy_test.py` name in `policy.yaml`'s header may be corrected in the same change. |
| Remove `.github/workflows/go.yml` from 10.1 | CI discovers `go.mod` files; all workflows stay **frozen** |
| Add to 10.1 (OD-16 A) | `packages/notification-delivery/**` (new Go module) |
| Note under 10.1 | `tools/verify-structure.sh` gains up to three `go.mod` entries (service, worker, delivery package) and the new package directory |

### A3 — Transaction boundaries in the API (F-9)

Add to §3.1:

> **Create:** one transaction (insert the channel with the secret ciphertext;
> `audit.Record`) → commit → respond 201 with the secret
> (`Cache-Control: no-store`). If the commit or audit fails, the secret is
> never disclosed.
>
> **Verify (webhook):** a read in a short transaction → commit → signed test
> delivery with **no transaction open** → on success, one transaction
> (`UPDATE … SET verified, verified_at` where still `verified = false` and
> `disabled_at IS NULL`; `audit.Record`). Failures change nothing and are
> not audited.
>
> **Verify (email, OD-7 B):**
>
> - **Call 1** stores a hashed code and its expiry, then sends it outside the
>   transaction.
> - **Call 2** compares the submitted code in constant time inside a
>   transaction, updates the channel and records the audit entry.
>
> **Disable (OD-6 B):** one transaction (set `disabled_at`; `audit.Record`).

### A4 — Decision-driven scope additions (F-8, F-10)

- **§3.1:** add `DELETE /v1/notification-channels/{id}` (soft-disable,
  idempotent 204, the same 404 rule). Email channels have **exactly one**
  recipient. Verify accepts an optional `{ "code" }`.
- **§3.2 and §6.3:** at claim time, a disabled or unverified channel ends
  the dispatch as `failed_permanent` with result code `channel_disabled` or
  `channel_unverified`, without sending.
- **§4 exclusions:** replace the "Channel list, get, update, delete or
  disable" row with "Channel list, get and update endpoints (OD-6 C not
  chosen)".

### A5 — Delivery details (OD-8 to OD-10)

Add the specifics of decision table rows OD-8, OD-9 and OD-10 to §3.2, §7.2
and §7.5 verbatim. These cover:

- AAD binding, key ids and fail-closed behaviour;
- connect-time IP checks, `Proxy = nil`, ports, userinfo and length limits,
  and the denied ranges in §3 above;
- the retry schedule, `Retry-After`, deterministic `Message-ID`, CR/LF
  stripping, and at-least-once delivery for email.

### A6 — Migration and rollback (OD-3, OD-6, OD-7, F-7)

**§8 table:** add the following.

| Object | Change |
|---|---|
| `notification_channels` | `disabled_at TIMESTAMPTZ NULL`; `verification_code_hash BYTEA NULL`, `verification_expires_at TIMESTAMPTZ NULL`, `verification_attempts SMALLINT NOT NULL DEFAULT 0` (OD-7 B); `UNIQUE (tenant_id, id)` |
| `alerts` | `UNIQUE (tenant_id, id)`, additive (OD-3 A1) |
| `notification_dispatches` | Composite FKs `(tenant_id, alert_id)` → `alerts (tenant_id, id)` and `(tenant_id, notification_channel_id)` → `notification_channels (tenant_id, id)` (OD-3 A1); status adds no new value (disabled channels use `failed_permanent`) |

**§8 rollback:** add "The reverse script is kept in the Task 20 decision
addendum and embedded in a `apps/notification-service` integration test
fixture. **It is never placed under `packages/db-schema/migrations/`,
because `migrate.sh` applies every `*.sql` file there.** It runs only
against disposable scratch databases."

### A7 — Acceptance criteria renumbering and additions

**New local criteria NS-74 to NS-80** are inserted after NS-73. The old
real-infrastructure criteria NS-74 to NS-78 become NS-81 to NS-85, and the
gate NS-79 becomes **NS-86**. NS-01 to NS-73 keep their numbers (with the
A1 rewordings).

| Id | Criterion | Level |
|---|---|---|
| NS-74 | ADR-0009 and both READMEs state the isolation model and trust assumptions of A1 (application-level isolation; caller-settable context; broker access as a production prerequisite) | Review |
| NS-75 | Tenant consistency: inserting a dispatch row that references another tenant's alert or channel fails (composite FK, OD-3 A1). If A2 is chosen instead, the application check rejects it. | Integration |
| NS-76 | Egress: `HTTP_PROXY`/`HTTPS_PROXY` are ignored; URLs with userinfo, a disallowed port or over-length are rejected; every denied range (including IPv4-mapped, NAT64 and 6to4 forms) is refused at connect time | Unit + Integration |
| NS-77 | Email: CR/LF in tenant-derived values never reaches headers; `Message-ID` is deterministic per `notification_id`; one recipient per channel | Unit + Integration |
| NS-78 | Secret crypto: a ciphertext moved to another channel's or tenant's row fails to decrypt (AAD); an unknown key id fails closed; the secret appears only in the 201 response | Unit + Integration |
| NS-79 | Disable (OD-6 B): 204, audited; the router stops routing to it; pending dispatches end `failed_permanent` (`channel_disabled`) without sending; same 404 rule. *Recorded NOT APPLICABLE if OD-6 ≠ B.* | Integration |
| NS-80 | Email verification code (OD-7 B): sent once per request; stored hashed; expires after 15 min; at most 5 attempts; constant-time comparison; the code never appears in logs, audit or responses. *Recorded NOT APPLICABLE if OD-7 ≠ B.* | Integration |
| NS-81 | (old NS-74) Real Kafka: router and relay on real `alerts.triggered` and `notifications.dispatch` | Real infra |
| NS-82 | (old NS-75) Real Kafka: worker offsets and restart | Real infra |
| NS-83 | (old NS-76) Real Kafka: broker outage, recovery and drain | Real infra |
| NS-84 | (old NS-77) Real HTTPS receiver | Real infra |
| NS-85 | (old NS-78) Real SMTP sink | Real infra |
| NS-86 | (old NS-79) **Gate:** NS-81 to NS-85 PASS **and** Task 19 AE-55 PASS on the same or an earlier real-infrastructure run | Gate |

**Reference updates:** B-2 and §11 refer to NS-86 (gate), NS-81–NS-85
(real infrastructure) and NS-01–NS-80 (local). §9's closing line becomes
"NS-01 to NS-86 is contiguous."

---

## 5. What stays unchanged

- Task 20's identity (Notification Service, email and webhook) and the
  exclusions of Slack, PagerDuty, the Alerts API, the baseline-statistics
  producer and engine changes.
- No change to either EDD copy, ADR-0001–ADR-0008, migrations
  `0001`–`0019`, `workers/alert-engine/**`, `workers/stream-worker/**` or
  any workflow.
- Migrations `0018` and `0019` remain unapproved; `0020` is proposed only
  and will not be created until approval.
- No claim of real Kafka or MinIO verification. Task 19 remains
  *implemented; pending external verification*. Task 20 and Task 21 are not
  started.
