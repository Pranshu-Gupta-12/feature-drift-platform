# ADR-0023: Alerts inbox

**Status:** **Accepted** (owner, 2026-12-21, Task 33 T33-01); Task 33 is
**complete** (owner, 2026-12-21, T33-15). The owner decided the scope on
2026-12-21 (decisions A1–A5, `FDDP_Next\ALERTS_INBOX_SCOPE.md`). Migration
`0033` is approved for deployment (T33-14).
**Date:** 2026-12-21
**Scope:** `apps/alert-rule-service` (two operations); the contract
(`listAlerts`, `updateAlert`); `packages/audit` (two actions); migration
`0033`; the API Gateway's route table and Envoy routes;
`apps/web-dashboard` (an Alerts view).
**Amends:** ADR-0004 (the dashboard reaches the API through exactly eight
generated operations), ADR-0007 (the alert-rule service also serves alerts),
ADR-0012 (grant matrix: `fddp_alert_rules` reads alerts and updates two
columns) and ADR-0013 (25 built operations).
**Related:** ADR-0006, ADR-0008, ADR-0015, ADR-0019, ADR-0021, ADR-0022.

## Context

The alert engine (ADR-0008, ADR-0019, ADR-0021) raises alerts and the
notification service delivers them, but nobody could see or act on an
alert in the product: `listAlerts` and `updateAlert` were contract-only (the
gateway answered 501), the contract's `Alert` had no model, feature, metric
or value, and no request-path login could read `alerts`. The engine already
treats an acknowledged alert as open (later breaches add evidence only, no
reminder) and a resolved one as closed (the next breach opens a new alert).

## Decision

**A1 — the alert-rule service.** It serves `GET /v1/alerts` and
`PATCH /v1/alerts/{id}` as its own login. Migration `0033` gives
`fddp_alert_rules` `SELECT` on `alerts` and `UPDATE` of `status` and
`resolved_at` only, plus an index for the newest-first listing; it fails
closed on a missing or unsafe login and checks the result. `alerts` is
already under row-level security and 0026's restrictive tenant-assertion
policy, so the login sees and changes only the asserted tenant's alerts.

**A2 — enriched and paged.** Each `Alert` carries `model_id`,
`model_version_id`, `feature_name`, `metric_type` (from its rule) and the
engine's evidence: `threshold_at_trigger`, `comparison_at_trigger`,
`last_observed_value`, `breach_count`, `first_window_start`,
`last_window_start` (null for alerts that predate 0019). `listAlerts`
returns `AlertList {alerts, next_cursor}`, newest first by `triggered_at`,
`limit` 1–100 (default 20), `cursor` (keyset on `triggered_at`, `id`), with
the filters `model_id`, `model_version_id`, `severity`, `status`, `from`
(inclusive), `to` (exclusive). Human credentials only.

**A3 — RBAC reuses `alert_rule`.** Read to list, update to acknowledge or
resolve: owner, admin and ML engineer see and act; viewer sees only;
billing admin has nothing. The shared policy file is unchanged.

**A4 — transitions.** new or escalated → acknowledged; new, escalated or
acknowledged → resolved (sets `resolved_at`); acknowledging an acknowledged
alert is a 200 with no change; any change to a resolved alert is 409; any
other body is 400; another tenant's or a missing alert is one 404 body. The
update locks the row as the engine does. Each real change writes
`alert.acknowledged` or `alert.resolved` (before/after `status`,
`resolved_at`) to the audit outbox in the same transaction, with the user
as actor. No notification is sent on acknowledge or resolve.

**A5 — the view and the evidence.** The dashboard's third tab, **Alerts**:
status, severity and "selected version only" filters, Load alerts and Load more,
each alert's context as text, Acknowledge and Resolve (the row is updated
from the response; a 409 reloads the list), viewers read-only. A new harness
step, `alerts-e2e`, proves the loop on the real stack.

## Consequences

- The gateway routes 25 built operations (15 contract-only); the decision
  matrix covers 25 × 13 principals.
- The audit package has two new actions; the request-path services'
  audit records are otherwise unchanged.
- **Deployment order:** apply `0033` (superuser, after `0019` and `0026`),
  then deploy the alert-rule service and the gateway (route table and
  Envoy configuration), then the dashboard. A service deployed before `0033`
  answers 500 on the alert operations; the rule operations are unaffected.
- Resolving is final: there is no reopen; the next breach opens a new alert.

## Alternatives considered

- **A new alerts service:** another app, login and gateway cluster (A1).
- **The notification service:** it reads alerts but delivers messages (A1).
- **The thin, unpaged `Alert` list:** the dashboard would fetch rules per
  version and the list grows without limit (A2).
- **A new `alert` RBAC resource:** changes the shared policy file and every
  service that loads it (A3).
- **A notification on resolve:** router, dispatch and kit changes (A4).

## Verification

Task 33 checklist (`Task_33_Alerts_inbox.md`): `0033` and
`db-0033-alerts-api`; the updated grant checks; the contract and the
regenerated client; the alert-rule service's unit tests and a real-database
test; the audit package's action tests; the gateway's route, Envoy and
decision-matrix tests and `gateway-e2e`; the dashboard's Alerts tests,
source guards, typecheck and build; `login-e2e` with the alert-rule
service; the new `alerts-e2e`; every earlier suite and Task 20.

**Run #52** (r51, 2026-12-21) passed every automated Task 33 row on its
first run: `0033` applied and re-ran unchanged; `fddp_alert_rules` holds
SELECT on alerts and UPDATE of `status` and `resolved_at` only, and with its
password insert, delete, other columns and a caller-set `app.tenant_id` got
nothing; the service's unit and real-database tests passed; the gateway's
tests and `gateway-e2e` covered 25 operations; the dashboard's 86 tests,
guards, typecheck and build passed; through Keycloak and Envoy an ML
engineer listed, acknowledged and resolved an alert while a viewer's
acknowledge and a cross-site resolve were refused; `alerts-e2e` proved the
loop (alert and notification; acknowledged through the gateway; a later
breach evidence only, no reminder or notification; resolved and audited;
the next breach a new alert and a second notification). **Limits:**
`alerts-e2e` exercises webhooks and a concept-drift alert only; nothing sets
`escalated` today, so its transitions are unit-tested only; no real-browser
test of the Alerts view.
