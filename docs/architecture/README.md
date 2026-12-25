# docs/architecture

**Status:** Contains the authoritative EDD and the first ADR (populated as
part of Task 1 — this directory itself is not a scaffold placeholder like
the others, since its contents are Task 1 deliverables).

**Purpose (EDD §25):** Home for the approved Engineering Design Document
and all Architecture Decision Records (ADRs) that record decisions made
during implementation where the EDD left something open, or where a
conflict with the EDD had to be resolved and approved.

## Contents

- [`Feature_Drift_Detection_Platform_EDD.md`](Feature_Drift_Detection_Platform_EDD.md) —
  the full 33-section approved EDD, the authoritative architectural source
  of truth for this project.
- [`ADR-0001-stack-authority.md`](ADR-0001-stack-authority.md) — records
  the decision confirming the EDD's technology stack (Go, Python,
  Kafka, PostgreSQL, TSDB, object storage, Redis) as authoritative, and
  excluding the prior Node.js prototype from this architecture.

- [`ADR-0002-archival-worker.md`](ADR-0002-archival-worker.md) — records
  why raw prediction archival (Task 13) is a separate
  `workers/archival-worker` consuming `predictions.raw`, not part of the
  ingestion service.

- [`ADR-0003-stream-worker.md`](ADR-0003-stream-worker.md) — records
  the stream worker design (Task 16): a Go franz-go consumer calling the
  frozen Python drift engine through a long-lived NDJSON child process,
  in-memory windows rebuilt by replay behind a commit frontier, no DLQ,
  bounded bridge failures, and the time-only `drift_metrics` hypertable.

- [`ADR-0004-query-service-minimal-dashboard.md`](ADR-0004-query-service-minimal-dashboard.md)
  — **Accepted** (Task 17, owner 2026-12-10): the internal read-only Query Service (raw
  5-minute series up to 7 days, separate stream/batch series, OIDC plus
  `query:read` API keys, 501 for the deferred distribution endpoint, a
  SELECT-only TSDB role, no CORS) and the minimal React + TypeScript
  dashboard on an OpenAPI-generated client. Records open database
  tenant-isolation limitations confirmed by the Task 17 security
  investigation.

- [`ADR-0005-tenant-identity-hardening-proposal.md`](ADR-0005-tenant-identity-hardening-proposal.md)
  — **Accepted as future work** (owner 2026-12-10); **candidate A chosen**
  (owner 2026-12-12), implemented after the API Gateway; the
  gateway-independent part was done first as Task 22 (ADR-0012): a separate security
  task for database-verified tenant identity, TimescaleDB chunk access and
  credential handling across the reader, writer and OLTP roles. Candidate A
  is implemented by ADR-0015 (Task 25, complete 2026-12-15).

- [`ADR-0006-platform-audit-capability.md`](ADR-0006-platform-audit-capability.md)
  — **Accepted** (owner 2026-12-10): the Platform Audit Capability (transactional outbox,
  `packages/audit`, `apps/audit-service` relay and sink, append-only
  `audit_log_pointers`, fail-closed audit roles) and the audit retrofit of
  the existing mutating endpoints.

- [`ADR-0007-alert-rule-service.md`](ADR-0007-alert-rule-service.md) —
  **Accepted** (Task 18, owner 2026-12-10): the Alert Rule Service (CRUD only, OIDC bearer,
  validation vocabulary, overflow-safe pagination, 409 on referenced
  delete), its audit integration through `packages/audit`, and its
  application-level tenant-isolation limits.

- [`ADR-0008-alert-engine.md`](ADR-0008-alert-engine.md) — **Accepted** (owner 2026-12-10)
  (Task 19): the Alert Engine (`workers/alert-engine`), measurement-event
  publication by the stream worker on `drift.metrics.computed` with the
  publication-ordering gate, PostgreSQL-authoritative deduplication and
  event-time suppression, the alert-event outbox and relay, compliance
  audit of alert creation and reminders, migration `0019` (not approved for
  deployment) and every EDD deviation.

- [`Task_19_Decision_Addendum.md`](Task_19_Decision_Addendum.md) — the
  Task 19 decision addendum (Revision 2) that ADR-0008 implements: owner
  decisions, allowlist, migration design and acceptance criteria AE-01 to
  AE-80.

- [`ADR-0009-notification-service.md`](ADR-0009-notification-service.md) —
  **Accepted** (Task 20, owner 2026-12-10): the Notification Service (channel API, router
  and outbox relay in `apps/notification-service`; delivery, retries and
  dead-lettering in `workers/notification-dispatch-worker`; shared
  `packages/notification-delivery`), email and signed-webhook channels,
  SSRF-protected egress, one-time AES-256-GCM-encrypted signing secrets,
  tenant-wide routing, the `notification_channel` RBAC resource, migration
  `0020` (approved for deployment 2026-12-10), the application-level isolation
  model and every EDD deviation. Task 20 is implemented and externally
  verified (NS-86 PASS).

- [`Task_20_Final_Scope_Proposal_Notification_Service.md`](Task_20_Final_Scope_Proposal_Notification_Service.md)
  — the approved Task 20 scope (owner decisions OD-1 to OD-16, allowlist,
  transaction boundaries, acceptance criteria NS-01 to NS-86).

- [`Task_20_Decision_Addendum.md`](Task_20_Decision_Addendum.md) — Task 20
  implementation decisions D-1 to D-14, unresolved blockers (including the
  blocked OpenAPI contract update, B-9), the reverse script for `0020`
  (disposable databases only) and the drafted contract change.

- [`Task_20_Scope_Amendment_A2.md`](Task_20_Scope_Amendment_A2.md) —
  **approved** amendment to the Task 20 scope: regenerated dashboard
  client (generated output only), the alert-engine migration-count
  assertion, and the bounded live-claim behaviour (D-3).

- [`Task_20_Scope_Proposal_Notification_Service.md`](Task_20_Scope_Proposal_Notification_Service.md)
  and [`Task_20_Scope_Proposal_Amendment_A1.md`](Task_20_Scope_Proposal_Amendment_A1.md)
  — historical review artifacts superseded by the final proposal; kept
  unchanged.

Future ADRs should be added here as `ADR-000N-short-title.md`, numbered
sequentially.

- [`ADR-0010-baseline-stats-worker.md`](ADR-0010-baseline-stats-worker.md) —
  **Accepted** (r8, owner 2026-12-10): baseline statistics are produced by a separate Python
  worker (`workers/baseline-stats-worker`) that reuses the drift engine,
  polls pending baselines through a narrow database function, uses decile
  bins, skips `number-array` features, reads at most one million rows and
  records `pending` / `ready` / `failed` in migration `0022`'s new columns.

- [`ADR-0011-slack-pagerduty-channels.md`](ADR-0011-slack-pagerduty-channels.md)
  — **Accepted** (owner, 2026-12-12; Task 21): Slack incoming-webhook and
  PagerDuty Events API v2 channels on the Task 20 pipeline, sealed provider
  credentials, the test-environment provider lock, migration `0023`
  (approved for deployment 2026-12-12) and the provider documentation
  findings (accessed 2026-11-04). Implemented before entry criterion E-1
  was met, then ported onto the verified Task 20 code in r13 as the
  re-baseline (owner decision 2026-12-11; E-1 met). Task 21 complete
  (owner, 2026-12-12; Tier L and Tier R SP-35–SP-38 PASS, run #14); not
  provider-verified.

- [`Task_21_Scope_Proposal.md`](Task_21_Scope_Proposal.md) — the approved
  Task 21 scope (revision 3, SHA-256 `6929330c…`, kept byte-identical):
  owner decisions OD-1 to OD-15, entry criteria E-1 to E-6, acceptance
  criteria SP-01 to SP-39. It calls the ADR ADR-0010 and the migration
  `0021`; they are ADR-0011 and `0023` (renumbered 2026-12-11). It is
  excluded from docs lint (owner decision 2026-12-11), like the root EDD
  copy.

- [`ADR-0012-per-service-db-logins.md`](ADR-0012-per-service-db-logins.md)
  — **Accepted** (owner, 2026-12-12; Task 22, database hardening H-1,
  complete): one database login per
  service with only the privileges its code uses (migration `0024`, grant
  matrix), and the stream worker's tenant-checking `SECURITY DEFINER`
  functions for `drift_metrics` (`timeseries/0004`), closing the writer's
  chunk path. Not fixed here: the caller-settable `app.tenant_id` (ADR-0005
  candidate A). Both migrations approved for deployment (owner,
  2026-12-12).

- [`ADR-0013-api-gateway.md`](ADR-0013-api-gateway.md)
  — **Accepted** (Task 23 complete, owner 2026-12-13; API Gateway; owner
  decisions G1–G5, 2026-12-12):
  Envoy as the only public ingress plus a Go auth service (`ext_authz`) that
  authenticates, applies each service's own rule, answers unbuilt contract
  paths with 501 and applies per-tenant and per-API-key rate limits; the
  services keep their own checks. Migration `0025` (the gateway's login)
  approved for deployment (2026-12-13).

- [`ADR-0014-browser-login.md`](ADR-0014-browser-login.md)
  — **Accepted** (owner, 2026-12-14; Task 24, browser login, complete;
  owner decisions L1–L6, 2026-12-13): OIDC sign-in with PKCE at the API
  Gateway's auth service, a server-side session in Redis (tokens sealed;
  an `HttpOnly` cookie in the browser), the dashboard on the same origin
  behind Envoy with strict security headers, and the session's access
  token handed to the services as a bearer token, so they are unchanged.

- [`ADR-0015-tenant-assertions.md`](ADR-0015-tenant-assertions.md)
  — **Accepted** (owner, 2026-12-15; Task 25, ADR-0005 candidate A and the
  gateway's G-P4, complete; owner decisions A1–A6, 2026-12-14; `0026` and
  `timeseries/0005` approved for deployment): the API Gateway
  signs a short-lived HMAC assertion per request and database login, the
  database verifies it (`fddp_auth.begin_tenant`, migrations `0026` and
  `timeseries/0005`) and binds its tenant to the transaction, and
  restrictive row-level security policies admit only that tenant for the
  six request-path logins and the metrics reader (through
  `drift_metrics_reader_v`). The workers' logins, the notification router's
  new login and `fddp_app` keep `app.tenant_id`.

- [`ADR-0016-batch-reconciliation.md`](ADR-0016-batch-reconciliation.md)
  — **Accepted** (owner, 2026-12-15; Task 26, EDD Phase 4 part 1,
  **complete**; migrations approved for deployment): a Python batch worker under
  Temporal recomputes each tenant's day from the archive with the stream's
  drift engine (authoritative `batch` 5-minute windows), writes exact hourly
  and daily rollups (`drift_metrics_rollups`, read through a verified-tenant
  view) and purges 5-minute rows after 14 days and hourly rows after 90
  (migrations `0027`, `timeseries/0006`); the drift endpoint gains
  `resolution`.

- [`ADR-0017-ground-truth-concept-drift.md`](ADR-0017-ground-truth-concept-drift.md)
  — **Accepted** (owner, 2026-12-19; Task 27, EDD Phase 4 part 2,
  **complete**; migrations approved for deployment): delayed labels through
  `POST /v1/ground-truth`, Kafka `ground_truth.raw` and the archive (the
  archival worker's `ground_truth` mode); an optional `performance_spec` per
  model version (`0028`); the batch worker's `ConceptDay` joins labels to
  predictions (lookback 30 days, latest label wins) and writes daily
  accuracy, F1, AUC, Brier, ECE, macro F1, label counts and a standardized
  CUSUM (`timeseries/0007`), served at `resolution=1d`. Amends Tasks 9, 12,
  13 and 23 (18 built, 19 contract-only gateway operations).

- [`ADR-0018-backfill-reprocessing.md`](ADR-0018-backfill-reprocessing.md)
  — **Accepted** (owner, 2026-12-19; Task 28, EDD Phase 4 part 3,
  **complete**; migrations approved for deployment): reprocess jobs through the model
  registry (`reprocess_jobs`, `0029`; at most 92 days, one running and three
  waiting per tenant, cancel, list), computed by the batch worker's backfill
  pool against a chosen baseline, results kept apart from the live series
  (`drift_metrics_reprocess`, `timeseries/0008`) and read with the drift
  endpoint's `reprocess_job_id`. Amends Tasks 9, 23 (22 built, 17
  contract-only gateway operations) and 26.

- [`ADR-0019-concept-drift-alerting.md`](ADR-0019-concept-drift-alerting.md)
  — **Accepted** (owner, 2026-12-19; Task 29 **complete**; owner decisions
  M1–M8; migration approved for deployment): alert rules on the daily concept-drift metrics and their
  CUSUM (label of the `performance_spec`, suppression in days); the batch
  worker queues every written concept day (`concept_evaluation_queue`,
  `0030`) and the alert engine evaluates it with its existing alert, audit
  and outbox path, including days revised by late labels within 30 days.
  Amends ADR-0007, ADR-0008 (D3 unchanged for batch data-drift) and ADR-0017
  (closes C6).

- [`ADR-0020-narrow-worker-logins.md`](ADR-0020-narrow-worker-logins.md)
  — **Accepted** (owner, 2026-12-20; Task 30 **complete**; owner decisions
  W1–W4; migration approved for deployment): the notification router, dispatch worker, stream worker
  (OLTP), audit sink and baseline-stats worker logins lose every table
  privilege and run only their own definer functions (`0031`), which take
  the tenant from the stored rows; a stolen worker password can then only
  do that worker's job. The alert engine follows in its own ticket.
  Amends ADR-0012 and ADR-0015 A2.

- [`ADR-0021-narrow-alert-engine-login.md`](ADR-0021-narrow-alert-engine-login.md)
  — **Accepted** (owner, 2026-12-20; Task 31 **complete**; owner decisions
  A1–A3; migration approved for deployment): the
  alert engine's login, the last worker login on `app.tenant_id`, loses
  every table privilege and calls one definer function per evaluation step
  (`0032`), including its own audit function, each taking the tenant from
  the stored rule or alert; the engine keeps its logic, transaction and
  crash points. Amends ADR-0012, ADR-0015 A2 and ADR-0020 W2.

- [`ADR-0022-reprocess-jobs-screen.md`](ADR-0022-reprocess-jobs-screen.md)
  — **Accepted** (owner, 2026-12-21; Task 32 **complete**; owner decisions
  R1–R3; deployment order approved): the
  dashboard's Reprocess jobs view (start, watch, cancel, View results in
  the drift view) and a new read-only `listBaselines` operation in the
  contract, the baseline service and the gateway (23 built operations); no
  migration. Amends ADR-0004, ADR-0013 and ADR-0018.

- [`ADR-0023-alerts-inbox.md`](ADR-0023-alerts-inbox.md)
  — **Accepted** (owner, 2026-12-21; Task 33 **complete**; owner decisions
  A1–A5; migration approved for deployment): the
  alert-rule service lists the tenant's alerts with their context and
  acknowledges or resolves them (audited); migration `0033` lets its login
  read alerts and change only two columns; the gateway routes both (25
  built); the dashboard's Alerts view; an end-to-end step over the whole
  loop. Amends ADR-0004, ADR-0007, ADR-0012 and ADR-0013.

- [`ADR-0024-accounts-and-sign-up.md`](ADR-0024-accounts-and-sign-up.md)
  — **Accepted** (owner, 2026-12-22; Task 34 **complete**; owner decision
  U1 "own workspace", the rest from earlier decisions; migration approved
  for deployment): sign-up through Keycloak (local Keycloak,
  realm script, login theme), a new workspace for each new person, invites
  by e-mail, owner-only role changes and removal in the Tenant & RBAC
  service, its tenant and role copied into Keycloak attributes; migration
  `0034` (login `fddp_rbac`, the sign-in function); the gateway's sign-in
  lookup (28 built). Amends ADR-0012, ADR-0013, ADR-0014 and ADR-0015.

- [`ADR-0025-tenant-settings-and-api-keys.md`](ADR-0025-tenant-settings-and-api-keys.md)
  — **Accepted** (owner, 2026-12-22; Task 35 **complete**; owner decision
  K1, a 24-hour rotation window; the rest from earlier decisions;
  migration approved for deployment): the Tenant & RBAC service serves
  workspace settings (owner only, a new policy resource `tenant`) and API
  keys (create, rotate with two working keys for the window, revoke); the
  auth middleware honours the window; migration `0035`; 33 built
  operations. Amends ADR-0012, ADR-0013 and ADR-0024.

- [`ADR-0026-audit-log-api.md`](ADR-0026-audit-log-api.md)
  — **Accepted** (owner, 2026-12-23; Task 36 **complete**; owner decisions
  D1 split usage to Task 37, D2 status + download; the rest from earlier
  decisions; migration approved for deployment): the audit service
  serves the audit log (owner only, a new policy resource `audit_log`,
  filters, paging) and an asynchronous export (JSON Lines, status,
  download, kept 7 days) run by a worker with definer functions only;
  migration `0036`; 37 built operations. Amends ADR-0006, ADR-0012 and
  ADR-0013.
- [`ADR-0027-usage-metering.md`](ADR-0027-usage-metering.md)
  — **Accepted** (owner, 2026-12-23; Task 37 **complete**; owner decision
  U1 "Space used now"; the rest from earlier decisions; migration approved
  for deployment): the billing service counts predictions from
  the event stream, each once, measures stored raw data daily and serves
  `GET /v1/usage`; migration `0037`; 38 built operations. Amends ADR-0012
  and ADR-0013.
- [`ADR-0028-batch-upload.md`](ADR-0028-batch-upload.md)
  — **Accepted** (owner, 2026-12-23; Task 38 **complete**; owner decision
  B1 "Our own storage"; the rest from earlier decisions; migration approved
  for deployment): the ingestion service takes CSV and Parquet
  files through temporary upload links; a worker with definer functions
  only checks every row and sends the good ones, resuming after a crash;
  migration `0038`; 41 built operations. Amends ADR-0012, ADR-0013 and
  ADR-0018.
- [`ADR-0029-alert-escalation.md`](ADR-0029-alert-escalation.md)
  — **Accepted** (owner, 2026-12-23; Task 39A **complete**; owner decision
  G2 "Customer sets it"; the rest from earlier decisions; migration approved
  for deployment): an alert rule may have a critical value and a
  number of breaches in a row; its warning then becomes critical once, with
  one notification at once; accuracy e-mails say "Label" and "Day";
  migration `0039`. Amends ADR-0008, ADR-0019 and ADR-0023.
- [`ADR-0030-rolling-baselines-and-regression-metrics.md`](ADR-0030-rolling-baselines-and-regression-metrics.md)
  — **Accepted** (owner, 2026-12-24; Task 39B **complete**; from the EDD and
  earlier decisions; migrations approved for deployment): a baseline may be the last 7 to 90 complete days, moved
  forward after every nightly batch; regression targets get `mae`, `rmse` and
  `bias` every day, with change points and alerts; migrations `0040` and
  `timeseries/0009`. Amends ADR-0010 and ADR-0016 to ADR-0019.
- [`ADR-0031-drift-results-export.md`](ADR-0031-drift-results-export.md)
  — **Accepted** (owner, 2026-12-24; Task 39C **complete**; owner decision G3
  "Results only"; the rest from the EDD and earlier decisions; migrations
  approved for deployment): a model
  version's stored results, daily or hourly, as a CSV file written in the
  background and kept 7 days; no raw data; migrations `0041` and
  `timeseries/0010`. Amends ADR-0004, ADR-0012 and ADR-0013.
- [`ADR-0032-accuracy-view-and-results-download.md`](ADR-0032-accuracy-view-and-results-download.md)
  — **Accepted** (owner, 2026-12-24; Task 39D **complete**; owner decision K1 "Up to 90 days"; the rest from
  the EDD and earlier decisions): the dashboard shows the daily accuracy
  metrics up to 90 days back and downloads the CSV files of ADR-0031; daily
  results can be asked for up to 90 days back. No migration. Amends ADR-0004.
- [`ADR-0033-models-page-and-person-uploads.md`](ADR-0033-models-page-and-person-uploads.md)
  — **Accepted** (owner, 2026-12-24; Task 39E **complete**; owner decision N1: signed-in owners, admins and ML
  engineers may upload files, and N2: separate Sign in and Create account): a
  Models page, picking models by name, normal data as a static baseline. No
  migration. Amends ADR-0004, ADR-0013, ADR-0014 and ADR-0028.
- [`ADR-0034-one-command-local-demo.md`](ADR-0034-one-command-local-demo.md)
  — **Accepted** (owner, 2026-12-25; Task 41 **complete**; owner decision L1 "Build light demo"): one command
  starts the whole platform on one computer with a sample workspace; every
  component gets a `Dockerfile`. No change to behaviour, database or API.
- [`ADR-0035-model-repair.md`](ADR-0035-model-repair.md)
  — **Accepted** (owner, 2026-12-25; Task 43 **complete**; owner decision "way A"): from the predictions and true
  outcomes FDDP keeps, a worker trains a replacement for any model FDDP can score
  and tests it against the current one; a person approves it and downloads the
  file. Off until an owner or admin allows it. Migration `0042`.
- [`ADR-0036-alert-limits-and-addresses-page.md`](ADR-0036-alert-limits-and-addresses-page.md)
  — **Accepted** (owner, 2026-12-25; Task 44 **complete**): the Alerts page sets the limits that raise alerts and
  the e-mail addresses that receive them; one new operation lists the notification
  channels. No migration. Amends ADR-0004, ADR-0009, ADR-0013 and ADR-0023.
- [`ADR-0037-settings-page.md`](ADR-0037-settings-page.md)
  — **Accepted** (owner, 2026-12-25; Task 45 **complete**): the Settings page creates, replaces and revokes API keys
  and manages the team; two new operations list the keys and the people. No
  migration. Amends ADR-0004, ADR-0013, ADR-0024 and ADR-0025.
- [`ADR-0038-python-library.md`](ADR-0038-python-library.md)
  — **Accepted** (owner, 2026-12-25; Task 46 **complete**): the Python library sends predictions, correct answers and
  files with an API key, also in the background and from async code. Standard library
  only; no service changes.
- [`ADR-0039-workspace-commands.md`](ADR-0039-workspace-commands.md)
  — **Accepted** (owner, 2026-12-25; Task 40 **complete**): whoever runs the platform checks, suspends and resumes a
  workspace with a command on the server, not on the web; the two unbuilt
  `/v1/internal/tenants` operations left the contract. No migration. Amends EDD §23
  and §24, ADR-0006 and ADR-0013.
- [`ADR-0040-health-page.md`](ADR-0040-health-page.md)
  — **Accepted** (owner, 2026-12-25; Task 42 **complete**): one page of the site shows the operator, and nobody else,
  whether the platform is working, and e-mails every warning. One small program asks the
  queue and the database; no other service changes. Migration `0043`. Amends EDD §29.
