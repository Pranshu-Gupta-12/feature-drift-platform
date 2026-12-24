# ADR-0033: Models page and uploads by signed-in people

**Status:** **Accepted** (owner, 2026-12-24, Task 39E T39E-01); Task 39E is
**complete** (owner, 2026-12-24, T39E-13). Evidence: run #71 (607 rows, 0 FAIL).
The owner asked for "a page to add a model and a file upload" and for separate
sign-in and create-account options, and approved the build on 2026-12-24 after
being told that it lets signed-in owners, admins and ML engineers upload files
(N1); scope note `FDDP_Next\MODELS_PAGE_SCOPE.md`.
**Date:** 2026-12-24
**Scope:** `apps/web-dashboard`, `apps/model-registry-service` (one read
operation), `apps/ingestion-service` (who may upload; one field),
`apps/api-gateway` (routes, `/auth/register`, page policy) and the contract. No
migration, service, worker, topic or bucket is added.
**Amends:** ADR-0004 (the dashboard's views and operations), ADR-0013 (45 built
operations), ADR-0014 (`/auth/register`; the page policy), ADR-0028 B2 (who may
upload).
**Related:** ADR-0010 (baseline statistics), ADR-0024 (accounts), ADR-0032.

## Context

Adding a model, uploading a file and comparing it all worked, but only through
the API: the upload took API keys only, which the dashboard never handles; no
operation listed a model's versions; the page could not send a file to the
store; and nothing told it where uploaded rows are archived, which a static
baseline needs. New people saw only "Sign in".

## Decision

**M1 — versions by name:** `GET /v1/models/{id}/versions`, read on
`model/model_version`, ordered by label; another tenant's model is a 404.

**M2 — who may upload (N1):** the three batch-upload operations accept, besides
an API key with scope `ingest`, a signed-in person with `create` on
`model/model_version` (owner, admin, ML engineer). `POST /v1/predictions` and
`POST /v1/ground-truth` stay with API keys. The gateway and the service both
check, with the same answers. Where batch upload is switched off a person is
told so (503), not signed out. Without `OIDC_ISSUER_URL` the ingestion service
accepts API keys only, as before.

**M3 — the file goes from the browser to the store:** the page policy's
`connect-src` names the page's origin and one more, `UPLOAD_STORAGE_ORIGIN` in
Envoy's environment. The request carries the temporary link and nothing else:
no cookie, no referrer. The bucket's CORS rule is a deployment setting.

**M4 — normal data:** a job names `archive_prefix`, the place its accepted rows
are archived in. The page waits 65 seconds (the archive writes at least once a
minute), makes a static baseline from it and compares the number of rows in its
statistics with the rows accepted; when rows are missing it makes another one,
at most six times. The newest ready baseline is the one in use, so an
incomplete one is replaced.

**M5 — no mixing:** new data can be uploaded once a baseline is ready and the
5-minute window it was made in has ended. Drift results appear when the
window the new rows arrived in has closed.

**M6 — the Models view** is the first tab; Drift stays the one shown first. A
version's inputs and outputs cannot be changed (as in the API). Each output may
be scored: number as `regression`, true or false as `binary`, text as
`multiclass`. The page shows the exact header line a file needs.

**M7 — picking by name** on every view; the ID fields stay, and are enough when
the lists cannot be loaded.

**M8 — Create account (N2):** `/auth/register` is the same sign-in with
`prompt=create`, which opens the provider's sign-up form. There is no second
password system.

**M9 — guards:** exactly twenty generated operations, and one hand-written
upload request in one file.

## Consequences

- A baseline covers all rows of this version archived that UTC day, not only
  the file's: earlier uploads and live predictions of the day count as normal,
  and then the row check can pass before the last rows of the file are
  archived (the 65 seconds still apply). The page says to upload normal data
  first and to add a new version to start again.
- The first day's daily result covers normal and new rows together; the
  5-minute results do not.
- The page must stay open while normal data is prepared. Closed too early, the
  rows are stored but no baseline is made; the upload can be repeated.
- Rows get the time they are processed (ADR-0028 B3): past days cannot be
  filled.
- Not included: editing or deleting models, a page for alert limits, API keys
  on the page, bulk labels, a test in a real browser in CI.

## Deployment order

1. Deploy the model registry, and the ingestion service with
   `OIDC_ISSUER_URL`, `OIDC_CLIENT_ID` and, if it differs, `ARCHIVE_BUCKET`.
2. Allow `PUT` from the dashboard's origin on the upload bucket (CORS).
3. Deploy the auth service and Envoy with `UPLOAD_STORAGE_ORIGIN`. The identity
   provider must allow sign-up.
4. Deploy the dashboard.
