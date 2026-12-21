# ADR-0002: Raw Prediction Archival Runs as a Separate Worker (`workers/archival-worker`)

**Status:** Accepted
**Date:** Phase 1, Task 13
**Deciders:** Platform owner (approved), Lead Architect (proposed options)

## Context

EDD §33 (Phase 1) requires "raw archival to Object Storage", and §14
shows `predictions.raw` → "Raw archive to Object Storage (Parquet,
partitioned by date/tenant)". The EDD describes *who* archives
inconsistently:

- §11 and §13.1 show the Ingestion Service writing to object storage
  directly ("async raw archive (fire-and-forget, buffered)").
- §14 and §17.2 show archival downstream of Kafka — §17.2 names
  "Archival Workers (consumer group: archive)" reading `predictions.raw`.

Yet §25 (folder structure), §12 (components) and §18 (worker pools) list
no archival worker, and `tools/verify-structure.sh` enforces §25.

## Decision

Raw archival is a **separate worker at `workers/archival-worker/`**:

- It consumes `predictions.raw` as consumer group `archive` (§17.2) and
  writes Parquet to S3-compatible object storage (§14, §15, §27.3).
- It is **not** part of `apps/ingestion-service`. Ingestion stays
  stateless and limited to validate-and-publish (§12); its HTTP 202 is
  returned only after Kafka durably acknowledges the event (Task 12), so
  Kafka — not a fire-and-forget side write that could lose acknowledged
  data — is the durability point the archive reads from.
- It belongs under `workers/` because it is an asynchronous Kafka
  consumer with no API, like the other workers (§18 principles:
  stateless, idempotent, at-least-once).
- Task 12 (`apps/ingestion-service`) is unchanged.

## Consequences

- §25's tree gains one directory, `workers/archival-worker/`;
  `tools/verify-structure.sh` is updated minimally to recognize it.
- The worker keeps its own generated protobuf code (same contract, same
  generation approach) rather than importing from an app module, so
  §25's module-boundary rule is preserved.
- §11/§13.1's "Ing → Obj" arrow is superseded by this ADR; §14/§17.2 are
  the governing description of archival.
