# ADR-0029: Alert escalation

**Status:** **Accepted** (owner, 2026-12-23, Task 39A T39A-01); Task 39A is
**complete** (owner, 2026-12-23, T39A-13). Migration `0039` is approved for
deployment (T39A-12). Evidence: run #65 (554 rows, 0 FAIL).
The owner decided G2 ("Customer sets it") on 2026-12-23; the rest follows
what is already decided (EDD §21, ADR-0008, ADR-0019, ADR-0021, ADR-0023);
scope note `FDDP_Next\DRIFT_GAPS_SCOPE.md`.
**Date:** 2026-12-23
**Scope:** `workers/alert-engine`, `apps/alert-rule-service`,
`workers/notification-dispatch-worker` (e-mail text), `packages/audit`, the
contract's `AlertRule*` schemas, migration `0039`.
**Amends:** ADR-0008 D5 and D7 (every alert was a warning and nothing
escalated), ADR-0019 M7 (accuracy alerts in e-mails), ADR-0023 (the engine
now writes `escalated`).
**Related:** ADR-0021 (the engine's definer functions).

## Context

The database, the alerts API, the dashboard and the notifications have
handled `critical` and `escalated` since Tasks 19, 20 and 33, but the alert
engine never set them: a small breach and a serious, lasting one looked the
same. The EDD names escalation without a rule for it.

## Decision

**E1 — the customer sets it per rule** (owner, G2). An alert rule has two
optional settings: `critical_threshold`, in the metric's domain and strictly
beyond `threshold` in the rule's direction, and `critical_after`, a number of
breaches in a row (2 to 10000). `null` means not set. A change of
`threshold` or `comparison` that would break the pair is refused. A rule with
neither works exactly as before.

**E2 — when a breach is critical.** The value also breaches
`critical_threshold` under the rule's comparison, or it is at least the
`critical_after`-th breach in a row. A new alert may be critical from the
start (status `new`). An open warning alert becomes `critical` and
`escalated`: one notification at once, even inside the suppression window,
which then starts again, and one audit record `alert.escalated`.

**E3 — an acknowledged alert escalates too.** Somebody accepted a smaller
problem; the status goes from `acknowledged` to `escalated` and it has to be
acknowledged again.

**E4 — once and one way.** An alert escalates at most once and never goes
back to a warning by itself (no automatic resolution, D6). Later reminders
repeat its severity and status.

**E5 — prediction days count once.** For concept-drift rules "in a row"
counts evaluated prediction days. A day evaluated again because labels
arrived late does not raise the count, and an older day does not change it.

**E6 — clearer accuracy e-mails.** For concept-drift metrics the e-mail says
"Label" and "Day" (the UTC prediction day) instead of "Feature" and
"Occurred at". Data-drift e-mails and the webhook body are unchanged. Slack
and PagerDuty messages name neither, so nothing changes there.

**E7 — migration `0039`:** the two columns with CHECKs, the outbox kind
`escalated`, four definer functions (`alert_engine_critical_settings`,
`alert_engine_open_alert`, `alert_engine_alert_new_critical`,
`alert_engine_alert_escalate`) and one more action in
`alert_engine_audit_add`. The other functions of `0032` are unchanged, so an
older engine keeps working. The database refuses to escalate anything but an
open warning. No login or table grant changes.

**E8 — one transaction,** as for every step of the engine: alert, audit
record, notification intent and evaluation state commit together. A crash
before the commit changes nothing; after it, the repeated evaluation finds a
critical alert and does not escalate again.

**E9 — tests and records:** Task 39A, checklist
`Task_39A_Alert_escalation.md`, database check `db-0039-escalation`, CI step
`escalation-e2e`.

## Consequences

- Stream rules count 5-minute windows: `critical_after` 12 is about an hour
  of live data. Without traffic there is no window and no count.
- Changing the settings affects the next breach; it never changes an alert
  by itself.
- Not included: a dashboard screen to edit rules, different channels per
  severity, dynamic thresholds, stepping back down.

## Deployment order

1. Apply `0039` as a superuser (after `0032`).
2. Deploy the alert engine and the dispatch worker.
3. Deploy the alert-rule service. (The gateway and Envoy do not change.)
