# workers/baseline-stats-worker

**Status:** Implemented (r8). See
[ADR-0010](../../docs/architecture/ADR-0010-baseline-stats-worker.md) for
why this worker exists and the decisions behind it.

**Purpose:** fills `baselines.computed_stats`, so the
stream worker (ADR-0003 §7) can compute drift. Until r8 nothing filled it
and every window was skipped with `no_baseline`.

```text
baseline-service (Task 14) creates a baseline: stats_status = pending
  → baseline-stats-worker reads the raw archive (Task 13 Parquet, MinIO/S3)
  → computed_stats (drift-engine format 1), stats_status = ready
  → stream worker (Task 16) computes drift against it
```

## What it does

1. Every `STATS_POLL_INTERVAL` it calls
   `list_baselines_pending_stats(STATS_BATCH_SIZE)` (migration 0022): the
   oldest pending static baselines of active tenants.
2. For each one, inside `SET LOCAL app.tenant_id = <tenant>` (RLS applies),
   it reads the model version's `feature_schema`.
3. It resolves `reference_pointer` to an archive prefix. The pointer must
   name `ARCHIVE_BUCKET` and start with `tenant_id=<the baseline's
   tenant>/`; anything else fails the baseline without reading.
4. It lists the `.parquet` files under the prefix in key order and reads
   them in that order, rows in file order, keeping only rows whose
   `tenant_id` and `model_version_id` are the baseline's, and dropping
   duplicates by `(kafka_partition, kafka_offset)`. It stops after
   `STATS_MAX_ROWS` rows (default and maximum 1,000,000).
5. It builds statistics with `packages/drift-engine`:
   - `number`: a histogram with ten equal-frequency bins (deciles of the
     finite values; equal deciles are merged; the top edge is the next
     float above the maximum). NaN is excluded; ±Inf land in the outer
     bins.
   - `string`: category counts. `boolean`: counts of `true` / `false`.
   - `number-array`: skipped (`stats_skipped`), as are features with no
     values or more than 10,000 categories.
6. It writes `computed_stats`, `stats_skipped` and `stats_status = ready`,
   or `stats_status = failed` with `stats_error`. Both writes are
   conditional on the baseline still being `pending`.

The output is deterministic: the same archive gives byte-identical JSON
(keys sorted, no whitespace). The tests pin a golden output and check the
one-million-row cap with 1,000,001 rows.

## Rolling baselines (Task 39B, ADR-0030; complete, owner 2026-12-24)

Each pass then takes the due windows of rolling baselines
(`rolling_baselines_pending`, migration `0040`): new ones at once, the others
after the nightly batch has marked them due. The rows come from
`tenant_id=<t>/date=<day>/` for exactly the window's days, this model version
only. Over `STATS_MAX_ROWS` every day with data gets the same share, spread
evenly over the day (`window.py`); the result depends only on the files. The
statistics have the same format and rules as above. They replace the old ones
in one update, and only if that window is still due. A failed refresh keeps
the old statistics and is tried again after the next night; so is a failed
first computation. A worker killed at any point leaves the old statistics
whole and the window due.

## Outcomes

| Situation | Result |
|---|---|
| Statistics computed | `ready` |
| Pointer outside the tenant's prefix, another bucket, or malformed | `failed` |
| No archive files, no rows of the model version, no usable feature | `failed` |
| A file is not a readable archive file | `failed` |
| Object storage or database unreachable | stays `pending`, retried next poll |

A failed static baseline is never retried; create a new baseline after fixing the
cause. Logs name baselines by id only, never feature values or credentials.

## Database role

Runs as `fddp_baseline_stats` (migrations 0022, 0031): since Task 30
(ADR-0020; complete, owner 2026-12-20) it has no table or column privilege and
executes only `list_baselines_pending_stats`, `baseline_stats_schema`,
`baseline_stats_done` and `baseline_stats_failed`, which act on one
pending baseline of the given tenant, and (Task 39B, `0040`)
`rolling_baselines_pending`, `rolling_baseline_schema`,
`rolling_baseline_done` and `rolling_baseline_failed` for a due window. No password is set by the
migration; set it out of band (`packages/db-schema/README.md`).

## Configuration

| Variable | Default | Notes |
|---|---|---|
| `POSTGRES_HOST` / `POSTGRES_PORT` / `POSTGRES_DB` | `localhost` / `5432` / `fddp` | |
| `POSTGRES_USER` | `fddp_baseline_stats` | |
| `POSTGRES_PASSWORD` | — **required** | never logged |
| `POSTGRES_SSLMODE` | `prefer` | libpq sslmode |
| `ARCHIVE_S3_ENDPOINT` | *(AWS default)* | e.g. `http://localhost:9000` for MinIO; no user info, path or query |
| `ARCHIVE_S3_REGION` | `us-east-1` | |
| `ARCHIVE_BUCKET` | `fddp-raw-predictions` | the archival worker's bucket |
| `ARCHIVE_S3_ACCESS_KEY_ID` / `ARCHIVE_S3_SECRET_ACCESS_KEY` | — **required** | read-only access is enough; never logged |
| `STATS_POLL_INTERVAL` | `30s` | `1s`–`60m` (`ms`, `s` or `m`) |
| `STATS_BATCH_SIZE` | `20` | 1–100 baselines per poll |
| `STATS_MAX_ROWS` | `1000000` | 1–1,000,000 |

## Running

```bash
pip install ../../packages/drift-engine .
python -m baseline_stats_worker          # poll until SIGINT/SIGTERM
python -m baseline_stats_worker --once   # one pass; exit 3 if any baseline must be retried
```

`fddp-drift-engine` is not listed as a dependency in `pyproject.toml` on
purpose: it is not on PyPI, and listing it would let pip fetch a
same-named public package. Install it from `packages/drift-engine` first.

## Tests

```bash
pip install ../../packages/drift-engine ".[test]"
pytest
```

Unit tests need no services. `tests/test_db_integration.py` runs against a
real PostgreSQL with all migrations applied when `TEST_POSTGRES_OWNER_DSN`
is set (as the Tasks 0–18 acceptance job does); it connects as the real
`fddp_baseline_stats` role.
