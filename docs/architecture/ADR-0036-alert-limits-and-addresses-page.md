# ADR-0036: Alert limits and e-mail addresses on the dashboard

**Status:** **Accepted** (owner, 2026-12-25, T44-01); Task 44 is **complete**
(owner, 2026-12-25, T44-09). Evidence: run #74 (650 rows, 0 FAIL). The
owner approved the list of functions and the build on 2026-12-25 ("Yes, build
it"); scope note `FDDP_Next\ALERT_LIMITS_SCOPE.md`.
**Date:** 2026-12-25
**Scope:** `apps/web-dashboard`, `apps/notification-service` (one read
operation), `apps/api-gateway` (its route) and the contract with the generated
client. No migration, permission, service, worker or topic is added.
**Amends:** ADR-0004 (the dashboard's operations), ADR-0009 (the notification
service lists its channels), ADR-0013 (54 built operations), ADR-0023 (the Alerts
view).
**Related:** ADR-0007 and ADR-0019 (alert rules), ADR-0029 (critical alerts).

## Context

Alert rules and notification channels worked, but only through the API. A model
added on the Models page could never raise an alert, because nothing on the
dashboard set a limit, and nobody could add the address an alert is sent to. The
page also could not show the addresses in use: no operation listed them.

## Decision

**A1 — two parts below the alerts:** the Alerts view gains **Limits**, for the
version chosen above, and **E-mail addresses**, for the whole workspace.

**A2 — a limit is an alert rule.** The page offers only what the alert-rule
service accepts: PSI and KS for a number, JS divergence and chi-squared for text
and true/false, and the accuracy measures of each scored output. It offers only
the side on which a value is bad (above, or below for accuracy); `bias` has both.
PSI starts at 0.2 and a change signal at 5; every other measure starts empty,
because no usual value is known.

**A3 — changing a limit** means its number, its reminder, and on or off. The input
and the measure are fixed, as in the API. A limit that has raised an alert cannot
be deleted (409); the page then says to turn it off. The page does not add a
second limit for the same input, measure and side, which the API would accept and
which would send every alert twice.

**A4 — listing channels:** `GET /v1/notification-channels`, read on
`notification_channel` (owner and admin, as for the other three operations),
newest first, 20 per page and at most 100, with an opaque cursor. It returns the
redacted view only and leaves out disabled channels. Another workspace's channels
are never listed (Row-Level Security).

**A5 — an address is used once it is confirmed.** Adding one sends the existing
8-character code; the page asks for it and can send a new one after a minute. Only
e-mail channels are shown.

**A6 — roles as before:** owner and admin change both; an ML engineer changes
limits and has no access to addresses; a viewer sees limits only. The page hides
what the services would refuse; they decide.

## Limits

- Every confirmed address receives every alert of the workspace.
- Not on the page: a second value that makes an alert critical (ADR-0029), Slack,
  PagerDuty and webhook channels, suggested limits.
- Two people may add the same limit at the same moment.

## Deployment

The notification service, then the gateway and Envoy (its route pattern already
matches), then the dashboard.

## Verification

Checklist `Task_44_Alert_limits_and_addresses.md`: the operation on a real
database, the page's tests, and in the demo the whole way through the real gateway:
confirm an address, set a limit, and receive the e-mail of the alert it raises.
