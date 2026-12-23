# ADR-0010: Baseline Statistics Are Produced by a Separate Python Worker (`workers/baseline-stats-worker`)

**Status:** Accepted (owner, 2026-12-10, review pack row T14-18).
Proposed in r8 (2026-12-09).
**Date:** r8 (Tasks 0–18 acceptance, gap #20)
**Deciders:** Platform owner (decided the options below on 2026-12-09),
Lead Architect (proposed options)

> **Amended by [ADR-0030](ADR-0030-rolling-baselines-and-regression-metrics.md)
> (Task 39B):** the worker also computes rolling baselines, and a
> failed rolling one is tried again.

## Context

Task 14 creates baselines with `computed_stats = NULL`, and nothing in
the platform fills it. The stream worker (ADR-0003 §7) skips every window
whose model version has no baseline with statistics (`no_baseline`), so
no drift metric, alert or notification is produced end to end from real
predictions. The Task 20 scope proposal recorded this as limitation B-4.

EDD §19 places "baseline recomputation" in the batch pool (Phase 4), and
`workers/batch-worker` is still an empty scaffold. EDD §25 lists no
statistics worker, and `tools/verify-structure.sh` enforces §25.

## Decision

The owner chose, on 2026-12-09:

1. **A new Python worker at `workers/baseline-stats-worker/`** that reuses
   `packages/drift-engine`, so the statistics are written in exactly the
   format the stream worker's bridge parses (drift-engine baseline format
   version 1). Not part of `batch-worker` (Go, Phase 4, would have to
   re-implement the histogram format) and not inside `baseline-service`
   (API requests stay fast; no object-storage access from the API).
2. **Polling**: the worker finds `stats_status = 'pending'` baselines
   through the narrow SECURITY DEFINER function
   `list_baselines_pending_stats(limit)` (migration 0022, the 0015
   pattern), as its own least-privileged role `fddp_baseline_stats`. No
   new Kafka topic or event contract.
3. **Numeric bins**: ten equal-frequency bins (deciles of the baseline's
   finite values; equal deciles merged; the top edge just above the
   maximum). Categorical and boolean features are category counts.
4. **`number-array` features are skipped** and recorded in
   `baselines.stats_skipped` with the reason. (`computed_stats` itself
   allows no extra keys in format version 1, so the reason lives in its own
   column.)
5. **At most 1,000,000 rows per baseline**, taken in a fixed order (files
   by key, rows in file order, duplicates by Kafka partition/offset
   dropped), so the result is deterministic.
6. **Failures are visible and final**: migration 0022 adds `stats_status`
   (`pending` | `ready` | `failed`) and `stats_error`; a failed baseline
   is not retried. Transient storage or database outages leave it
   `pending`. The baseline API returns the three new fields (OpenAPI
   `Baseline`, read-only).

Tenant isolation: the worker reads a baseline's `reference_pointer` only
when it names the raw-archive bucket and lies inside
`tenant_id=<the baseline's tenant>/`; it additionally ignores any row
whose `tenant_id` or `model_version_id` differs from the baseline's. All
reads and writes of baselines run under `SET LOCAL app.tenant_id`, so the
0013 RLS policy applies; the role can update only the three statistics
columns.

## Consequences

- §25's tree gains `workers/baseline-stats-worker/`, and the second
  authorized Python project manifest; `tools/verify-structure.sh` is
  updated minimally to recognize both.
- `.github/workflows/python.yml` lints and tests the worker (installing
  the drift engine from its directory first).
- Baseline recomputation (rolling baselines, re-running a failed
  baseline) stays with the Phase 4 batch pool; a failed baseline is fixed
  by creating a new baseline.
- The stream worker, the alert engine and their tests are unchanged:
  migration 0022's trigger marks any row whose `computed_stats` is
  written directly as `ready`.
