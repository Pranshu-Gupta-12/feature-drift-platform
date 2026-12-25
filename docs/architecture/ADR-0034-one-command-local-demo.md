# ADR-0034: One-command local demo

**Status:** **Accepted** (owner, 2026-12-25, T41-01); Task 41 is **complete**
(owner, 2026-12-25, T41-17). Evidence: run #74 (650 rows, 0 FAIL). The
owner approved the build on 2026-12-24 ("Build light demo", L1); scope note
`FDDP_Next\LOCAL_DEMO_SCOPE.md`.
**Date:** 2026-12-24
**Scope:** `tools/local-dev-stack` (the demo's compose file, set-up and seeder)
and a `Dockerfile` for every service, worker and the dashboard. No service,
migration, topic, contract or product behaviour is added or changed.
**Related:** ADR-0003 (drift bridge), ADR-0010 (baseline statistics), ADR-0012
and ADR-0015 (logins and tenant assertions), ADR-0013 and ADR-0014 (gateway and
sign-in), ADR-0024 (accounts).

## Context

Seeing the platform work took a developer: the development stack holds only
databases, queue and storage, no component could be packaged, and the parts were
started by the acceptance harness's scripts. EDD §25 asks for a `Dockerfile` per
component and a complete local environment.

## Decision

**D1 — one file, one command:** `docker-compose.demo.yml`, on Windows, macOS and
Linux, with Docker only. The two development compose files stay as they were, but
for one line (D9).

**D2 — light by default (L1):** 23 parts run: sign-in, Models with uploads,
Drift, results download, Alerts and their e-mail. `--profile full` adds five:
Temporal, the nightly batch worker, the backfill worker, the audit service and
the billing service (usage), and runs the nightly batch once for the last two
days. Task 43 (ADR-0035) adds the repair worker to the default: 24 and 29 parts;
Task 42 (ADR-0040) adds the health check: 25 and 30.

**D3 — nothing is bypassed (L3):** the real gateway, sign-in, database logins and
tenant assertions. Every service gets its own login, as in ADR-0012. Only the
sample workspace is written as the database owner, like a test fixture: its
person is a pending invite that the first sign-in links (ADR-0024), its e-mail
channel is stored as verified.

**D4 — one address for sign-in (L4):** a token names its issuer, so browser and
services must use the same address: `http://keycloak.localhost:8180`. Browsers
take `*.localhost` for this computer; inside the demo's network it is an alias
of the Keycloak container.

**D5 — sample data (L5, L6):** all of it is invented and says so. In this order:
the normal data (one hour, nine days back) goes into the queue; when the archive
holds it, a static baseline is made from it and checked for the full number of
rows; then the earlier predictions go into the queue: an hour of each of seven
days, so that the model can be repaired (ADR-0035), and one full day. Only then does
the stream worker start for the first time, so it computes all their windows
itself. After that the seeder sends about 200 predictions every five
minutes through the gateway with its API key. For six hours before the first
start the amounts, the kinds of shop and the share of cards present change; the
account's age does not. After the normal data there is also a kind of fraud the
model does not know, which a repair can learn. One alert rule watches the amounts (PSI above 0.2).

**D6 — repeatable:** fixed identifiers and a record of finished steps (schema
`fddp_demo`, read by no service) let every start run the set-up again without
writing anything twice.

**D7 — keys and ports (L7):** session, assertion, account and channel keys and the
sample API key are random per installation, in a volume that only the parts that
need a key can read. Passwords are `*_local_only`, in
the compose file. Four ports are published, all on 127.0.0.1.

**D8 — e-mail (L8):** the delivery package allows unencrypted SMTP only with
`FDDP_ENVIRONMENT=test`. The demo sets it for the two programs that send e-mail,
the dispatch worker (alerts) and the notification service (channel
verification codes). In that mode Slack and PagerDuty are refused.

**D9 — images:** built from the repository, one `Dockerfile` per component, as an
unprivileged user. Go programs compile one at a time on a shared cache, so that
a small computer does not run out of memory. The built images get no name of their
own in the compose file: with one, Compose asks the public registry for it before it
builds, and a stranger could publish it there. The development stack's MinIO image
had the same risk; it keeps its name, which the acceptance tests look for, and is
now never pulled (`pull_policy: never`; owner, 2026-12-24). Base images are named by version;
Keycloak, Envoy, Mailpit and Temporal by digest, as elsewhere.

## Limits

- Not for production: written-down passwords, no encryption, one of everything.
- Tried with a Chromium browser only.
- Labels sent later (`POST /v1/ground-truth`) are not archived, so they do not
  change Accuracy; the sample carries its labels with its predictions.
- A set-up of Keycloak that is interrupted half-way is not repaired; `down -v`
  starts from nothing.
- The Go services' images are for this demo: how they are published and deployed
  is not decided here.

## Alternatives considered

- **A mock of the API with the dashboard:** starts at once, but shows nothing of
  the platform.
- **Sending the earlier day through the API:** every prediction gets its arrival
  time (ADR-0028 likewise), so the chart would start empty and the change would
  show only after several windows.
- **Ready-made images in a registry:** a faster first start, but a release process
  and public images to maintain; a separate decision if the first start is too
  slow.

## Verification

Checklist `Task_41_Local_demo.md`. Its `demo` job runs the same command on a clean
machine: sign-in, the sample model, the chart, the alert and its e-mail, a new
account, live predictions, stopping and starting again, everything on, removal,
and what it needs in memory, disk and time.
