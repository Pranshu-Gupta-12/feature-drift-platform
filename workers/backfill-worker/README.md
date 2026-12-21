# workers/backfill-worker

**Status:** No code here. The backfill pool is the batch worker's
`backfill-worker` mode (Task 28, owner decision F4,
[ADR-0018](../../docs/architecture/ADR-0018-backfill-reprocessing.md)):
the same Python package as [`workers/batch-worker`](../batch-worker/README.md),
run as its own process on its own Temporal task queue (`fddp-backfill`)
with its own logins (`fddp_backfill`, `fddp_metrics_backfill`).

**Purpose (EDD §14, §18, §19, FR-15):** tenant-triggered reprocessing of
historical predictions against a new baseline, read from the object-storage
archive, in a separate pool with its own limits so a large backfill never
starves the nightly batch or the stream. Jobs are created through the model
registry (`POST /v1/models/{id}/versions/{version_id}/reprocess`).

The folder is kept so the repository layout (EDD §34) and its structure
check stay unchanged.
