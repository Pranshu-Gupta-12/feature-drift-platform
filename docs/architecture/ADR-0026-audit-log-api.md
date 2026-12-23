# ADR-0026: Audit log API and export

**Status:** **Accepted** (owner, 2026-12-23, Task 36 T36-01); Task 36 is
**complete** (owner, 2026-12-23, T36-13). Migration `0036` is approved for
deployment (T36-12). Evidence: run #61 (513 rows, 0 FAIL). The owner chose
the ticket on 2026-12-23 and decided D1 (split usage into Task 37) and D2 (an export gets a status
check and a download); D3–D7 follow what is already decided (EDD,
ADR-0006, ADR-0020, ADR-0025); scope note
`FDDP_Next\AUDITLOG_USAGE_SCOPE.md`.
**Date:** 2026-12-23
**Scope:** `apps/audit-service` (an API and an export worker); the
contract (`listAuditLog`, `exportAuditLog`, new `getAuditLogExport`,
`downloadAuditLogExport`); `packages/rbac-policy` (resource `audit_log`);
`packages/audit` (one action); migration `0036`; the API Gateway's route
table and Envoy routes.
**Amends:** ADR-0006 (the audit service also serves reads), ADR-0012
(two logins), ADR-0013 (37 built operations).
**Related:** EDD FR-11, §9 (the Compliance Officer's export), §12, §24;
ADR-0020 (worker definer functions); ADR-0025 (the `tenant` resource).

## Context

Every change in the platform is already recorded (ADR-0006): producers
write `audit_outbox`, the audit service stores each event in object
storage and an append-only row in `audit_log_pointers`. Nothing could read
them: the contract's two audit operations answered 501, and the export
had no way to report its result.

## Decision

**D1 — split** (owner): this task is the audit log; usage metering is
Task 37.

**D2 — status and download** (owner): two read operations are added to
the contract, `GET /v1/export/audit-log/{job_id}` and
`GET /v1/export/audit-log/{job_id}/download`. The export stays an
asynchronous job (EDD §24 "async export job").

**D3 — the audit service** serves the API (EDD §12 "Audit Service"),
with a new read-only login `fddp_audit_reader`, in the tenant transaction
(the gateway's assertion, then row-level security). The service's four
loops are enabled separately; with the API and the export worker off (the
default) it runs exactly as before, and Kafka is only needed by the relay
and the sink.

**D4 — owner only:** a new policy resource `audit_log`, owner `create`
(the export request) and `read` (the list, the status, the download) —
EDD §23 gives only the Owner "CRUD all" (the same reasoning as `tenant`,
ADR-0025). OIDC only.

**D5 — filters:** EDD §24 "filterable": `action`, `resource_type`,
`resource_id`, `from` (inclusive), `to` (exclusive), plus the contract's
`page` / `page_size` (≤ 200), newest first. Each entry carries the event
id, its object key (`event_ref`), summary, action, resource, actor (id,
subject, type), payload digest and times.

**D6 — the export worker:** a loop in the audit service, logging in as
`fddp_audit_exporter`, which has **no table privilege** and calls only
migration `0036`'s definer functions (the ADR-0020 pattern): claim the
next pending job (or one stuck for 10 minutes), read that job's tenant's
rows oldest first (the tenant comes from the stored job, never from the
caller), finish or fail it, list and mark expired jobs. The file is
`exports/<tenant>/<job>.jsonl` in the audit bucket, at most 100,000 rows;
it is deleted after 7 days. Requesting an export writes
`audit_export.created` (FR-11).

| Operation | Behaviour |
|---|---|
| `GET /v1/audit-log` | filters and paging; 400 for an unknown or bad parameter |
| `POST /v1/export/audit-log` | optional body with the same filters; `from` defaults to 365 days before `to`, `to` to now; at most 366 days; 202 `ExportJob` (pending) |
| `GET /v1/export/audit-log/{job_id}` | status (pending, running, completed, failed, expired), row count, times, error code |
| `GET /v1/export/audit-log/{job_id}/download` | the file (`application/x-ndjson`, streamed through the gateway; object storage stays private); 409 until completed or when failed; 410 after it expired |

Another workspace's or a missing job is one 404.

**Migration `0036`.** The two logins (fail-closed); table
`audit_exports` with row-level security; the reader's grants (SELECT on
`audit_log_pointers` and `tenants`, SELECT and INSERT on `audit_exports`,
INSERT on `audit_outbox`) and 0026's restrictive tenant-assertion policy
for it on those four tables; the six definer functions, `EXECUTE` for the
exporter only; a newest-first index on the pointers. Self-checked.

**D7 — naming and evidence:** Task 36, this ADR, migration `0036`,
package r60, checklist `Task_36_Audit_log.md`, check `db-0036-audit-log`,
CI step `auditlog-e2e` (the real relay, Kafka, sink, API, worker and
MinIO).

## Consequences

- A workspace owner can read and filter the audit trail and hand a
  compliance reviewer a year's export as a file.
- Not included: a dashboard screen for the audit log, other formats than
  JSON Lines, fetching an entry's full payload from object storage, other
  roles than the owner, the usage endpoint (Task 37).

### Deployment order

1. Apply `0036` as a superuser after `0017` and `0026`; set the
   `fddp_audit_reader` and `fddp_audit_exporter` passwords out of band.
2. The audit service with `AUDIT_API_ENABLED` and `AUDIT_EXPORT_ENABLED`
   (and their logins, `OIDC_*`, the object storage settings); the existing
   relay and sink are unchanged.
3. The gateway (`ASSERTION_LOGINS` includes `audit-service=fddp_audit_reader`
   by default) and Envoy with the `audit-service` cluster.

## Alternatives considered

- **Return the file from the export request:** simpler, but against the
  EDD's asynchronous job and slow for a year of entries.
- **A presigned object-storage link:** no streaming through the gateway,
  but it would expose object storage to clients.
- **Serve reads from the RBAC service:** it already has the API wiring,
  but the EDD puts audit data in the audit service.

## Verification

Checklist `Task_36_Audit_log.md` (T36-01…T36-13).
