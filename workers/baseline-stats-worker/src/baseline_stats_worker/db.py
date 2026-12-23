"""Database access as ``fddp_baseline_stats`` (migrations 0022, 0031, 0040).

The login has no table privilege (Task 30, ADR-0020): it only executes
SECURITY DEFINER functions.

* Discovery: ``list_baselines_pending_stats(limit)`` (0022).
* ``baseline_stats_schema``, ``baseline_stats_done`` and
  ``baseline_stats_failed`` (0031) act on one pending baseline of the given
  tenant; they never read ``app.tenant_id``.
* Writes are conditional on ``stats_status = 'pending'``: two workers
  racing on one baseline cannot overwrite each other, and a baseline is
  never recomputed once ready or failed.
* Rolling baselines (Task 39B, 0040) have their own functions:
  ``rolling_baselines_pending`` lists the due windows, and a write only
  succeeds for the window that is still due, so an older window never
  replaces a newer one. A refresh replaces the statistics in one update; a
  failed one leaves them as they are.
"""

from __future__ import annotations

import json
from dataclasses import dataclass
from datetime import date
from typing import Any, Protocol

import psycopg


class TransientDBError(Exception):
    """The database could not be reached or a statement failed; retry later."""


@dataclass(frozen=True)
class Pending:
    tenant_id: str
    baseline_id: str
    model_version_id: str
    reference_pointer: str | None


@dataclass(frozen=True)
class RollingWindow:
    """One due window of a rolling baseline: UTC days, both inclusive."""

    tenant_id: str
    baseline_id: str
    model_version_id: str
    first: date
    last: date


class Store(Protocol):
    def list_pending(self, limit: int) -> list[Pending]: ...
    def feature_schema(self, p: Pending) -> Any | None: ...
    def mark_ready(self, p: Pending, stats_json: str, skipped: dict[str, str]) -> bool: ...
    def mark_failed(self, p: Pending, error: str) -> bool: ...
    def list_rolling(self, limit: int) -> list[RollingWindow]: ...
    def rolling_schema(self, w: RollingWindow) -> Any | None: ...
    def rolling_done(self, w: RollingWindow, data_days: int, stats_json: str,
                     skipped: dict[str, str]) -> bool: ...
    def rolling_failed(self, w: RollingWindow, error: str) -> bool: ...


_LIST = """
SELECT tenant_id::text, id::text, model_version_id::text, reference_pointer
  FROM list_baselines_pending_stats(%s)"""

_SCHEMA = "SELECT baseline_stats_schema(%s::uuid, %s::uuid)"

_READY = "SELECT baseline_stats_done(%s::uuid, %s::uuid, %s::jsonb, %s::jsonb)"

_FAILED = "SELECT baseline_stats_failed(%s::uuid, %s::uuid, %s)"

_ROLLING_LIST = """
SELECT tenant_id::text, id::text, model_version_id::text, window_from, window_to
  FROM rolling_baselines_pending(%s)"""

_ROLLING_SCHEMA = "SELECT rolling_baseline_schema(%s::uuid, %s::uuid)"

_ROLLING_DONE = """
SELECT rolling_baseline_done(%s::uuid, %s::uuid, %s::date, %s::integer, %s::jsonb, %s::jsonb)"""

_ROLLING_FAILED = "SELECT rolling_baseline_failed(%s::uuid, %s::uuid, %s::date, %s)"


class PgStore:
    def __init__(self, conninfo: dict[str, Any]):
        self._conninfo = conninfo
        self._conn: psycopg.Connection | None = None

    def _connection(self) -> psycopg.Connection:
        if self._conn is None or self._conn.closed:
            try:
                self._conn = psycopg.connect(**self._conninfo)
            except psycopg.Error as e:
                raise TransientDBError(f"connect: {type(e).__name__}") from None
        return self._conn

    def close(self) -> None:
        if self._conn is not None and not self._conn.closed:
            self._conn.close()

    def _run(self, sql: str, params: tuple) -> list[tuple]:
        conn = self._connection()
        try:
            with conn.transaction():
                with conn.cursor() as cur:
                    cur.execute(sql, params)
                    return cur.fetchall()
        except psycopg.OperationalError as e:
            self.close()
            raise TransientDBError(f"{type(e).__name__}") from None
        except psycopg.Error as e:
            raise TransientDBError(f"{type(e).__name__}: {e.sqlstate}") from None

    def list_pending(self, limit: int) -> list[Pending]:
        rows = self._run(_LIST, (limit,))
        return [Pending(*r) for r in rows]

    def feature_schema(self, p: Pending) -> Any | None:
        rows = self._run(_SCHEMA, (p.tenant_id, p.baseline_id))
        return rows[0][0] if rows else None

    def mark_ready(self, p: Pending, stats_json: str, skipped: dict[str, str]) -> bool:
        skipped_json = json.dumps(skipped, sort_keys=True) if skipped else None
        rows = self._run(_READY, (p.tenant_id, p.baseline_id, stats_json, skipped_json))
        return bool(rows and rows[0][0])

    def mark_failed(self, p: Pending, error: str) -> bool:
        rows = self._run(_FAILED, (p.tenant_id, p.baseline_id, error[:1024]))
        return bool(rows and rows[0][0])

    def list_rolling(self, limit: int) -> list[RollingWindow]:
        return [RollingWindow(*r) for r in self._run(_ROLLING_LIST, (limit,))]

    def rolling_schema(self, w: RollingWindow) -> Any | None:
        rows = self._run(_ROLLING_SCHEMA, (w.tenant_id, w.baseline_id))
        return rows[0][0] if rows else None

    def rolling_done(self, w: RollingWindow, data_days: int, stats_json: str,
                     skipped: dict[str, str]) -> bool:
        skipped_json = json.dumps(skipped, sort_keys=True) if skipped else None
        rows = self._run(_ROLLING_DONE,
                         (w.tenant_id, w.baseline_id, w.last, data_days, stats_json, skipped_json))
        return bool(rows and rows[0][0])

    def rolling_failed(self, w: RollingWindow, error: str) -> bool:
        rows = self._run(_ROLLING_FAILED, (w.tenant_id, w.baseline_id, w.last, error[:1024]))
        return bool(rows and rows[0][0])
