"""Database access: OLTP as fddp_batch, TimescaleDB as fddp_metrics_batch.

Both logins work like the other workers' (ADR-0015 leaves workers on
``app.tenant_id``): every tenant read and write runs in one transaction with
``set_config('app.tenant_id', <tenant>, true)``. The metrics side has no
table privilege and writes only through the timeseries/0006 functions.
"""

from __future__ import annotations

import json
from collections.abc import Iterable, Iterator, Mapping
from contextlib import contextmanager
from datetime import UTC, date, datetime, time
from typing import Any

import psycopg

from .compute import MetricRow

# The stream worker's baseline selection (workers/stream-worker,
# baseline_store.go): the newest baseline of the model version with
# computed statistics, ties broken by id.
LATEST_BASELINE = """
SELECT id::text, computed_stats
  FROM baselines
 WHERE tenant_id = %s::uuid
   AND model_version_id = %s::uuid
   AND computed_stats IS NOT NULL
 ORDER BY created_at DESC, id DESC
 LIMIT 1"""


class TransientDBError(Exception):
    """The database could not be reached; retry later."""


def _transient(e: Exception) -> TransientDBError:
    return TransientDBError(f"database unavailable ({type(e).__name__})")


class OLTPStore:
    def __init__(self, conninfo: dict[str, Any]):
        self._conninfo = conninfo

    def _connect(self) -> psycopg.Connection:
        try:
            return psycopg.connect(**self._conninfo)
        except psycopg.OperationalError as e:
            raise _transient(e) from None

    def list_targets(self) -> list[tuple[str, str]]:
        with self._connect() as conn:
            cur = conn.execute("SELECT tenant_id::text, model_version_id::text FROM list_batch_targets()")
            return [(t, v) for t, v in cur.fetchall()]

    def list_concept_targets(self) -> list[tuple[str, str, str, Any]]:
        """(tenant, model, model version, performance_spec) of active tenants
        (0028, Task 27)."""
        with self._connect() as conn:
            cur = conn.execute("SELECT tenant_id::text, model_id::text, model_version_id::text, performance_spec "
                               "FROM list_concept_targets()")
            out = []
            for t, m, v, spec in cur.fetchall():
                out.append((t, m, v, json.loads(spec) if isinstance(spec, str) else spec))
            return out

    def enqueue(self, tenant_id: str, model_version_id: str, label: str, day: str,
                values: Mapping[str, float]) -> bool:
        """Task 29 (0030): queue one target-day for alert evaluation; False
        when the same values were already queued."""
        doc = json.dumps({k: float(values[k]) for k in sorted(values)}, sort_keys=True)
        with self._connect() as conn:
            row = conn.execute("SELECT concept_enqueue(%s::uuid, %s::uuid, %s, %s::date, %s::jsonb)",
                               (tenant_id, model_version_id, label, day, doc)).fetchone()
        return bool(row[0])

    def mark_rolling_due(self, day: str) -> int:
        """Task 39B (0040): the rolling baselines whose window should now end
        with ``day``; 0 when none is behind or the day is not over (UTC)."""
        with self._connect() as conn:
            return int(conn.execute("SELECT rolling_baselines_due(%s::date)", (day,)).fetchone()[0])

    def latest_baseline(self, tenant_id: str, model_version_id: str) -> tuple[str, Any] | None:
        with self._connect() as conn:
            with conn.transaction():
                conn.execute("SELECT set_config('app.tenant_id', %s, true)", (tenant_id,))
                row = conn.execute(LATEST_BASELINE, (tenant_id, model_version_id)).fetchone()
        if row is None:
            return None
        stats = row[1]
        if isinstance(stats, str):
            stats = json.loads(stats)
        return row[0], stats


class MetricsStore:
    def __init__(self, conninfo: dict[str, Any]):
        self._conninfo = conninfo

    def _connect(self) -> psycopg.Connection:
        try:
            return psycopg.connect(**self._conninfo)
        except psycopg.OperationalError as e:
            raise _transient(e) from None

    def write_day(self, tenant_id: str, model_version_id: str,
                  rows_5m: Iterable[tuple[int, MetricRow]],
                  rollups: Iterable[tuple[str, int, int, MetricRow]]) -> None:
        """One transaction: the day's batch 5-min rows and its rollups.

        ``rows_5m`` holds (window start, row); ``rollups`` holds (resolution,
        window start, window length in seconds, row); starts are Unix seconds.
        """
        def ts(sec: int) -> datetime:
            return datetime.fromtimestamp(sec, UTC)

        with self._connect() as conn:
            with conn.transaction():
                conn.execute("SELECT set_config('app.tenant_id', %s, true)", (tenant_id,))
                with conn.cursor() as cur:
                    cur.executemany(
                        "SELECT public.metrics_batch_upsert(%s::uuid, %s::uuid, %s, %s, %s, %s, %s, %s)",
                        [(tenant_id, model_version_id, r.feature_name, r.metric_type, ts(start), ts(start + 300),
                          r.value, r.sample_count) for start, r in rows_5m])
                    cur.executemany(
                        "SELECT public.metrics_rollup_upsert(%s::uuid, %s::uuid, %s, %s, %s, %s, %s, %s, %s)",
                        [(tenant_id, model_version_id, r.feature_name, r.metric_type, res, ts(start),
                          ts(start + length), r.value, r.sample_count) for res, start, length, r in rollups])

    def purge(self, days_5m: int, days_1h: int) -> tuple[int, int]:
        with self._connect() as conn:
            row = conn.execute("SELECT deleted_5m, deleted_1h FROM public.metrics_purge(%s, %s)",
                               (days_5m, days_1h)).fetchone()
        return int(row[0]), int(row[1])


def _midnight(day: str) -> datetime:
    return datetime.combine(date.fromisoformat(day), time(0, 0), UTC)


class ConceptWriter:
    """Concept rows of one tenant inside one transaction (timeseries/0007)."""

    def __init__(self, conn: psycopg.Connection, tenant_id: str):
        self._conn = conn
        self._tenant = tenant_id

    def replace(self, model_version_id: str, label: str, day: str, kind: str,
                values: Mapping[str, tuple[float, int]]) -> None:
        names = sorted(values)
        self._conn.execute(
            "SELECT public.metrics_concept_replace(%s::uuid, %s::uuid, %s, %s, %s, %s, %s, %s)",
            (self._tenant, model_version_id, label, _midnight(day), kind, names,
             [float(values[n][0]) for n in names], [int(values[n][1]) for n in names]))

    def series(self, model_version_id: str, label: str, metric: str, first: str, last: str) -> list[tuple[str, float]]:
        rows = self._conn.execute(
            "SELECT window_start, value FROM public.metrics_concept_series(%s::uuid, %s::uuid, %s, %s, %s, %s)",
            (self._tenant, model_version_id, label, metric, _midnight(first), _midnight(last))).fetchall()
        return [(ws.astimezone(UTC).date().isoformat(), float(v)) for ws, v in rows]


class ConceptStore:
    def __init__(self, metrics: MetricsStore):
        self._metrics = metrics

    @contextmanager
    def session(self, tenant_id: str) -> Iterator[ConceptWriter]:
        """One transaction with app.tenant_id set; commits on success."""
        with self._metrics._connect() as conn:
            with conn.transaction():
                conn.execute("SELECT set_config('app.tenant_id', %s, true)", (tenant_id,))
                yield ConceptWriter(conn, tenant_id)


# ---- Backfill (Task 28, ADR-0018): fddp_backfill / fddp_metrics_backfill ----


class BackfillJobsStore:
    """The job functions of migration 0029 (SECURITY DEFINER, no table privilege)."""

    def __init__(self, conninfo: dict[str, Any]):
        self._conninfo = conninfo

    def _connect(self) -> psycopg.Connection:
        try:
            return psycopg.connect(**self._conninfo)
        except psycopg.OperationalError as e:
            raise _transient(e) from None

    def claim_jobs(self, limit: int) -> list[tuple[str, str, str]]:
        with self._connect() as conn:
            rows = conn.execute("SELECT job_id::text, tenant_id::text, model_version_id::text "
                                "FROM backfill_claim_jobs(%s)", (limit,)).fetchall()
        return [(j, t, v) for j, t, v in rows]

    def running_jobs(self) -> list[tuple[str, str, str]]:
        with self._connect() as conn:
            rows = conn.execute("SELECT job_id::text, tenant_id::text, model_version_id::text "
                                "FROM backfill_running_jobs()").fetchall()
        return [(j, t, v) for j, t, v in rows]

    def job_inputs(self, job_id: str):
        from .backfill_job import JobInputs

        with self._connect() as conn:
            row = conn.execute(
                "SELECT tenant_id::text, model_version_id::text, baseline_id::text, computed_stats, from_day::text, "
                "to_day::text, days_done, status, cancel_requested, raw_archive_days "
                "FROM backfill_job_inputs(%s::uuid)",
                (job_id,)).fetchone()
        if row is None:
            return None
        stats = row[3]
        if isinstance(stats, str):
            stats = json.loads(stats)
        return JobInputs(row[0], row[1], row[2], stats, row[4], row[5], int(row[6]), row[7], bool(row[8]), row[9])

    def progress(self, job_id: str, days_done: int) -> bool | None:
        with self._connect() as conn:
            row = conn.execute("SELECT backfill_job_progress(%s::uuid, %s)", (job_id, days_done)).fetchone()
        return None if row is None or row[0] is None else bool(row[0])

    def finish(self, job_id: str, status: str, error_code: str | None, error_day: str | None, result_days: int) -> bool:
        with self._connect() as conn:
            row = conn.execute("SELECT backfill_job_finish(%s::uuid, %s, %s, %s::date, %s)",
                               (job_id, status, error_code, error_day, result_days)).fetchone()
        return bool(row[0])

    def expired_jobs(self, limit: int) -> list[str]:
        with self._connect() as conn:
            rows = conn.execute("SELECT job_id::text FROM backfill_expired_jobs(%s)", (limit,)).fetchall()
        return [r[0] for r in rows]

    def mark_purged(self, job_ids: list[str]) -> int:
        with self._connect() as conn:
            row = conn.execute("SELECT backfill_mark_purged(%s::uuid[])", (job_ids,)).fetchone()
        return int(row[0])


class ReprocessStore:
    """drift_metrics_reprocess through the timeseries/0008 functions."""

    def __init__(self, metrics: MetricsStore):
        self._metrics = metrics

    def replace_day(self, inputs, job_id: str, day: str, rows) -> None:
        """One transaction with app.tenant_id: the job's rows of that day."""
        with self._metrics._connect() as conn:
            with conn.transaction():
                conn.execute("SELECT set_config('app.tenant_id', %s, true)", (inputs.tenant_id,))
                conn.execute(
                    "SELECT public.metrics_reprocess_replace_day(%s::uuid, %s::uuid, %s::uuid, %s::uuid, %s, "
                    "%s, %s, %s, %s, %s, %s)",
                    (inputs.tenant_id, job_id, inputs.model_version_id, inputs.baseline_id, _midnight(day),
                     [r[0] for r in rows], [r[1] for r in rows], [r[2] for r in rows],
                     [datetime.fromtimestamp(r[3], UTC) for r in rows], [float(r[4]) for r in rows],
                     [int(r[5]) for r in rows]))

    def purge(self, job_ids: list[str]) -> int:
        with self._metrics._connect() as conn:
            row = conn.execute("SELECT public.metrics_reprocess_purge(%s::uuid[])", (job_ids,)).fetchone()
        return int(row[0])


class RepairStore:
    """The job functions of migration 0042 (SECURITY DEFINER, no table privilege)."""

    def __init__(self, conninfo: dict[str, Any]):
        self._conninfo = conninfo

    def _call(self, sql: str, args: tuple[Any, ...]) -> tuple[Any, ...] | None:
        try:
            with psycopg.connect(**self._conninfo) as conn:
                return conn.execute(sql, args).fetchone()
        except psycopg.OperationalError as e:
            raise _transient(e) from None

    def claim(self, stale_seconds: int):
        from .repair_job import Job

        row = self._call("SELECT id::text, tenant_id::text, model_version_id::text, from_day::text, to_day::text, "
                         "target, costs, attempt FROM repair_claim(%s)", (stale_seconds,))
        return None if row is None else Job(*row)

    def inputs(self, job_id: str, attempt: int) -> tuple[Any, Any, int | None] | None:
        """(feature_schema, performance_spec, raw_archive_days); None: the job is lost."""
        return self._call("SELECT feature_schema, performance_spec, raw_archive_days FROM repair_inputs(%s::uuid, %s)",
                          (job_id, attempt))

    def heartbeat(self, job_id: str, attempt: int) -> bool:
        return bool(self._call("SELECT repair_heartbeat(%s::uuid, %s)", (job_id, attempt))[0])

    def finish(self, job_id: str, attempt: int, result: Mapping[str, Any], file: bytes | None) -> bool:
        return bool(self._call("SELECT repair_finish(%s::uuid, %s, %s::jsonb, %s::bytea)",
                               (job_id, attempt, json.dumps(result, allow_nan=False), file))[0])

    def fail(self, job_id: str, attempt: int, code: str) -> bool:
        return bool(self._call("SELECT repair_fail(%s::uuid, %s, %s)", (job_id, attempt, code))[0])

    def purge(self) -> int:
        return int(self._call("SELECT repair_purge()", ())[0])
