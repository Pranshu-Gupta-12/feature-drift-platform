"""One tenant-day: read the archive, recompute, write (no Temporal here)."""

from __future__ import annotations

import re
from dataclasses import dataclass
from typing import Any, Protocol

from .compute import InvalidData, MetricRow, compute_window, load_baseline
from .model import DayRequest, DayResult
from .windows import RESOLUTIONS, group

DAY = re.compile(r"^\d{4}-\d{2}-\d{2}$")
UUID = re.compile(r"^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$")
# Bounds memory: one tenant-day of one model version is held in memory.
MAX_EVENTS_PER_DAY = 2_000_000


class Baselines(Protocol):
    def latest_baseline(self, tenant_id: str, model_version_id: str) -> tuple[str, Any] | None: ...


class Writer(Protocol):
    def write_day(self, tenant_id: str, model_version_id: str, rows_5m: Any, rollups: Any) -> None: ...


class Archive(Protocol):
    def day_files(self, tenant_id: str, day: str) -> list[str]: ...
    def rows(self, tenant_id: str, files: list[str]) -> Any: ...


@dataclass
class Deps:
    oltp: Baselines
    metrics: Writer
    archive: Archive


def validate(req: DayRequest) -> None:
    if not UUID.match(req.tenant_id) or not UUID.match(req.model_version_id) or not DAY.match(req.day):
        raise InvalidData("tenant, model version or day is malformed")


def run_tenant_day(deps: Deps, req: DayRequest) -> DayResult:
    validate(req)
    files = deps.archive.day_files(req.tenant_id, req.day)
    if not files:
        return DayResult(status="no_data")
    found = deps.oltp.latest_baseline(req.tenant_id, req.model_version_id)
    if found is None:
        return DayResult(status="no_baseline")
    baseline = load_baseline(found[1])

    def limited():
        n = 0
        for row in deps.archive.rows(req.tenant_id, files):
            n += 1
            if n > MAX_EVENTS_PER_DAY:
                raise InvalidData(f"more than {MAX_EVENTS_PER_DAY} archived events in one day")
            yield row

    grouped = group(limited(), req.model_version_id)
    if grouped.events == 0:
        return DayResult(status="no_data", duplicates=grouped.duplicates)

    rows_5m: list[tuple[int, MetricRow]] = []
    for start in sorted(grouped.windows["5m"]):
        for r in compute_window(baseline, grouped.windows["5m"][start]):
            rows_5m.append((start, r))
    rollups: list[tuple[str, int, int, MetricRow]] = []
    for res in ("1h", "1d"):
        for start in sorted(grouped.windows[res]):
            for r in compute_window(baseline, grouped.windows[res][start]):
                rollups.append((res, start, RESOLUTIONS[res], r))

    deps.metrics.write_day(req.tenant_id, req.model_version_id, rows_5m, rollups)
    return DayResult(
        status="done", events=grouped.events, duplicates=grouped.duplicates, rows_5m=len(rows_5m),
        rows_1h=sum(1 for x in rollups if x[0] == "1h"), rows_1d=sum(1 for x in rollups if x[0] == "1d"),
    )
