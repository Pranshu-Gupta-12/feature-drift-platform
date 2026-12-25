# Feature Drift Detection Platform — Monorepo

> **Build log.** This file is the task-by-task development record
> (Tasks 0–46), kept as written during development. Some "not yet"
> items further down were built in later tasks; the current overview is the
> top-level [README](README.md).

This repository implements the **Feature Drift Detection Platform (FDDP)**
per the approved Engineering Design Document (EDD), which is the
authoritative architectural source of truth for this project.

- Full EDD: [`docs/architecture/Feature_Drift_Detection_Platform_EDD.md`](docs/architecture/Feature_Drift_Detection_Platform_EDD.md)
- Architecture decision record for the stack: [`docs/architecture/ADR-0001-stack-authority.md`](docs/architecture/ADR-0001-stack-authority.md)

## Try it

You need [Docker](https://docs.docker.com/get-started/get-docker/) with Compose
2.20 or later, and nothing else. From the repository's folder:

```bash
docker compose -f tools/local-dev-stack/docker-compose.demo.yml up
```

The first start downloads and builds everything, so it takes much longer than
later ones. When it prints "The demo is ready", open <http://localhost:8000> in
Chrome or Edge and sign in with the user it shows. You see a sample fraud model
whose incoming data changed a few hours ago: the Drift page shows what changed,
Alerts the open alert, and <http://localhost:8025> its e-mail. Press Repair beside
the alert to let the platform build a better model; three more samples can be
repaired too. "Create account"
gives you an empty workspace, where you can add a model and upload files; its
confirmation e-mail arrives at the same place, and then you choose a password.

The services, the sign-in and the permissions are the real ones; the sample
model's data is invented. The demo is for local use only, not for production.
More, including how to stop and reset it:
[`tools/local-dev-stack/README.md`](tools/local-dev-stack/README.md#the-demo-task-41).

## Current Status

**Tasks 0–20 are implemented** (Phases 0–3 of EDD §33, plus the
Notification Service), together with the r8 additions: baseline statistics
(`workers/baseline-stats-worker`, ADR-0010) and raw-archive retention. CI
and the real-infrastructure acceptance runs verify them; owner acceptance is
recorded in the review pack, not here.

**Task 21** (Slack and PagerDuty notification channels, ADR-0011, migration
`0023`) was ported onto this code in r13 and is **complete** (owner,
2026-12-12; Tier L and Tier R SP-35–SP-38 PASS, run #14; not
provider-verified). Migration `0023` is approved for deployment (approval
only; see the db-schema README).

**Task 22** (database hardening H-1, ADR-0012): every service logs in as its
own database login with only the privileges its code uses (migration `0024`),
and the stream worker reaches `drift_metrics` only through tenant-checking
functions (`timeseries/0004`). **Complete** (owner, 2026-12-12; ADR-0012
Accepted); both migrations are approved for deployment (approval only). The
caller-settable tenant identity was closed for requests by Task 25 and
narrowed for the workers by Tasks 30 and 31.

**Task 23** (API Gateway, ADR-0013): the platform's public ingress — Envoy
plus a Go auth service (`apps/api-gateway`) that authenticates every request,
applies the owning service's own rule, answers 501 for contract paths no
service implements yet, and applies per-tenant and per-API-key rate limits;
the services keep their own checks. Its database login comes from migration
`0025`. **Complete** (owner, 2026-12-13); `0025` is approved for deployment.

**Task 24** (browser login, ADR-0014): people sign in to the dashboard
through the identity broker (OIDC with PKCE); the gateway keeps their tokens
in a server-side session (an `HttpOnly` cookie in the browser), serves the
dashboard on the same origin with strict security headers, and hands the
services a bearer token as before. **Complete** (owner, 2026-12-14); no
migration.

**Task 25** (tenant assertions, ADR-0015; ADR-0005 candidate A): the
gateway signs a short-lived assertion per request and database login, the
database verifies it and binds its tenant to the transaction, and the six
request-path logins and the metrics reader see only that tenant: their
passwords alone no longer choose a tenant. The workers' logins keep
`app.tenant_id`. **Complete** (owner, 2026-12-15); `0026` and
`timeseries/0005` are approved for deployment.

**Task 26** (batch reconciliation, ADR-0016; EDD Phase 4, part 1): a Python
batch worker under Temporal recomputes each tenant's day from the raw
archive with the same drift engine as the stream: authoritative 5-minute
windows (`computed_by = batch`), exact hourly and daily rollups, and a daily
purge (5-minute rows after 14 days, hourly after 90). The drift endpoint
gains `resolution`. Migrations `0027` and `timeseries/0006`. **Complete**
(owner, 2026-12-15); `0027` and `timeseries/0006` are approved for
deployment.

**Task 27** (ground truth and concept drift, ADR-0017; EDD Phase 4, part 2):
delayed labels through `POST /v1/ground-truth` (ingestion service, topic
`ground_truth.raw`, archived by the archival worker's `ground_truth` mode); an
optional `performance_spec` per model version (registry); a nightly
`ConceptDay` joins labels to predictions and writes daily accuracy, F1, AUC,
Brier, ECE, macro F1, label counts and their CUSUM statistics, served by the
drift endpoint at `resolution=1d`. Migrations `0028` and `timeseries/0007`.
Alerts on it came with Task 29. **Complete** (owner,
2026-12-19); `0028` and `timeseries/0007` are approved for deployment.

**Task 28** (backfill and reprocessing, ADR-0018; EDD Phase 4, part 3):
`POST /v1/models/{id}/versions/{version_id}/reprocess` (model registry)
queues a job that recomputes a range of days from the raw archive against a
chosen baseline; the batch worker's backfill pool (its own process, queue
and logins, one running job per tenant) computes it, and the results stay
apart from the live series (`drift_metrics_reprocess`, read with the drift
endpoint's `reprocess_job_id`). Jobs can be listed and cancelled.
Migrations `0029` and `timeseries/0008`. **Complete** (owner, 2026-12-19);
`0029` and `timeseries/0008` are approved for deployment. With Tasks 26–28,
EDD Phase 4 is complete.

**Task 29** (alerting on concept drift, ADR-0019): alert rules on the daily
concept-drift metrics (accuracy, F1, AUC, Brier, ECE, macro F1, label count)
and their CUSUM statistics, per label of the `performance_spec`; the batch
worker queues every concept day it writes (`concept_evaluation_queue`,
migration `0030`) and the alert engine evaluates it through its existing
alert, audit and outbox path, including days revised by late labels within
30 days; suppression in days. **Complete** (owner, 2026-12-19); `0030` is
approved for deployment.

**Task 30** (narrow worker logins, ADR-0020): the notification router,
dispatch worker, stream worker (OLTP login), audit sink and baseline-stats
worker lose every table privilege and run only their own `SECURITY DEFINER`
functions (migration `0031`), which take the tenant from the stored rows; a
stolen worker password can then only do that worker's job. Not included:
the alert engine (its own ticket), the relay logins. **Complete** (owner,
2026-12-20); `0031` is approved for deployment.

**Task 31** (narrow the alert engine login, ADR-0021): the alert engine's
login, the last worker login on `app.tenant_id`, loses every table
privilege and calls one `SECURITY DEFINER` function per evaluation step
(migration `0032`), including its own audit function; each takes the tenant
from the stored rule or alert. The engine's decision logic, transaction and
crash points are unchanged. Not included: the relay login, signed tenant
proofs in events, `fddp_app` (test only). **Complete** (owner,
2026-12-20); `0032` is approved for deployment.

**Task 32** (Reprocess jobs screen, ADR-0022): the dashboard gets a second
view, Reprocess jobs, to start a reprocess job against one of the version's
ready baselines, watch its progress, cancel it and open its results in the
drift view; a new read-only `listBaselines` operation (contract, baseline
service, gateway) feeds the baseline dropdown. No migration. Not included:
live and job results side by side, a real-browser test. **Complete**
(owner, 2026-12-21).

**Task 33** (Alerts inbox, ADR-0023): the alert-rule service serves
`listAlerts` (each alert with its rule's context and the engine's evidence,
newest first, paged) and `updateAlert` (acknowledge, resolve; audited);
migration `0033` lets its login read alerts and change only `status` and
`resolved_at`; the gateway routes both; the dashboard gets a third view,
Alerts. A new end-to-end step proves the loop from a breach to an alert, a
notification and a person acting on it. Not included: reopening, a
notification on resolve. **Complete** (owner, 2026-12-21); `0033` is
approved for deployment.

**Task 34** (Accounts and sign-up, ADR-0024): people sign up through
Keycloak (now also in the local dev stack, with a themed sign-in and
sign-up page and e-mail verification) and get their own workspace as its
owner; owners invite teammates by e-mail address, change their roles and
remove them through the Tenant & RBAC service, which keeps the `users`
table and copies tenant and role into Keycloak; the gateway asks it at
every sign-in. Migration `0034` adds its login and the sign-in function.
Not included: a list of users or Team screen, invite e-mails, switching
between workspaces. **Complete** (owner, 2026-12-22); `0034` is approved
for deployment.

**Task 35** (Workspace settings and API keys, ADR-0025): the Tenant & RBAC
service serves the workspace's settings (name, retention policy; owner
only) and API keys for model services (owners and admins create, rotate
and revoke them; a key is shown once and stored as a hash). A rotation
keeps the old key working for 24 hours (owner decision K1), which the auth
middleware now honours. Migration `0035` gives the service exactly these
rights. Not included: listing keys, key names or expiry reminders, a
dashboard screen. **Complete** (owner, 2026-12-22); `0035` is approved for
deployment.

**Task 36** (Audit log API and export, ADR-0026): the audit service now
serves the audit trail it has always recorded: the workspace owner lists
and filters it, and requests an export (by default the last 12 months)
that a background worker writes as a JSON Lines file; the owner checks its
status and downloads it, for 7 days. Migration `0036` adds a read-only
login for the API and a definer-functions-only login for the worker.
Usage metering is split into Task 37. Not included: a dashboard screen,
other formats. **Complete** (owner, 2026-12-23); `0036` is approved for
deployment.

**Task 37** (Usage metering, ADR-0027): the billing service counts each
workspace's predictions for the current month from the event stream, each
event once even across crashes and redeliveries, measures the space its raw
data uses once a day, and serves both at `GET /v1/usage` (owner, admin,
billing admin). Migration `0037` adds a read-only login for the API and a
definer-functions-only login for the meter. Not included: invoices, prices,
quotas, past months, a dashboard screen. **Complete** (owner, 2026-12-23);
`0037` is approved for deployment.

**Task 38** (Batch upload, ADR-0028): model services can send a whole CSV
or Parquet file of predictions: they get a temporary upload link to the
platform's own storage (owner decision B1), register the file and read the
result. A background worker checks every row with the rules of single
predictions, sends the good ones into the same stream and counts the bad
ones; after a crash it carries on where it stopped (at most one block of
rows is sent twice). Migration `0038` adds the jobs table and a
definer-functions-only login for the worker. Not included: labels in bulk,
own timestamps, a dashboard screen, customers' own buckets. **Complete**
(owner, 2026-12-23); `0038` is approved for deployment.

**Task 39A** (Alert escalation, ADR-0029): an alert rule may say when its
alert becomes critical, by value or by breaches in a row (owner decision G2).
The alert then escalates once, with one notification at once, even when it
was acknowledged. E-mails about accuracy name the label and the day.
Migration `0039`. Not included: a dashboard screen to edit rules, different
channels per severity. **Complete** (owner, 2026-12-23); `0039` is approved
for deployment.

**Task 39B** (Rolling baselines and regression metrics, ADR-0030): a baseline
may be the last 7 to 90 complete days instead of a fixed snapshot; it moves
forward after every nightly batch, and the old statistics stay in use until
the new ones are stored. Models that predict a number get a mean absolute
error, a root mean squared error and a bias every day, with change points and
alerts. Migrations `0040` and `timeseries/0009`. Not included: both
comparisons at once, leaving out unusual days, a dashboard form. **Complete**
(owner, 2026-12-24); `0040` and `timeseries/0009` are approved for deployment.

**Task 39C** (Drift results export, ADR-0031): `POST /v1/export/drift` starts
a CSV file of one model version's stored results, daily or hourly, for up to
366 days: drift scores and, for daily files, accuracy and regression metrics.
A worker writes it in the background; it is downloaded through the gateway
and deleted after 7 days. Migrations `0041` and `timeseries/0010`. Not
included: raw predictions (the rest of FR-14), scheduled exports, a dashboard
button. **Complete** (owner, 2026-12-24); `0041` and `timeseries/0010` are
approved for deployment.

**Task 39D** (Accuracy charts, ADR-0032): the dashboard has an Accuracy view,
one plainly named chart per metric computed from the true outcomes, up to 90
days back, and a "Download results" part for the CSV files of Task 39C. For
this, daily results can be asked for up to 90 days back; finer results stay at
7 days. No migration. Not included: comparing versions, alert limits on the
charts. **Complete** (owner, 2026-12-24).

**Task 39E** (Models page, ADR-0033): a signed-in owner, admin or ML engineer
adds a model and a version on the dashboard, uploads a file of normal data and
then files of new data to compare with it; every view picks the model by name.
The platform never runs the model: it only receives its inputs and answers.
The signed-out page has separate "Sign in" and "Create account" buttons. No
migration. Not included: editing or deleting models, a page for alert limits.
**Complete** (owner, 2026-12-24).

**Task 41** (Local demo, ADR-0034): one command starts the whole platform on one
computer with a sample workspace ("Try it" above). For this every service,
worker and the dashboard has a `Dockerfile`. By default sign-in, Models, Drift
and Alerts work; `--profile full` adds the nightly batch, reprocess jobs, the
audit log and usage. No change to the product's behaviour, database or API. Not
included: hosting, ready-made images. **Complete** (owner, 2026-12-25).

**Task 43** (Model repair, ADR-0035): when a model's data has changed, FDDP can
build a replacement. From the stored predictions whose true outcome is known, a
worker trains a new model for any kind FDDP can score (yes or no, one of several
groups, a number), tests it, a quick fix and the current model on the same newest
rows, and says which is better, or that none is. A person approves; the new
version is added and the model file (ONNX) can be downloaded. FDDP never sees or
changes the customer's own model. Training on stored data is off until an owner
or admin allows it. Migration `0042`. Not included: automatic repairs, running
the model, photos or free text. **Complete** (owner, 2026-12-25); `0042` is
approved for deployment (approval only; see the db-schema README).

**Task 44** (Alert limits and e-mail addresses, ADR-0036): the Alerts page sets the
value at which an alert is raised, for an input's drift or a model's accuracy, and
the addresses alerts are sent to. An address is used once the code sent to it is
entered. The notification service gains one operation, the list of its channels.
No migration. Not included: Slack and other channels on the page, a second value
for critical alerts, suggested limits. **Complete** (owner, 2026-12-25).

**Task 45** (Settings page, ADR-0037): the owner or an admin creates, replaces and
revokes the API keys with which a company's systems send data, and the owner invites
people, changes their roles and removes them. The RBAC service gains two operations,
the list of keys and the list of people. No migration. Not included: names for keys,
invitation e-mails, switching workspaces. **Complete** (owner, 2026-12-25).

**Task 46** (Python library, ADR-0038): with a few lines beside its model, a company
sends predictions and, later, their correct answers; also in the background, from
async code, or as a file. It tries again when the site is busy, says in plain words
what is wrong with the data, and needs no other package (`sdks/python-sdk`). The
Settings page shows an example. No service or database changes. Not included: PyPI,
reading results, Node and Go libraries. **Complete** (owner, 2026-12-25).

**Task 40** (cleanup, ADR-0039): whoever runs the platform checks, suspends and
resumes a workspace with a command on the server
(`rbac-service workspace check|suspend|resume`); every change is in the activity
log. The two unbuilt web operations for this left the contract, so that no
sign-in can reach every workspace. Notes that called finished work missing are
corrected. No migration. **Complete** (owner, 2026-12-25).

**Task 42** (Health page and load tests, ADR-0040): whoever runs the platform sees on
one page of the site whether it is working: warnings, two graphs and the background
programs. Every warning is also e-mailed, once when it begins and once when it is
solved. Nobody else can open the page. A new program, `workers/platform-health`, asks
the queue and the database; no other service changes. Migration `0043`. A load test
(`tools/load-test`) measures how much traffic the platform takes and checks that no
accepted prediction is lost when a program or the queue stops. Not included: following
one request through every program, central log search, adding servers by itself.
**Complete** (owner, 2026-12-25).

What exists:

- **Foundations:** CI workflows (`.github/workflows/`), the local dev stack
  (`tools/local-dev-stack`), schema contracts (`packages/schema-contracts`),
  the PostgreSQL schema with Row-Level Security and its migrations
  (`packages/db-schema`), the tenant model, the RBAC policy
  (`packages/rbac-policy`) and authentication — OIDC and API keys
  (`packages/auth-middleware`).
- **Services:** the API gateway, model registry, ingestion, baseline, query,
  alert rules, audit, notification, accounts (`apps/rbac-service`) and usage
  (`apps/billing-service`), and the web dashboard (`apps/web-dashboard`).
- **Workers:** archival (with retention), stream drift computation,
  baseline statistics, the nightly batch with reprocessing and model repair,
  alert engine, notification dispatch and the health check (`workers/*`), on the
  Python drift engine (`packages/drift-engine`).
- **Library:** the Python client library (`sdks/python-sdk`).

Start the local infrastructure (PostgreSQL, TimescaleDB, Kafka, Redis,
MinIO) with `make dev-up`; `make dev-status` shows its health and
`make dev-down` stops it (volumes are kept). `make demo-up` starts the demo
instead. Each component's `README.md`
says how to run and test it.

The CI workflows (`.github/workflows/`) are described in
[`infra/ci-cd/README.md`](infra/ci-cd/README.md).

## Repository Layout

The top level and `apps/` mirror EDD §25 exactly. Below the top level, eight
folders were added beyond §25, each recorded where it was decided:

| Folder | Recorded in |
|---|---|
| `workers/archival-worker` | [ADR-0002](docs/architecture/ADR-0002-archival-worker.md) (Task 13) |
| `workers/alert-engine` | [ADR-0008](docs/architecture/ADR-0008-alert-engine.md) (Task 19) |
| `workers/baseline-stats-worker` | [ADR-0010](docs/architecture/ADR-0010-baseline-stats-worker.md) (r8) |
| `workers/platform-health` | [ADR-0040](docs/architecture/ADR-0040-health-page.md) (Task 42) |
| `tools/load-test` | [ADR-0040](docs/architecture/ADR-0040-health-page.md) (Task 42) |
| `packages/audit` | [ADR-0006](docs/architecture/ADR-0006-platform-audit-capability.md) (Platform Audit Capability) |
| `packages/notification-delivery` | [ADR-0009](docs/architecture/ADR-0009-notification-service.md) (Task 20); Slack and PagerDuty clients: [ADR-0011](docs/architecture/ADR-0011-slack-pagerduty-channels.md) (Task 21) |
| `packages/db-schema` | no ADR; the implementation decision in its [README](packages/db-schema/README.md#why-this-location-implementation-decision) (Task 5) |

```text
fddp-platform/
├── apps/              # Independently deployable services (Go, per EDD §26)
├── workers/           # Async stream/batch/backfill/notification workers
├── packages/          # Shared internal libraries (drift-engine is Python; rest are Go)
├── sdks/               # Public client SDKs (Python, Node, Go)
├── infra/              # Terraform, Kubernetes manifests, CI/CD config
├── docs/                # This EDD, ADRs, and future runbooks
└── tools/               # Schema codegen, the local dev stack (docker-compose, Tasks 3 and 41) and the load test
```

Every subdirectory contains its own `README.md` explaining its specific
purpose and the EDD section that governs it — start there before adding
anything to a given directory.

## Technology Stack (per EDD §26 — authoritative, not to be altered without an approved ADR)

- **Go** — core services (`apps/*`, most of `workers/*`)
- **Python** — the drift-computation library (`packages/drift-engine`),
  isolated behind a service boundary per §26
- **Apache Kafka** — event backbone (§17)
- **PostgreSQL** — OLTP metadata/config store (§15)
- **A columnar TSDB** (TimescaleDB for local/early dev, per the ADR) — drift metric time series (§15)
- **S3-compatible object storage** — raw prediction archives (§15)
- **Redis** — cache, rate limiting, BullMQ-equivalent job coordination is
  **not** used here; Redis's role per the EDD is cache/rate-limit/dedup
  only (§15, §17, §22)

See `docs/architecture/ADR-0001-stack-authority.md` for the full record of
why this stack was confirmed and what was explicitly ruled out.

## What Is Explicitly NOT Here Yet

Parts of the design (EDD) that are not built:

- Deployment (`infra/kubernetes`, `infra/terraform`): the platform runs on
  one computer, with the demo or the development stack
- Tracing one request through every program, request metrics of every service and
  central log search (`packages/observability-sdk`)
- Invoices (`GET /v1/invoices` answers 501)
- Before and after histograms of a feature (the distribution endpoint
  answers 501), and the KL and Wasserstein drift scores
- Client libraries for Node and Go (`sdks/node-sdk`, `sdks/go-sdk`)
- A central `authorize` call (EDD §23): each service and the gateway decide
  from the same embedded policy instead
- `packages/common-types` and `tools/schema-codegen`

The directories named here hold a `README.md` only.

## A Note on the Prior Node.js Prototype

An earlier, separate implementation attempt used Node.js/Express/Prisma/
BullMQ for `apps/api`, built before this EDD was finalized as the
authoritative architecture. Per the approved decision in
`docs/architecture/ADR-0001-stack-authority.md`, that prototype is **not**
part of this architecture and has no bearing on anything in this
repository. It is not present here and is referenced only for historical
context.
