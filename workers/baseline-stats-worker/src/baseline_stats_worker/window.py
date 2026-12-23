"""The rows of a rolling baseline's window (Task 39B, ADR-0030).

The window is a run of complete UTC days of the tenant's own archive
(``tenant_id=<tenant>/date=<day>/``). When it holds more rows than the
worker may use, every day that has data gets the same share, taken evenly
across that day's rows: neither one day nor the first hours of each day may
stand for the whole window. The selection depends only on the files, so the
same archive gives the same statistics.
"""

from __future__ import annotations

from collections.abc import Iterator
from dataclasses import dataclass
from datetime import date, timedelta
from typing import Any

from .archive import ArchiveReader
from .pointer import ArchivePrefix, is_uuid
from .stats import StatsError


@dataclass(frozen=True)
class DayRows:
    day: date
    files: list[str]
    total: int  # rows of the model version


def scan(reader: ArchiveReader, bucket: str, tenant_id: str, model_version_id: str,
         first: date, last: date) -> list[DayRows]:
    """The window's days that hold rows of the model version, oldest first."""
    tenant = tenant_id.lower()
    if not is_uuid(tenant):
        raise StatsError("baseline tenant id is not a UUID")
    out = []
    day = first
    while day <= last:
        files = reader.list_files(ArchivePrefix(bucket, f"tenant_id={tenant}/date={day.isoformat()}/"))
        total = reader.count(files, tenant, model_version_id.lower())
        if total:
            out.append(DayRows(day, files, total))
        day += timedelta(days=1)
    return out


def rows(reader: ArchiveReader, days: list[DayRows], tenant_id: str, model_version_id: str,
         max_rows: int) -> Iterator[dict[str, Any]]:
    """The version's rows of the scanned days, at most ``max_rows`` in all."""
    if not days:
        return
    tenant, version = tenant_id.lower(), model_version_id.lower()
    share = max(1, max_rows // len(days))
    for d in days:
        take = min(share, d.total)
        i = 0
        for row in reader.rows(d.files):
            if (str(row.get("tenant_id", "")).lower() != tenant
                    or str(row.get("model_version_id", "")).lower() != version):
                continue
            # exactly `take` of the day's `total` rows, evenly spaced
            if (i + 1) * take // d.total > i * take // d.total:
                yield row
            i += 1
