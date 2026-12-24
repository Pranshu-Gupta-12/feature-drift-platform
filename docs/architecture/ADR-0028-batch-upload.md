# ADR-0028: Batch upload of predictions

**Status:** **Accepted** (owner, 2026-12-23, Task 38 T38-01); Task 38 is
**complete** (owner, 2026-12-23, T38-15). Migration `0038` is approved for
deployment (T38-14). Evidence: run #63 (541 rows, 0 FAIL). The owner decided B1 ("Our own
storage") on 2026-12-23; the rest follows what is already decided (EDD,
ADR-0012, ADR-0013, ADR-0015, ADR-0020); scope note
`FDDP_Next\BATCH_UPLOAD_SCOPE.md`.
**Date:** 2026-12-23
**Scope:** `apps/ingestion-service` (API and worker); the contract
(`registerBatchUpload`, new `createBatchUploadFile` and `getBatchUpload`);
migration `0038`; the API Gateway's route table and Envoy routes.
**Amends:** ADR-0012 (one login, one table), ADR-0013 (41 built operations),
ADR-0018 F7 (batch upload was left as its own later task).
**Amended by:** ADR-0033 (Task 39E): signed-in people may use the
three operations too, and a job names where its rows are archived.
**Related:** EDD §13.1, §17.2 (`predictions.raw`), §24; ADR-0020 (worker
definer functions); ADR-0027 (usage counts events).

## Context

The contract let a customer name a batch file, but not upload one or see
the result, and the operation answered 501.

## Decision

**B1 — files go to the platform's own object storage** (owner), in their
own bucket, through a link that is signed for one object and one exact size
and expires after 15 minutes. No customer cloud credential is ever stored,
and the platform never fetches an address a customer supplies.

**B2 — three operations**, API key with scope `ingest`, as for predictions:
get a link, register the file, read the job. A pointer is accepted only
inside the caller's own upload area; another workspace's pointer gets the
same 400 as an invented one, another workspace's job the same 404 as a
missing one.

**B3 — the same rules as single predictions.** Every row passes the
validation of `POST /v1/predictions` and becomes the same event on the same
topic with the same partition key, so drift, alerts, the archive and usage
need no change. Rows get the time they are processed.

**B4 — the file is checked before it is sent.** Wrong columns, an
unreadable file, too many rows or a changed file fail the job with nothing
sent. After that, a bad row is counted and skipped. If a file proves
damaged further on, the rows already sent stay sent and the job fails.

**B5 — at least once, one block at most twice.** Rows are sent in blocks of
500 and progress is saved after each block. An event's id is derived from
the job and the row number. If a worker dies between sending a block and
saving it, that block is sent again with the same ids.

**B6 — one worker at a time per file.** Claiming a job gives a new attempt
number, and only the current attempt can save progress or finish. A silent
worker loses the job after a lease (2 minutes); a job whose worker
disappears 5 times without progress fails as `worker_lost`.

**B7 — nothing sensitive is kept.** The job stores column names and
reasons, never values; logs hold neither values nor links. A file is
deleted when its job ends, and any upload after 7 days.

**B8 — limits** (configurable): 100 MiB, 1,000,000 rows, 10 unfinished
files per workspace; the unpacked size of a Parquet file is bounded too.

**B9 — migration `0038`:** the table `batch_upload_jobs` (row-level
security and the tenant assertion); `fddp_ingestion` may read its tenant's
jobs and insert the columns that describe a file; the new login
`fddp_batch_upload` has no table privilege, only four definer functions. It
fails closed on an unsafe login and checks itself.

**B10 — tests and records:** Task 38, checklist `Task_38_Batch_upload.md`,
database check `db-0038-batch-upload`, CI step `batch-upload-e2e`.

## Consequences

- After a crash the usage count can include up to one block twice.
- The object store must be reachable by customers at
  `BATCH_UPLOAD_S3_PUBLIC_ENDPOINT`, over TLS in production.
- An upload link is a credential for one file until it expires.
- Not included: labels in bulk, a dashboard screen, own timestamps,
  customers' own buckets.

## Deployment order

1. Apply `0038` as a superuser (after `0024` and `0026`) and set the
   password of `fddp_batch_upload`.
2. Deploy the ingestion service with `BATCH_UPLOAD_ENABLED`, and one more
   instance (or the same one) with `BATCH_UPLOAD_WORKER_ENABLED`; its
   object-storage credentials need only the upload bucket.
3. Deploy the gateway and Envoy (routes).
