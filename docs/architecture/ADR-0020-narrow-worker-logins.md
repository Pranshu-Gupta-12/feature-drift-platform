# ADR-0020: Narrow worker logins

**Status:** **Accepted** (owner, 2026-12-20, Task 30 T30-01); Task 30 is
**complete** (owner, 2026-12-20, T30-13). The owner decided the scope on
2026-12-19 (decisions W1–W4, `FDDP_Next\WORKER_TENANT_ISOLATION_SCOPE.md`).
Migration `0031` is approved for deployment (T30-12).
**Date:** 2026-12-19
**Scope:** the database logins of the notification router, the
notification dispatch worker, the stream worker (OLTP side), the audit
sink and the baseline-stats worker; migration `0031`.
**Amends:** ADR-0012 (grant matrix: these five logins hold no table
privilege) and ADR-0015 A2 (the workers' T2 is narrowed, not closed).
**Related:** ADR-0005, ADR-0006, ADR-0008, ADR-0009, ADR-0010, ADR-0019.

## Context

Row-level security keys on `app.tenant_id`, which any session can set
(ADR-0005, threat T2). Task 25 (ADR-0015) closed T2 for the request path:
the gateway signs a tenant assertion that the database verifies. The
workers have no request, so no third party can vouch for their tenant:
their tenant comes from Kafka events or from database rows. ADR-0015 A2
left them on `app.tenant_id`, with T2 open for their passwords. A worker
is multi-tenant by design, so whoever holds its password can always do
what the worker does, for any tenant. What can change is how much more a
stolen password allows. The logins added in Tasks 26–29 (`fddp_batch`,
`fddp_backfill` and their metrics logins) already reach data only through
`SECURITY DEFINER` functions.

## Decision

**W1 — narrow each worker login to its own job.** Each login loses every
table, column and sequence privilege and executes only definer functions
that do exactly its work. Every function takes the tenant from the stored
rows, or checks the tenant it is given against them, and never reads
`app.tenant_id`. Signed tenant proofs carried in Kafka events (lifetimes
as long as consumer lag and replay, a change to the frozen event design and
the kits, and no help for row-driven workers) and accepting the risk
without change were not chosen.

**W2 — two tickets.** This one narrows five logins; the alert engine (the
largest rewrite, inside the pinned Task 19/20 kits) follows in its own
ticket. `fddp_metrics_app` and `fddp_archive_retention` already hold no
table privilege.

| Login | Functions (`0031`) | What a stolen password still allows |
|---|---|---|
| `fddp_notification_router` | `router_alert_known`, `router_alert_channels` (ids and types only), `router_create_dispatch` (alert and channel of the tenant, routable, attempt-1 outbox row), `notification_quarantine_add` | route an alert of a tenant to that tenant's own routable channels; quarantine rows |
| `fddp_dispatch` | `dispatch_lock`, `dispatch_channel` (the channel of that dispatch only, while it can be sent), `dispatch_fail_unsent`, `dispatch_claim`, `dispatch_record` (in-flight claim at that attempt only), `dispatch_enqueue` (pending dispatch, next attempt), `notification_quarantine_add` | read the channel (including the sealed secret) of a dispatch whose id it knows and that is still pending or in flight; move such a dispatch through its allowed states |
| `fddp_stream` | `stream_latest_baseline` | the newest baseline statistics of a version whose tenant and id it knows |
| `fddp_audit_writer` | `audit_pointer_add` (actor resolved inside), `audit_sink_quarantine_add` | add audit pointers (append-only) and quarantine rows; it reads neither pointers nor users |
| `fddp_baseline_stats` | `baseline_stats_schema`, `baseline_stats_done`, `baseline_stats_failed`, with `list_baselines_pending_stats` (0022) | read the feature schema of a pending baseline and set its statistics once |

Before, each of these passwords could read (and the router, dispatch
worker and stats worker write) the tables above for any tenant, for
example every tenant's channel configuration and sealed secrets.

**W3 — the kits.** `fddp_app`, the test-only login on the old path
(ADR-0015 A3), may execute the router, dispatch, stream and baseline-stats
functions, so the pinned kits run the new code unchanged. It does not get
the audit functions: `0017` took pointer writes away from it. The
notification API login (`fddp_notification`) may execute
`notification_quarantine_add` (it keeps its own table grants).

**W4 — naming and evidence.** Task 30, this ADR, migration
`0031_worker_functions.sql` (no metrics-database migration), package r42,
checklist `Task_30_Worker_logins`, database check `db-0031-worker-logins`,
CI step `notify-e2e`.

### Database

`0031` adds the sixteen functions, revokes the five logins' table and
sequence privileges, and checks at the end that none remains. It is
fail-closed: a missing login, or one with an unsafe attribute, a role
membership or an owned table, stops it before any change. No table,
column or policy changes; policies that name the five logins stay and are
inert.

## Consequences

- A stolen password of one of the five logins can only do that worker's
  job, for any tenant; it can no longer list or read other tenants' rows.
- The router needs its own login (`NOTIFICATION_ROUTER_POSTGRES_USER`); the
  API login cannot run the router functions.
- Behaviour, events, payloads and messages are unchanged.
- **Not done here:** the alert engine (next ticket); the relay logins,
  which read and mark every tenant's outbox by design; signed tenant
  proofs in events.

### What a deployment needs

- Deploy the five services (notification service with its router login,
  dispatch worker, stream worker, audit service, baseline-stats worker)
  first; then apply `0031` as a superuser after `0024` and `0026`. The
  previous versions of these services stop working once `0031` is applied.

## Alternatives considered

- **Signed tenant proofs in events** (W1 b): long-lived proofs, a new
  event design, kit re-pins; no help for row-driven workers.
- **Accept the risk** (W1 c): no change for the largest gap.
- **All six workers in one ticket** (W2 a), **the notification path only**
  (W2 c).
- **Kits on the worker logins** (W3 b) or a table-query fallback (W3 c).

## Verification

Task 30 checklist (`Task_30_Worker_logins.md`): `db-0031-worker-logins`
(no table privilege; the execute matrix; probes with each password; tenant
mismatch refused; fail-closed); the router, dispatch, audit and stats
suites on the real database as their own logins; `e2e-chain` and
`batch-e2e` with the narrowed stream and stats logins; `notify-e2e` (alert
engine → router → dispatch worker → TLS webhook, audit relay → sink, two
tenants); the pinned kits and Task 20 unchanged.

**Run #43** (r42 with the r43 harness fix, 2026-12-20; run #42 failed only
because a `notify-e2e` check compared a string that kept its line
indentation) passed every automated Task 30 row: `0031` applied and re-ran
unchanged; the five logins hold no table, column or sequence privilege and
execute only their own functions; with each password, direct reads and
writes and another tenant's rows were refused; the five suites passed as
their own logins; end to end, each tenant's alert reached only its own
webhook (one signed request per channel) and the audit sink stored both
pointers; Task 20 passed with the changed workers. **Limits:** `notify-e2e`
exercises webhooks only (email, Slack and PagerDuty through the dispatch
suites and the Task 20 kits); the audit sink's OIDC actor lookup is proven by
the audit tests and `db-0031-worker-logins`, not end to end; a stolen
dispatch password can still read the channel of a pending or in-flight
dispatch whose id it knows; the router requires its own login.
