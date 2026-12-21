"""Which archive objects a baseline may read.

baseline-service (Task 14) stores ``reference_pointer`` as metadata only:
``s3://<bucket>/<key>``. This worker dereferences it, so it adds its own,
stricter rule (tenant isolation): the pointer must name the configured raw
archive bucket and lie inside the baseline tenant's own prefix,
``tenant_id=<tenant>/`` (the archival worker's layout). Anything else is a
permanent failure, never a read.
"""

from __future__ import annotations

import re
from dataclasses import dataclass

from .stats import StatsError

_UUID = re.compile(r"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")
_SEGMENT_FORBIDDEN = re.compile(r"[\x00-\x20\x7f\\%?#]")


@dataclass(frozen=True)
class ArchivePrefix:
    bucket: str
    key: str  # starts with "tenant_id=<tenant>/"; may name a folder or one object


def is_uuid(s: str) -> bool:
    return bool(_UUID.match(s))


def resolve(pointer: str | None, tenant_id: str, archive_bucket: str) -> ArchivePrefix:
    tenant = (tenant_id or "").lower()
    if not is_uuid(tenant):
        raise StatsError("baseline tenant id is not a UUID")
    if not pointer:
        raise StatsError("reference_pointer is empty")
    if not pointer.startswith("s3://"):
        raise StatsError("reference_pointer is not an s3:// URI")
    rest = pointer[len("s3://"):]
    bucket, sep, key = rest.partition("/")
    if not sep or not key:
        raise StatsError("reference_pointer has no object key")
    if bucket != archive_bucket:
        raise StatsError("reference_pointer does not name the raw archive bucket")
    segments = key.split("/")
    if segments[-1] == "":
        segments = segments[:-1]
    for seg in segments:
        if seg in ("", ".", "..") or _SEGMENT_FORBIDDEN.search(seg):
            raise StatsError("reference_pointer has an invalid key segment")
    if segments[0].lower() != f"tenant_id={tenant}":
        raise StatsError("reference_pointer is outside the baseline tenant's archive prefix")
    # Canonical tenant segment (the archival worker writes lower case).
    segments[0] = f"tenant_id={tenant}"
    canonical = "/".join(segments)
    # A key that does not name one .parquet object is a folder: list it with
    # a trailing "/" so "date=2026-12-0" can never match "date=2026-12-01".
    if len(segments) == 1 or not segments[-1].endswith(".parquet"):
        canonical += "/"
    return ArchivePrefix(bucket=bucket, key=canonical)
