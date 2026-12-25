# tools/local-dev-stack

**Status:** Implemented (Phase 0, Task 3; sign-in, Task 34; the demo, Task 41).

To see the whole platform working, start [the demo](#the-demo-task-41). The rest
of this page is about the development stack.

**Purpose (EDD §25):** docker-compose definitions for local development —
Postgres, Redis, Kafka, a TSDB, and MinIO (S3-compatible object storage
for local dev), per the root README's stack section.

`docker-compose.yml` provisions **infrastructure only**. It does not create
application schemas, Kafka topics, buckets, tenants, or RBAC data. Those are
elsewhere:

- Schema contracts and topics — [`packages/schema-contracts`](../../packages/schema-contracts/README.md)
- Database schema, migrations and Row-Level Security — [`packages/db-schema`](../../packages/db-schema/README.md)
- Roles and permissions — [`packages/rbac-policy`](../../packages/rbac-policy/README.md)
- Authentication — [`packages/auth-middleware`](../../packages/auth-middleware/README.md)

Apart from the demo's own helpers (`demo/`), no application/service code and
no Go/Python/Node dependency manifests are introduced by this directory.

## The demo (Task 41)

One command, from the repository root, with Docker only (Compose 2.20 or later;
ADR-0034):

```bash
docker compose -f tools/local-dev-stack/docker-compose.demo.yml up
```

It builds every part, sets up the databases and sign-in, writes sample data and
prints "The demo is ready" with the address and the user to sign in with.
`make demo-up` is the same.

| Address | What |
|---|---|
| <http://localhost:8000> | the site |
| <http://keycloak.localhost:8180> | sign-in and sign-up (the site leads there) |
| <http://localhost:9000> | uploads and downloads (the site uses it) |
| <http://localhost:8025> | the e-mails the platform sends |

All four are open to this computer only, and must be free: stop the development
stack first. Use Chrome or Edge; other browsers have not been tried.

| To | Command |
|---|---|
| stop it | Ctrl+C |
| start it again, data kept | the same command |
| remove its containers, data kept | `make demo-down`, or `docker compose -f tools/local-dev-stack/docker-compose.demo.yml --profile full down` |
| start from nothing | the same with `down -v`, which also deletes its data |
| free the disk space too | the same with `--profile operator` added and `down -v --rmi local`, which also deletes what it built |
| use a newer version of the code | the first command with `--build` at the end |
| turn everything on | `docker compose -f tools/local-dev-stack/docker-compose.demo.yml --profile full up` |

**What is real:** the services, the gateway, sign-in, permissions and
calculations. **What is not:** the sample model `sample-card-fraud`. Its normal
data, the earlier days and the predictions that keep arriving are invented. After
the normal data a new kind of fraud begins that the model does not know: travel
and electronics paid for without the card. Its inputs still look normal, so
nothing warns. Six hours before the first start larger amounts and other shops
begin to appear; this raises the alert. The earlier days, an hour of each of seven
and then a full one, are written straight into the queue, so that the first chart
is not empty; everything after them goes through the gateway with an API key.

**Repair (Task 43):** press Repair beside the alert, allow training and start: the
earlier days teach a new model the new kind of fraud. Three more invented models
can be repaired, one of each kind: `sample-late-payment` (yes or no),
`sample-support-topic` (one of several groups) and `sample-house-price` (a number).
Each has ten days of answers whose pattern changed after the first day, on purpose
and strongly. A repair takes seconds to a minute.

**Limits and addresses (Task 44):** below the alerts, set a limit for any input and
add an e-mail address; its code and its alerts arrive at <http://localhost:8025>.

**Keys and team (Task 45):** on Settings, create an API key and send data with one of
the examples shown (Python, Task 46, or curl), or invite an address. To join, sign
out, choose Create account and register with that address; the confirmation e-mail
arrives at the same mailbox.

**Health (Task 42):** the demo user is also the platform's operator, so the menu has
**Health**. To see a warning and its e-mail, stop a program in a second terminal; the
warning appears after two minutes and is solved when you start it again:

```bash
docker compose -f tools/local-dev-stack/docker-compose.demo.yml stop stream-worker
docker compose -f tools/local-dev-stack/docker-compose.demo.yml start stream-worker
```

**Workspaces (Task 40):** whoever runs the platform checks, suspends and resumes a
workspace here, in a second terminal while the demo runs. Without `suspend`,
`resume` or an ID it lists every workspace:

```bash
docker compose -f tools/local-dev-stack/docker-compose.demo.yml run --rm workspace
docker compose -f tools/local-dev-stack/docker-compose.demo.yml run --rm workspace suspend <workspace ID>
docker compose -f tools/local-dev-stack/docker-compose.demo.yml run --rm workspace resume <workspace ID>
```

The predictions of this month are counted with `--profile full` only.

**Default or everything:** by default the Accuracy and Reprocess jobs pages open
but have no results. `--profile full` adds Temporal, the nightly batch (run once
at the start for the last two days), reprocess jobs, the audit log and usage,
and needs more memory. Labels sent later through `POST /v1/ground-truth` are
accepted but not used: the demo does not archive them.

**Not for production:** the passwords are in the compose file and nothing is
encrypted on the way. The signing keys and the sample API key are random, made
at the first start and kept in a Docker volume. The demo sends e-mail only, and
only to its own mailbox; Slack and PagerDuty are refused.

If a part does not start, `docker compose -f
tools/local-dev-stack/docker-compose.demo.yml logs <part>` shows why; `up` itself
shows the set-up and the sample data only.

## Services provided

| Service | Image | Role (EDD §15/§17) |
|---|---|---|
| PostgreSQL | `postgres:16-alpine` | OLTP / metadata / RBAC store |
| TimescaleDB | `timescale/timescaledb:2.15.2-pg16` | Drift metric time-series store |
| Kafka | `apache/kafka:3.7.0` (single-node KRaft, no ZooKeeper) | Event backbone |
| Redis | `redis:7-alpine` | Cache / rate-limit / dedup **only** — not a job queue (per ADR-0001) |
| MinIO | `fddp-local/minio:RELEASE.2024-07-16T23-46-41Z`, built locally (see below) | S3-compatible object storage (raw prediction archives) |

**MinIO is built from source.** The published `minio/minio` images and
MinIO's release binaries are no longer distributed (the open-source MinIO
projects are archived). `minio/Dockerfile` builds the same release
(`RELEASE.2024-07-16T23-46-41Z`, commit `3535197f`) from
`github.com/minio/minio`, the way upstream `make build` does. The first
`make dev-up` builds it, which takes a few minutes and needs network access.
Compose never looks for it in a registry (`pull_policy: never`): the name
`fddp-local` is not ours there.
It is for local and test use only: it receives no security updates.

## Prerequisites

- Docker Engine with the Compose plugin (`docker compose version` should
  work — Compose V2 syntax is used).
- No other local process bound to the ports listed below (or override
  them via `.env`, see below).

## Configuration

Copy the example env file and adjust if needed (defaults work as-is):

```bash
cp tools/local-dev-stack/.env.example tools/local-dev-stack/.env
```

All credentials in `.env.example` are **local-development defaults
only** — never reuse them outside a local machine. `.env` is gitignored;
`.env.example` is the tracked template.

## Starting the stack

From the repository root:

```bash
make dev-up
```

Equivalent direct command:

```bash
docker compose -f tools/local-dev-stack/docker-compose.yml --env-file tools/local-dev-stack/.env up -d
```

(If you haven't created `tools/local-dev-stack/.env`, Compose falls back
to the defaults baked into `docker-compose.yml`, which match
`.env.example`.)

## Stopping the stack

```bash
make dev-down
```

This stops and removes the containers but **preserves** named volumes
(data persists across restarts). To also wipe all local data:

```bash
docker compose -f tools/local-dev-stack/docker-compose.yml down -v
```

## Sign-in and sign-up (Task 34)

Keycloak (the version the CI suites pin) and Mailpit run from their own
compose file, `keycloak/docker-compose.keycloak.yml`, so the five services
above are unchanged
([ADR-0024](../../docs/architecture/ADR-0024-accounts-and-sign-up.md)):

```bash
make dev-keycloak-up     # Keycloak on :8180, Mailpit on :8025, then sets up the realm
make dev-keycloak-down   # stop (Keycloak's data volume is kept)
```

`dev-keycloak-up` runs `keycloak/setup_realm.py` (the same script the
`accounts-e2e` CI step runs; it leaves an existing realm alone): realm
`fddp` with sign-up on (the e-mail address is the username), e-mail
verification on (the e-mails arrive in Mailpit, <http://localhost:8025>),
the login theme `keycloak/themes/fddp` (the dashboard's look), the
gateway's client `fddp-dashboard` (redirect
`$(DASHBOARD_ORIGIN)/auth/callback`, default `http://localhost:5173`) and
the RBAC service's client `fddp-accounts` (it may only view and manage
users; it gets the built-in client scope `kc-admin-api`, which Keycloak
26.8.2's Admin REST API requires, also on an existing realm). Its secrets are the `*_local_only` placeholders
`fddp_dashboard_local_only` and `fddp_accounts_local_only`; the Keycloak
admin is `admin` / `KEYCLOAK_ADMIN_PASSWORD` (default
`fddp_keycloak_admin_local_only`). For local use only.

## Status / logs

```bash
make dev-status   # container + health status
make dev-logs     # follow logs from all services
```

## Ports (defaults)

| Service | Host port | Notes |
|---|---|---|
| PostgreSQL | `5432` | `POSTGRES_PORT` |
| TimescaleDB | `5433` | `TIMESCALE_PORT` — offset from 5432 to avoid colliding with the plain Postgres container |
| Kafka | `9092` | `KAFKA_PORT` — plaintext, local only. Host clients use `localhost:9092` (the `PLAINTEXT_HOST` listener, container port 29092); containers on the compose network use `kafka:9092` |
| Redis | `6379` | `REDIS_PORT` |
| MinIO API | `9000` | `MINIO_API_PORT` |
| MinIO Console | `9001` | `MINIO_CONSOLE_PORT` — web UI at `http://localhost:9001` |

## Local credentials (defaults — see `.env.example`)

| Service | User | Password |
|---|---|---|
| PostgreSQL | `fddp_dev` | `fddp_dev_local_only` |
| TimescaleDB | `fddp_dev` | `fddp_dev_local_only` |
| Redis | (AUTH only) | `fddp_dev_local_only` |
| MinIO | `fddp_dev` | `fddp_dev_local_only` |

## Verifying the services are healthy

Every service defines a Docker Compose `healthcheck`. Check aggregate
status with:

```bash
make dev-status
```

or:

```bash
docker compose -f tools/local-dev-stack/docker-compose.yml ps
```

All five services should report `healthy` once fully started (allow
up to ~30–40 seconds on first boot, mainly for Kafka). Manual
per-service checks:

```bash
# PostgreSQL
docker exec fddp-postgres pg_isready -U fddp_dev -d fddp

# TimescaleDB
docker exec fddp-timescaledb pg_isready -U fddp_dev -d fddp_metrics

# Kafka
docker exec fddp-kafka /opt/kafka/bin/kafka-broker-api-versions.sh --bootstrap-server localhost:9092

# Redis
docker exec fddp-redis redis-cli -a fddp_dev_local_only ping

# MinIO
curl -f http://localhost:9000/minio/health/live
```
