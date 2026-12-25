# ADR-0040: Health page for the operator

**Status:** **Accepted** (owner, 2026-12-25, T42-01); Task 42 is **complete** (owner,
2026-12-25, T42-18). Evidence: run #81 (700 rows, 0 FAIL). The owner approved the build on 2026-12-25 ("Build
small Health page"): in the platform's own site, two graphs, simple and clean, no
Grafana; scope note `FDDP_Next\MONITORING_SCOPE.md` (H1–H9). Migration `0043` is approved
for deployment (owner, 2026-12-25, T42-17).
**Date:** 2026-12-25
**Scope:** `workers/platform-health` (new), migration `0043`, `apps/api-gateway` (one
page address), `apps/web-dashboard` (one view), the demo's compose file and set-up. No
change to another service, the queue's messages, the `/v1` contract or the roles.
**Amends:** EDD §29 (observability; the EDD file is unchanged).
**Related:** ADR-0020 (narrow worker logins), ADR-0024 (sign-in), ADR-0039 (the operator).

## Context

When a background program stops, every page still opens. The drift chart only gets no
new points, and nobody is told. EDD §29 asks for metrics, tracing and central logs in
every service, read in tools of their own. The owner wants one page of the site that
says whether the platform is working.

## Decision

**H1 — ask from outside.** One small program, `platform-health`, asks the queue which
programs are connected and how far each has read, and asks the database how long the
oldest waiting job has waited. No other program is changed. It reads the queue without
a consumer group, so it moves nothing for the others.

**H2 — a page of the site:** a top line ("Everything is working." or the warnings), two
graphs of the last 24 hours (predictions received every 5 minutes; drift delay with its
limit) and one table (program, running or stopped, work waiting).

**H3 — for the operator only.** The operator runs the platform and is no role of a
workspace. It is a person who signed in with an e-mail address that the identity
provider has verified and that is on the server's list `OPERATOR_EMAILS`. The gateway
answers `GET /auth/operator/health` for them; anyone else gets 403 and has no menu
item. The page shows; it changes nothing (ADR-0039 W1 still holds).

**H4 — not in the `/v1` contract.** The answer names workspaces of several customers. It
takes no API key and no bearer token, only the session of the browser.

**H5 — when to warn:** a program is not connected for 2 minutes; the queue or the
database does not answer for 1 minute; drift results, a program's oldest record, a
waiting job or an alert e-mail is more than 10 minutes late. Drift results normally take
up to about 5½ minutes, because a window has to end first.

**H6 — e-mail:** every operator gets one message when a warning begins and one when it
ends, sent directly by this program, because the platform's own alert e-mails may be
what is broken. A number that is missing never ends a warning.

**H7 — a login that reads totals (`fddp_health`, migration `0043`):** no table privilege,
two functions: the waiting time of each kind of job, and the names of the workspaces.
Of a prediction it reads the workspace and the time only.

**H8 — the graphs' points stay in memory:** 24 hours, no new table. They begin again
when the program restarts.

**H9 — part of the normal demo,** where the demo user is the operator: 25 parts by
default, 30 with `--profile full`.

## Limits

- Nothing tells the operator that `platform-health` itself has stopped, except that the
  page says so.
- A program that is connected but does no work is found by its waiting records, after
  10 minutes.
- Not built from EDD §29: following one request through every program, central log
  search, request counts and times of every service. The load test (Task 42,
  `tools/load-test`) measures times from outside.

## Verification

Checklist `Task_42_Health_page_and_load_tests.md`: tests of the rules, the queue reader,
the login and the page; and in the demo the drift calculation is stopped until the page
warns and the e-mail arrives, then started again until both say that it is solved.
