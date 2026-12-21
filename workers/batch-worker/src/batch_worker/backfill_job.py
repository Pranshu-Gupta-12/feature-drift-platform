"""One day of a reprocess job (Task 28, ADR-0018): no Temporal here.

A reprocess job recomputes the data-drift metrics of a range of UTC days from
the raw archive against the baseline the job names (owner decision F1), the
same way ``TenantDay`` does with the newest baseline, and writes them apart
from the live series (``drift_metrics_reprocess``, timeseries/0008, F2).
Hourly and daily windows for every day; 5-minute windows only for days
inside the 5-minute purge horizon (older ones would be purged at once).
"""

from __future__ import annotations

import re
from dataclasses import dataclass
from datetime import date, timedelta
from typing import Any, Protocol

from .compute import InvalidData, compute_window, load_baseline
from .job import DAY, MAX_EVENTS_PER_DAY, UUID
from .model import DayResult
from .windows import group

ERROR_CODE = re.compile(r"^[a-z_]{1,40}$")


class DayRefused(InvalidData):
    """Permanent, with a short error code recorded on the job (no tenant data)."""

    def __init__(self, code: str, message: str):
        super().__init__(message)
        self.code = code if ERROR_CODE.match(code) else "invalid_data"


@dataclass(frozen=True)
class JobInputs:
    tenant_id: str
    model_version_id: str
    baseline_id: str
    computed_stats: Any  # None when the baseline is gone or no longer the version's
    from_day: str
    to_day: str
    days_done: int
    status: str
    cancel_requested: bool
    raw_archive_days: int | None


# One stored row: (feature, metric, resolution, window start in Unix seconds, value, sample count).
ReprocessRow = tuple[str, str, str, int, float, int]


class JobsStore(Protocol):
    def job_inputs(self, job_id: str) -> JobInputs | None: ...


class ReprocessWriter(Protocol):
    def replace_day(self, inputs: JobInputs, job_id: str, day: str, rows: list[ReprocessRow]) -> None: ...


class Archive(Protocol):
    def day_files(self, tenant_id: str, day: str) -> list[str]: ...
    def rows(self, tenant_id: str, files: list[str]) -> Any: ...


@dataclass
class BackfillDeps:
    jobs: JobsStore
    metrics: ReprocessWriter
    archive: Archive


def day_list(from_day: str, to_day: str) -> list[str]:
    """The job's UTC days, inclusive."""
    first, last = date.fromisoformat(from_day), date.fromisoformat(to_day)
    if last < first or (last - first).days > 365:
        raise DayRefused("invalid_range", "the job's range is invalid")
    return [(first + timedelta(days=i)).isoformat() for i in range((last - first).days + 1)]


def includes_5m(day: str, today: date, horizon_days: int) -> bool:
    """5-minute windows only for days the purge would keep."""
    return (today - date.fromisoformat(day)).days < horizon_days


def run_backfill_day(deps: BackfillDeps, job_id: str, day: str, include_5m: bool) -> DayResult:
    if not UUID.match(job_id) or not DAY.match(day):
        raise DayRefused("invalid_request", "job or day is malformed")
    inputs = deps.jobs.job_inputs(job_id)
    if inputs is None:
        raise DayRefused("job_missing", "the job does not exist")
    if inputs.status != "running":
        return DayResult(status="not_running")
    if day not in day_list(inputs.from_day, inputs.to_day):
        raise DayRefused("invalid_request", "the day is outside the job's range")
    if inputs.computed_stats is None:
        raise DayRefused("baseline_unusable", "the job's baseline has no statistics")
    try:
        baseline = load_baseline(inputs.computed_stats)
    except InvalidData:
        raise DayRefused("baseline_unusable", "the job's baseline statistics are malformed") from None

    files = deps.archive.day_files(inputs.tenant_id, day)
    if not files:
        deps.metrics.replace_day(inputs, job_id, day, [])  # a re-run leaves nothing stale
        return DayResult(status="no_data")

    def limited():
        n = 0
        for row in deps.archive.rows(inputs.tenant_id, files):
            n += 1
            if n > MAX_EVENTS_PER_DAY:
                raise DayRefused("too_many_events", f"more than {MAX_EVENTS_PER_DAY} archived events in one day")
            yield row

    resolutions = ("5m", "1h", "1d") if include_5m else ("1h", "1d")
    grouped = group(limited(), inputs.model_version_id, resolutions)
    rows: list[ReprocessRow] = []
    counts = {r: 0 for r in ("5m", "1h", "1d")}
    for res in resolutions:
        for start in sorted(grouped.windows[res]):
            for r in compute_window(baseline, grouped.windows[res][start]):
                rows.append((r.feature_name, r.metric_type, res, start, r.value, r.sample_count))
                counts[res] += 1
    deps.metrics.replace_day(inputs, job_id, day, rows)
    return DayResult(status="done" if grouped.events else "no_data", events=grouped.events,
                     duplicates=grouped.duplicates, rows_5m=counts["5m"], rows_1h=counts["1h"], rows_1d=counts["1d"])
