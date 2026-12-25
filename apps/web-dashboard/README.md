# apps/web-dashboard

**Status:** Minimal Phase 2 dashboard (Task 17, EDD §33 "basic Query
Service + minimal dashboard"). Read-only, no alerting, no UX polish (that
is Phase 7). Design: [ADR-0004](../../docs/architecture/ADR-0004-query-service-minimal-dashboard.md)
(Accepted 2026-12-10). Production sign-in through the API Gateway: complete
(Task 24, G-P3, owner 2026-12-14;
[ADR-0014](../../docs/architecture/ADR-0014-browser-login.md), Accepted).

**Purpose (EDD §26, FR-8):** a React + TypeScript SPA that charts the
drift time series of one model version, as a client of the public API
(FR-12) — it calls only `GET /v1/models/{id}/versions/{version_id}/drift`.

**Task 32 (Reprocess jobs,
[ADR-0022](../../docs/architecture/ADR-0022-reprocess-jobs-screen.md);
complete, owner 2026-12-21).** A second view, **Reprocess jobs**, beside Drift
(tabs; the model and version IDs are shared; React state only, no router).
It starts a reprocess job against one of the version's static baselines (a
rolling one is listed with its length but cannot be chosen, Task 39B) whose
statistics are ready (dropdown from the new `listBaselines` operation), two
UTC days at most 92 days apart; lists the version's jobs newest first (20
per page, Load more) with each state as text, progress, the failure reason;
cancels with an inline confirmation; refreshes every 10 s while a job is
active, the tab shown and the page visible; and opens a job's results in the
drift view (`reprocess_job_id`, resolution 1d by default, Time range off, a
Clear chip). Viewers see jobs only. The API calls are exactly six generated
operations: `getDriftTimeSeries`, `triggerReprocess`, `listReprocessJobs`,
`getReprocessJob`, `cancelReprocessJob` and `listBaselines`. Not included:
live and job results side by side; a real-browser test.

**Task 33 (Alerts,
[ADR-0023](../../docs/architecture/ADR-0023-alerts-inbox.md); complete,
owner 2026-12-21).** A third view, **Alerts**: the tenant's alerts newest first
(Load alerts, Load more), filtered by one or more statuses (the operation
takes one, so each is its own request and the page merges them), severity and
optionally the version above; each alert's feature, metric, last value against the rule,
breach count and times as text; Acknowledge and Resolve update the row from
the response (a 409 reloads the list). Viewers see alerts only. With
`listAlerts` and `updateAlert` the API calls became eight generated
operations.

**Task 39D (Accuracy charts,
[ADR-0032](../../docs/architecture/ADR-0032-accuracy-view-and-results-download.md);
complete, owner 2026-12-24).** A view after Drift, **Accuracy**: the daily
metrics computed from the true outcomes, 7, 30 or 90 days back, one chart per
label and metric with a plain name and which direction is worse; the user
says whether the model predicts a category or a number, and can switch to the
change signal, whose level 5 is marked. **Download results**, on the Drift and
Accuracy views, prepares a CSV file (Task 39C), follows it while the view is
shown, and downloads it. The API calls are exactly eleven generated
operations, with `exportDriftResults`, `getDriftExport` and
`downloadDriftExport`. Not included: comparing versions, a list of past
downloads.

**Task 39E (Models page,
[ADR-0033](../../docs/architecture/ADR-0033-models-page-and-person-uploads.md);
complete, owner 2026-12-24).** A first tab, **Models**: add a model and a
version (inputs, outputs, which outputs are scored), see the exact header line
a file needs, upload normal data (the page waits until its rows are archived
and makes a static baseline from them) and then new data. New data waits for
the next 5-minute window, so that normal and new rows are never compared
together. Viewers see models only. On every view the model and version are
picked **by name**; IDs still work ("Enter IDs"). The API calls are
exactly twenty generated operations; the chosen file goes straight to the
object store with the temporary link (`src/api/upload.ts`), the one request to
another origin, without cookies. The signed-out page offers **Sign in** and
**Create account** (`/auth/register`). Not included: editing or deleting
models, a test in a real browser in CI.

**Task 43 (Repair,
[ADR-0035](../../docs/architecture/ADR-0035-model-repair.md)).** A view after Accuracy, **Repair**, also reached from the
Accuracy view and from an open alert: allow training on stored data (owner or
admin), choose the days, the answer to improve and optionally what mistakes cost,
and start. The page follows the repair, shows the current model, the adjusted model
(another cut-off or a constant correction) and the new model side by side on the same rows, and says in one sentence which is
better or that none is. **Approve** adds the version, asks for its rolling
baseline and offers the download; **Reject** closes it. Viewers see results only.
The API calls are exactly twenty-eight generated operations.

**Task 44 (Limits and e-mail addresses,
[ADR-0036](../../docs/architecture/ADR-0036-alert-limits-and-addresses-page.md)).** Two parts below the alerts. **Limits**, of the
version chosen above: an input or a scored answer, a measure that suits it, the
value at which an alert is raised and how often it reminds; later the value and the
reminder can be changed, and the limit turned off or deleted. **E-mail addresses**,
of the workspace: add one, enter the code sent to it, remove it; the list shows
them partly hidden. ML engineers manage limits only, viewers see limits only. The
API calls are exactly thirty-six generated operations.

**Task 45 (Settings,
[ADR-0037](../../docs/architecture/ADR-0037-settings-page.md)).** A view for the whole
workspace. **API keys**: create one that sends data, reads results or both; it is
shown once, with a copy button and an example request; replace it (the old one works
24 more hours) or revoke it. **Team**: invite an e-mail address with a role, change
the role, remove the person; the list says who has joined. The owner manages both, an
admin the keys; ML engineers see the keys only; others have no Settings view. The API
calls are exactly forty-four generated operations. Task 46
([ADR-0038](../../docs/architecture/ADR-0038-python-library.md)) adds an example for
the Python library next to the `curl` one.

**Task 42 (Health,
[ADR-0040](../../docs/architecture/ADR-0040-health-page.md)).** A view for the operator,
the person who runs the platform; the gateway's session answer says who that is, and
nobody else sees it. It shows whether everything is working, or the warnings, two graphs
of the last 24 hours and the background programs, and asks again every 30 seconds
through the gateway's `/auth/operator/health` (`src/api/session.ts`), which is not part
of the `/v1` contract.

## Stack

- React 19, TypeScript (`strict`), Vite; Vitest + Testing Library +
  jsdom for tests. Exact versions are pinned in `package-lock.json`;
  Node 22 (≥ 22.18) is required.
- **OpenAPI-generated client** (EDD §26): `@hey-api/openapi-ts` generates
  `src/api/generated/` — types *and* callable operations — from
  `packages/schema-contracts/openapi/openapi.yaml`. The dashboard calls the
  generated `getDriftTimeSeries` (and, since Task 32, the four
  reprocess-job operations and `listBaselines`); it has no hand-written HTTP calls
  (`src/api/client.ts` only configures the generated client). The output
  is committed; `npm run generate:api` regenerates it and CI fails if it
  differs.
- Hand-built SVG charts (no chart library), one chart per series. A
  series is (feature, metric, computed_by): stream and batch measurements
  are never drawn as one line (batch is dashed). The axes carry round values
  and Indian times; drift charts start at 0 and those of one measure share one
  scale; pointing at a chart shows the nearest value, its time and samples.
- All times are shown in Indian Standard Time (`src/lib/time.ts`). The platform
  itself counts in UTC, so one of its days runs from 5:30 am to 5:30 am IST; the
  foot of every page says so. Downloaded files and alert e-mails carry Indian
  time too.
- No router, state library or CSS framework.

## Authentication

- **Production (Task 24, G-P3, [ADR-0014](../../docs/architecture/ADR-0014-browser-login.md)):**
  browser → API Gateway (OIDC sign-in) → Query Service, all on one origin:
  Envoy serves this build's files and `/v1`. The production build asks the
  gateway's `/auth/session` who is signed in; signed out it shows **Sign in**
  (a link to `/auth/login`); signed in it shows the user and role
  (as text) with **Sign out** (POST `/auth/logout`, then the identity
  provider's end-session URL, only if it is an http(s) URL). `/v1` calls carry
  the gateway's `HttpOnly` session cookie and **no** `Authorization` header;
  the dashboard never sees a token. A 401 returns to Sign in. The three `/auth`
  requests (`src/api/session.ts`) and the file upload (`src/api/upload.ts`,
  Task 39E) are the only hand-written HTTP calls; the source guards allow
  exactly those.
- **Sign-up and sign-in reasons (Task 34, [ADR-0024](../../docs/architecture/ADR-0024-accounts-and-sign-up.md)):**
  a new account (made on the identity provider's sign-up page) gets its own
  workspace; the sign-in screen tells invited people which e-mail address to use. When the gateway sends the browser back
  with `?signin=verify-email` (the e-mail is not verified yet) or
  `?signin=no-access` (no workspace), the screen says why and still offers
  Sign in (`src/lib/signin.ts`); any other value is ignored.
- **Styles** live in `src/styles.css`, not an inline `<style>`: the gateway's
  `Content-Security-Policy` allows only this origin's scripts and styles.
  Requests may also go to the upload store (`UPLOAD_STORAGE_ORIGIN`).
- **Development uses the same sign-in.** There is no token field: `npm run
  dev` forwards `/auth` and `/v1` to `QUERY_SERVICE_URL` (an API Gateway, or
  a local mock), so development shows the same sign-in page and session as
  production. API keys are never used by the dashboard.
- **Design:** modelled on the calm of large banks' own sites: white pages, a
  header with the views and the signed-in user, large light serif titles,
  thin lines instead of boxes, pill buttons, and one soft
  band for the filters. No decorative pictures; the only drawings are the
  charts. Texts are short and formal: one line per view. Filters with several choices are drop-downs with
  checkboxes (`src/components/MultiSelect.tsx`); nothing ticked means all.
  The page is light until the visitor presses "Dark mode"
  (`src/components/ThemeButton.tsx`). That choice, the word `dark` or `light`, is
  the only thing the page keeps in the browser; a source guard allows nothing
  else. The sign-in form (Keycloak) is always light. Fonts come
  from the device (Sitka Display, Iowan Old Style or Georgia for titles),
  since the page's policy allows no external origin.

All API text (feature names, error messages) is rendered as React text,
never as HTML. This is development-grade assurance, not a production
frontend security review.

## Running locally

```bash
cd apps/web-dashboard
npm ci
QUERY_SERVICE_URL=http://localhost:8080 npm run dev   # proxies /v1 to the Query Service
```

The API base is `/v1` on the page's own origin: the Vite dev server
proxies it to the Query Service, so the service needs no CORS. Pick a
model and a version by name, or enter their IDs, then a time range
(1h / 24h / 7d — raw 5-minute data, at most 7 days), and optionally some
features (a list to tick; one name per line when only IDs were entered) and
measures.

The Reprocess jobs view (Task 32), the Models view and the names (Task 39E)
call other services, which the dev proxy does not reach (it sends all of `/v1` to
`QUERY_SERVICE_URL`). To try it locally, point `QUERY_SERVICE_URL` at an
API Gateway (Envoy) that routes every `/v1` operation; in production the
gateway serves it all.

## Checks

```bash
npm run generate:api   # regenerate the client (must produce no diff)
npm run typecheck      # tsc --noEmit (strict)
npm test               # vitest run
npm run build          # production bundle in dist/ (gitignored)
```

CI: `.github/workflows/web-dashboard.yml`.
