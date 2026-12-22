# tools/local-dev-stack

**Status:** Implemented (Phase 0, Task 3).

**Purpose (EDD §25):** docker-compose definitions for local development —
Postgres, Redis, Kafka, a TSDB, and MinIO (S3-compatible object storage
for local dev), per the root README's stack section.

This directory provisions **infrastructure only**. It does not create
application schemas, Kafka topics, buckets, tenants, or RBAC data —
those belong to later tasks:

- Schema contracts — Task 4
- PostgreSQL schema / migrations / Row-Level Security — Task 5
- Tenant model — Task 6
- RBAC model — Task 7
- Authentication — Task 8+

No application/service code and no Go/Python/Node dependency manifests
are introduced by this directory.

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
