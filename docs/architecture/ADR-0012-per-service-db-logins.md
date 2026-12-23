# ADR-0012: Per-service database logins and the drift-metrics write functions

**Status:** Accepted (owner, 2026-12-12, T22-01), after every automated
Task 22 check passed in run #17. Task 22 (database hardening H-1) is
complete (owner, 2026-12-12, T22-14). The owner decided the scope on
2026-12-12 (decisions H1–H5, `FDDP_Next\H1_DB_HARDENING_SCOPE.md`).
**Date:** 2026-12-12
**Scope:** OLTP migration `0024_per_service_roles.sql`, TimescaleDB migration
`timeseries/0004_metrics_write_function.sql`, the default database login of
nine services, the stream worker's metrics writer.
**Related:** ADR-0004 (Security limitations), ADR-0005 (tenant identity
hardening: candidate A chosen, implemented after the API Gateway).

> **Amended by [ADR-0031](ADR-0031-drift-results-export.md)
> (Task 39C):** `fddp_query` also
> reads and creates `drift_exports` and writes `audit_outbox`; two new
> logins, `fddp_drift_exporter` and `fddp_metrics_exporter`, may only call
> functions.

## Context

Until Task 22, nine services shared one OLTP login, `fddp_app`, with SELECT,
INSERT, UPDATE and DELETE on every base table (migration 0013) plus the later
outbox, evaluation and quarantine grants. Whoever held that password could
touch every table of every service. On TimescaleDB the stream worker's login,
`fddp_metrics_app`, had SELECT, INSERT and UPDATE on `drift_metrics`; chunks
copy those grants but not the row-level security, so it could read and write
any tenant's rows directly in the chunks (ADR-0004).

The real fix for the caller-settable tenant identity (`app.tenant_id`) needs
an issuer outside the services, the API Gateway (ADR-0005 candidate A). This
ADR records the part that needs no gateway.

## Decision

**P1 — one login per service (migration `0024`).** Each service connects as
its own login with exactly the privileges its code uses (from an audit of
every SQL statement in non-test code). Roles are created without a password
and checked fail-closed, as in 0016/0019/0022. The outbox and quarantine
policies that name `fddp_app` get parallel policies for the new logins; no
existing object changes. `fddp_app` keeps every privilege and is used only by
the pinned verification kits (decision H2); deployments never give it a
password.

**P2 — drift-metrics write functions (TimescaleDB `0004`).** `fddp_metrics_app`
loses every privilege on `drift_metrics` and its existing chunks (new chunks
copy the hypertable's grants, so they get none). It keeps EXECUTE on three
`SECURITY DEFINER` functions (owner: the table owner; `search_path` pinned):
`metrics_stream_window_exists`, `metrics_stream_window_rows`,
`metrics_stream_upsert`. Each refuses (42501) a missing tenant and a tenant
other than the transaction's `app.tenant_id`.

### Grant matrix (P1)

| Login | Service | Privileges |
|---|---|---|
| `fddp_registry` | model-registry-service | models SELECT, INSERT; model_versions SELECT, INSERT, UPDATE; tenants SELECT; `lookup_api_key_by_hash` EXECUTE; audit outbox INSERT |
| `fddp_ingestion` | ingestion-service | model_versions SELECT; tenants SELECT; `lookup_api_key_by_hash` EXECUTE |
| `fddp_baseline` | baseline-service | baselines SELECT, INSERT; model_versions SELECT, UPDATE (tenant_id) *; tenants SELECT; audit outbox INSERT |
| `fddp_query` | query-service (OLTP) | model_versions SELECT; tenants SELECT; `lookup_api_key_by_hash` EXECUTE |
| `fddp_alert_rules` | alert-rule-service | alert_rules SELECT, INSERT, UPDATE, DELETE; model_versions SELECT, UPDATE (tenant_id) *; tenants SELECT; audit outbox INSERT |
| `fddp_notification` | notification-service (API, router) | notification_channels and notification_dispatches SELECT, INSERT, UPDATE; alerts SELECT; tenants SELECT; notification outbox INSERT; notification quarantine INSERT + conflict columns SELECT; audit outbox INSERT |
| `fddp_alert_engine` | alert-engine (evaluator) | alert_rules SELECT, UPDATE (tenant_id) *; model_versions SELECT; alerts, alert_rule_evaluations SELECT, INSERT, UPDATE; alert event outbox INSERT; alert-engine quarantine INSERT + conflict columns SELECT; audit outbox INSERT |
| `fddp_dispatch` | notification-dispatch-worker | notification_dispatches SELECT, UPDATE; notification_channels SELECT; notification outbox INSERT; notification quarantine INSERT + conflict columns SELECT |
| `fddp_stream` | stream-worker (OLTP) | baselines SELECT |

"INSERT" on an outbox or quarantine table includes USAGE on its sequence and
the matching insert (and conflict-check) policy. \* Row locks (`FOR KEY
SHARE`, `FOR NO KEY UPDATE`) need UPDATE on at least one column; under the tenant policy an
update of `tenant_id` can only set it to its current value, so the grant
allows the lock and no real change. Relays and the audit sink keep their
existing narrow logins. The matrix is checked exactly (nothing more, nothing
less) by the harness check `db-0024-grant-matrix`.

## Consequences

- A leaked service password reaches only that service's tables, and the
  drift-metrics chunk path is closed. Cross-tenant writes from bugs in the
  stream worker are refused by the functions.
- **Not fixed:** each login can still set `app.tenant_id` and act as any
  tenant on its own tables (T2 in ADR-0005). That needs candidate A.
- Operational controls (secrets manager, network rules, audit logging) and
  the reader view are out of scope (decision H1: Deployment task, ADR-0005 A).
- Deployments need nine more passwords (set out of band) and must not give
  `fddp_app` one.
- Tests: suites that seed fixtures through the app pool keep `POSTGRES_USER`
  (`fddp_app`) for the fixtures and run the code under test as
  `POSTGRES_SERVICE_USER`; suites that seed as the owner run entirely as the
  service login.

## Alternatives considered

- **Grouped logins (about four):** less setup, but a leak exposes the whole
  group's tables (decision H3: one per service).
- **`fddp_app` as a group role of the new logins:** membership would hand
  every new login all of `fddp_app`'s privileges.
- **Revoking or narrowing `fddp_app`:** breaks the pinned Task 19/20
  verification kits (decision H2: keep it, unused by services).

## Verification

Task 22 checklist (`Task_22_DB_hardening.md`, T22-01…T22-14): role safety,
the exact grant matrix, per-login probes, fail-closed migration, the writer's
chunk privileges and tenant checks, every existing suite with the services
on their own logins, and the end-to-end chain with every service on its own
login.

Run #17 (r17): T22-02 to T22-10 and T22-12 PASS, every existing suite
passes with the services on their own logins, and the Task 20 kits still
pass (AE-55 runs the real stream worker through the write functions). The
measured cost of a 200-row window write (68 ms, T22-11) was accepted.

**Deployment:** `0024` and `timeseries/0004` are **approved for deployment**
(owner, 2026-12-12, T22-13; approval only, nothing deployed). `0024` is
additive; set the nine passwords out of band before rolling out service
versions that default to their own login. `timeseries/0004` removes the old
stream worker's direct writes: stop the stream worker, apply `0004`, then
start the new version (db-schema README, "Deployment approval").
