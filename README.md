# Feature Drift Detection Platform

A multi-tenant platform that watches machine-learning models in production
and tells you when their inputs or their accuracy start to drift: it ingests
predictions and delayed ground-truth labels, measures data drift and concept
drift continuously and nightly, raises alerts, notifies people, and lets them
acknowledge and resolve those alerts in a web dashboard. When a model has gone
bad, it can train a new one and test it against the current one, for a person to
approve.

**Status:** Tasks 0–46 are complete and verified. Every run of the
verification pipeline starts the real stack (PostgreSQL, TimescaleDB, Kafka,
Redis, MinIO, Temporal, Keycloak, Envoy) and checks **700 requirements; the
latest run passed with 0 failures** — see [How it is tested](#how-it-is-tested).
It has not been deployed to a production environment.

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

## What it does

- **Add a model in the dashboard:** name it, list its inputs and outputs, upload
  a file of normal data, then files of new data to compare with it. The model
  itself runs in your own system; the platform only receives its inputs and
  answers.
- **Ingest** prediction events and delayed ground-truth labels through an API
  (machine API keys), with per-tenant rate limits.
- **Connect a model from Python** with a few lines of code: the library
  ([`sdks/python-sdk`](sdks/python-sdk/README.md)) sends predictions, their correct
  answers and files, also in the background, and tries again when the platform is busy.
- **Upload files in bulk:** a whole CSV or Parquet file of predictions goes
  to object storage through a temporary link; a background worker checks every
  row, sends the good ones on, reports how many were rejected and why, and
  carries on where it stopped after a crash.
- **Detect data drift** per feature against a baseline — PSI and KS for
  numeric features, chi-squared and Jensen–Shannon divergence for categorical
  ones — in 5-minute streaming windows, and again exactly from the raw archive
  in a nightly batch (hourly and daily rollups).
- **Choose the baseline:** a fixed snapshot, or a rolling window of the last 7
  to 90 days that moves forward every night, for data that changes slowly.
- **Detect concept drift** once labels arrive: accuracy, F1, AUC, Brier and
  ECE for classifiers; mean absolute error, RMSE and bias for models that
  predict a number; with CUSUM change statistics, per day.
- **Repair a model:** from the stored inputs and the true outcomes, a worker
  trains a new model (for a yes or no, groups, or a number), tests it and the
  current one on the same newest rows, and says which is better, or that none
  is. A person approves it and downloads the file (ONNX). The platform never
  runs or changes the customer's own model, and training on stored data is off
  until an owner or admin allows it.
- **Reprocess history** against a new baseline as a durable background job,
  with results kept apart from the live series.
- **Download the results:** up to a year of drift scores and accuracy metrics
  of a model version as a CSV file, written by a background worker, never cut
  short, and deleted after 7 days.
- **Alert** on rules over drift and concept metrics, with suppression and
  reminders, and **notify** by email, signed webhook, Slack or PagerDuty.
- **Escalate:** each rule can say when its warning becomes critical — at a
  worse value, or after a number of breaches in a row. People are told at
  once, and only once, even if the warning was already acknowledged.
- **Act** in the dashboard: drift charts, daily accuracy charts for up to 90
  days, results as a CSV download, reprocessing jobs, an alerts inbox to
  acknowledge and resolve alerts, the limits that raise them and the e-mail
  addresses that receive them, and a Settings page for the API keys and the team.
- **Sign up and manage a team:** people create an account through Keycloak and
  get their own workspace; owners invite teammates by e-mail, change their roles and
  remove them. Passwords stay in Keycloak; the platform keeps who belongs to
  which workspace with which role.
- **Manage API keys and settings:** owners and admins create, rotate and
  revoke the keys model services use (shown once, stored as a hash; a
  rotated key keeps working for 24 hours so nothing breaks mid-deploy);
  owners set the workspace name and how long raw data is kept.
- **Suspend a workspace,** for example after misuse: whoever runs the platform does it
  with a command on the server. Its people and API keys are refused within about 30
  seconds, its data is kept, and it can be resumed.
- **Watch the platform itself:** a Health page, only for whoever runs the platform, shows
  whether every background program runs and whether results are on time. Every warning is
  also e-mailed, once when it begins and once when it is solved.
- **Audit** every change, from users and from the alert engine; owners filter
  the audit log through the API and export it (by default the last 12 months)
  as a file for a compliance review.
- **Measure usage:** each workspace sees how many predictions it sent this
  month and how much storage its raw data uses. Predictions are counted from
  the event stream, each one once, even if the counter crashes.

## Architecture

```mermaid
flowchart LR
  subgraph Clients
    SDK[Model services<br/>API key]
    UI[Web dashboard<br/>browser sign-in]
  end
  subgraph Gateway[API Gateway]
    ENVOY[Envoy]
    AUTH[Auth service<br/>OIDC · API keys · RBAC<br/>rate limits · tenant assertions]
  end
  KC[(Keycloak<br/>OIDC)]
  subgraph Services
    ING[Ingestion<br/>+ batch upload worker]
    REG[Model registry<br/>+ reprocess jobs]
    BAS[Baseline]
    QRY[Query<br/>+ results export worker]
    ARS[Alert rules<br/>+ alerts inbox]
    NOTIF[Notification]
    RBAC[Accounts<br/>users · roles · sign-up<br/>API keys · settings]
  end
  K{{Kafka}}
  subgraph Workers
    ARC[Archival]
    STR[Stream<br/>drift engine]
    BAT[Batch · backfill<br/>Temporal]
    REP[Repair<br/>trains and tests<br/>a new model]
    STA[Baseline stats]
    ENG[Alert engine]
    DSP[Dispatch]
    AUD[Audit service<br/>relay · sink · log API<br/>exports]
    USE[Billing service<br/>usage meter · usage API]
    HLT[Platform health<br/>Health page · warnings]
  end
  PG[(PostgreSQL<br/>row-level security)]
  TS[(TimescaleDB<br/>drift metrics)]
  S3[(MinIO / S3<br/>raw archive)]
  EXT[Email · Webhook<br/>Slack · PagerDuty]

  SDK --> ENVOY
  UI --> ENVOY
  ENVOY <--> AUTH
  AUTH -.-> KC
  ENVOY --> ING & REG & BAS & QRY & ARS & NOTIF & RBAC
  AUTH -. sign-in lookup .-> RBAC
  RBAC -. tenant and role .-> KC
  ING -->|predictions.raw<br/>ground_truth.raw| K
  SDK & UI -->|CSV · Parquet files<br/>temporary link| S3
  S3 -. uploaded files .-> ING
  K --> ARC --> S3
  K --> STR --> TS
  STR -->|drift.metrics.computed| K
  S3 --> BAT --> TS
  S3 --> STA --> PG
  S3 --> REP --> PG
  BAT -->|concept queue| PG
  K --> ENG
  PG --> ENG
  ENG -->|alerts.triggered| K
  K --> NOTIF -->|notifications.dispatch| K
  K --> DSP --> EXT
  K -->|audit.events| AUD --> PG
  AUD -->|events · exports| S3
  ENVOY --> AUD & USE
  K -->|predictions.raw| USE --> PG
  S3 -. daily size .-> USE
  K -. waiting work .-> HLT
  PG -. waiting jobs .-> HLT
  HLT -->|warnings| EXT
  AUTH -. Health page .-> HLT
  REG & BAS & ARS & NOTIF & QRY & RBAC --> PG
  QRY --> TS
  QRY -->|CSV exports| S3
```

The full design is in
[`docs/architecture/Feature_Drift_Detection_Platform_EDD.md`](docs/architecture/Feature_Drift_Detection_Platform_EDD.md),
and every significant decision is recorded as an ADR in
[`docs/architecture/`](docs/architecture/README.md) (ADR-0001 to ADR-0040).

## Engineering highlights

- **Tenant isolation in depth.** Every tenant table uses PostgreSQL row-level
  security. The gateway signs a short-lived tenant assertion per request that
  the database verifies, so a service cannot act for another tenant just by
  setting a session variable (ADR-0015).
- **Least privilege per component.** Each service and worker has its own
  database login with only the grants it needs; multi-tenant workers have no
  table access at all and call `SECURITY DEFINER` functions that take the
  tenant from stored rows (ADR-0012, ADR-0020, ADR-0021). Migrations refuse to
  run when a login is unsafe and check their own result.
- **Exactly-once effects on at-least-once messaging.** Transactional outboxes
  and relays, idempotent consumers, row locks shared between the alert engine
  and the API, and crash tests at every step of an alert evaluation.
- **Stream and batch agree.** The nightly batch recomputes the same metrics
  exactly from the raw archive; reprocessing jobs run as durable Temporal
  workflows.
- **Security of the edge.** Envoy plus an auth service: OIDC sessions with
  refresh-token rotation and CSRF rules for the browser, scoped API keys for
  machines, RBAC, per-tenant rate limits, a strict CSP for the dashboard.
- **Auditability.** An audit outbox written in the same transaction as each
  change, relayed to an append-only audit store, with field allowlists so no
  secret can be logged.

## Tech stack

| Area | Technology |
|---|---|
| Services and most workers | Go |
| Drift and batch computation | Python (NumPy, SciPy, PyArrow), Temporal |
| Model repair | Python (scikit-learn, ONNX) |
| Dashboard | React 19, TypeScript, Vite, generated OpenAPI client |
| Messaging | Kafka (Protobuf events) |
| Storage | PostgreSQL, TimescaleDB, MinIO / S3 (Parquet), Redis |
| Edge and identity | Envoy, OIDC (Keycloak) |
| Contracts | OpenAPI 3.0, Protobuf |
| Verification | GitHub Actions, Docker Compose, Go/pytest/Vitest suites, end-to-end shell harness |

## Repository layout

| Path | Contents |
|---|---|
| `apps/` | API gateway (auth service and Envoy config), ingestion, model registry, baseline, query, alert-rule, notification, audit, billing (usage metering) and accounts (RBAC) services; the web dashboard |
| `workers/` | archival, stream, batch (also the backfill pool and model repair), baseline-stats, alert engine, notification dispatch, platform health |
| `packages/` | database migrations (`db-schema`), API and event contracts (`schema-contracts`), the drift engine, audit, auth middleware, RBAC policy, notification delivery |
| `sdks/python-sdk/` | the Python library a customer installs next to their model |
| `docs/architecture/` | the design document (EDD) and ADRs |
| `tools/local-dev-stack/` | the one-command demo; Docker Compose for the local infrastructure; local Keycloak with sign-up |
| `tools/load-test/` | the load test and its measured results |
| `DEVELOPMENT_STATUS.md` | the task-by-task build log |

`packages/common-types`, `packages/observability-sdk`, `sdks/node-sdk`, `sdks/go-sdk` and
`tools/schema-codegen` are placeholders for later phases (a README only).

## How it is tested

Each component has its own unit and integration tests (Go, pytest, Vitest);
integration tests run against real databases. On top of that, a separate
verification pipeline,
[`fddp-task20-verify`](https://github.com/Pranshu-Gupta-12/fddp-task20-verify)
([runs](https://github.com/Pranshu-Gupta-12/fddp-task20-verify/actions)),
builds this code, starts the real infrastructure and evaluates a checklist of
**700 requirements** across Tasks 0–46, including end-to-end scenarios such as:

- a breach raises an alert, the webhook is notified, a user acknowledges and
  resolves it through the gateway, and the next breach opens a new alert;
- a warning becomes critical by value and by days in a row; the alert engine
  is killed right after, and still exactly one message goes out for each;
- a rolling baseline that holds exactly its days and moves the next night,
  with the worker killed while it stores the new window, and a regression
  model's error metrics checked against a separate computation;
- a results export compared with the database line by line, with the worker
  killed while it reads: no partial file, and the next attempt writes it whole;
- 90 days of accuracy read with a browser session through the real gateway,
  and a results file prepared, followed and downloaded;
- two tenants' data, alerts and notifications never cross;
- the narrowed database logins are refused everything outside their job;
- reprocessing jobs, the nightly batch and concept-drift alerting on real
  Kafka, MinIO, TimescaleDB and Temporal;
- browser sign-in through a real Keycloak, including CSRF and session refusals;
- sign-up through Keycloak's own forms, a new workspace, an invite, a role
  change reaching the session, and removal ending it;
- an API key created through the gateway, used to send predictions, rotated
  (both keys work until the window ends, then only the new one) and revoked;
- changes made through the gateway reaching the audit log through real Kafka,
  then exported by a background worker and downloaded, for the owner only;
- the usage meter killed mid-run and every event delivered again, with the
  counts still exact and the measured storage equal to the real file sizes;
- a model added by a signed-in person, a file sent to the object store from the
  page's address, and a baseline that holds exactly its accepted rows; a viewer
  and another workspace refused;
- the one-command demo started on a clean machine: sign-in, sign-up with its
  confirmation e-mail, a drift chart, an alert and its e-mail, and nothing lost
  or written twice when it is stopped and started again;
- models of all three kinds repaired in the demo through the real gateway, one
  of them approved, downloaded and run on its own;
- a limit set and an e-mail address confirmed in the demo: the limit raises an
  alert, and every confirmed address receives its e-mail;
- in the demo, as on the Settings page: a new API key sends data, still works after
  it is replaced, and stops about 5 minutes after it is revoked; an invited person
  joins, gets another role and is removed;
- the Python library installed as a customer does: it sends predictions through the
  real gateway, waits at the speed limit without holding up the program, and
  uploads a file;
- in the demo: a suspended workspace's person and API key are refused, other workspaces
  keep working, and after resuming both get in again;
- in the demo: the operator's Health page shows a stopped program and e-mails the warning,
  and its return; another person cannot open the page;
- under load: one busy company does not slow down another, and with the drift worker or
  Kafka stopped, no accepted prediction is lost and every one is counted;
- a 200,000-row file uploaded and the worker killed in the middle of it: every
  row arrives, with at most one small block sent twice.

## Running locally

To see the platform at work, use the demo above ([Try it](#try-it)). To develop it:

Prerequisites: Docker, Go 1.22 or later, Python 3.12, Node 22, `make` and `bash`
(on Windows, use WSL2).

```bash
make dev-up                                   # PostgreSQL, TimescaleDB, Kafka, Redis, MinIO
bash packages/db-schema/migrate.sh            # relational schema
cd apps/web-dashboard && npm ci && npm test   # for example: the dashboard's tests
make dev-keycloak-up                          # optional: sign-in and sign-up (Keycloak, Mailpit)
```

Each service and worker has a README with its configuration and how to run
and test it (for example [`apps/alert-rule-service`](apps/alert-rule-service/README.md)).
The full end-to-end environment is what the verification pipeline builds.

## Status and limits

- Verified in CI on real infrastructure; not deployed to production.
- Load-tested on one GitHub machine that ran everything: it accepted 3,000 predictions
  a second, 99 of 100 within 0.06 seconds, for 20 seconds. The numbers are in
  [`tools/load-test/README.md`](tools/load-test/README.md#results); larger set-ups are
  not measured.
- The dashboard and downloaded files show Indian Standard Time; the platform
  counts its days in UTC.
- Placeholders for later phases are listed above (Node and Go
  libraries, an observability SDK); invoices and payments are not built.
- Migrations carry a "NOT APPROVED FOR DEPLOYMENT" header from development;
  their approval state is recorded in
  [`packages/db-schema/README.md`](packages/db-schema/README.md).

## License

[MIT](LICENSE)
