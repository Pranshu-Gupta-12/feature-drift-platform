"""Reading one tenant-day of the raw archive (archival worker, Task 13).

Files live under ``<bucket>/tenant_id=<tenant>/date=<YYYY-MM-DD>/`` and the
date comes only from ``metadata.occurred_at`` in UTC, so a late event lands
in its own day. Delayed labels (Task 27) live under
``<bucket>/ground_truth/tenant_id=<tenant>/date=<arrival day>/``.
``occurred_at`` is read as integer nanoseconds (the column is
TIMESTAMP(NANOS)), so no precision is lost before windowing.
"""

from __future__ import annotations

from collections.abc import Iterator
from typing import Any

import pyarrow as pa
import pyarrow.parquet as pq
from pyarrow import fs as pafs

COLUMNS = ["tenant_id", "model_version_id", "occurred_at", "kafka_partition", "kafka_offset", "features"]
LABEL_ROOT = "ground_truth/"


class TransientArchiveError(Exception):
    """Object storage could not be reached; retry later."""


class ArchiveDataError(Exception):
    """An archive file is unreadable or lacks required columns (permanent)."""


class ArchiveReader:
    def __init__(self, filesystem: pafs.FileSystem, bucket: str):
        self._fs = filesystem
        self._bucket = bucket

    def day_files(self, tenant_id: str, day: str) -> list[str]:
        return self._files(f"{self._bucket}/tenant_id={tenant_id.lower()}/date={day}")

    def label_day_files(self, tenant_id: str, day: str) -> list[str]:
        """The label archive of one arrival day (Task 27)."""
        return self._files(f"{self._bucket}/{LABEL_ROOT}tenant_id={tenant_id.lower()}/date={day}")

    def _files(self, base: str) -> list[str]:
        try:
            infos = self._fs.get_file_info(pafs.FileSelector(base, recursive=True, allow_not_found=True))
        except (OSError, pa.ArrowException) as e:
            raise TransientArchiveError(f"listing the archive failed: {type(e).__name__}") from None
        return sorted(i.path for i in infos if i.type == pafs.FileType.File and i.path.endswith(".parquet"))

    def rows(self, tenant_id: str, files: list[str]) -> Iterator[dict[str, Any]]:
        return self.read(tenant_id, files, COLUMNS)

    def read(self, tenant_id: str, files: list[str], columns: list[str]) -> Iterator[dict[str, Any]]:
        """Rows of the given columns; ``occurred_at``, if asked for, comes back
        as integer nanoseconds in ``occurred_at_ns``. ``tenant_id`` must be
        among the columns: every row is checked to be the tenant's."""
        if "tenant_id" not in columns:
            raise ValueError("tenant_id must be read to check tenant isolation")
        tenant = tenant_id.lower()
        for path in files:
            # One file at a time through ParquetFile (never pq.read_table(path),
            # which would infer Hive partitions from the path).
            try:
                with self._fs.open_input_file(path) as fh:
                    pf = pq.ParquetFile(fh)
                    if any(c not in pf.schema_arrow.names for c in columns):
                        raise ArchiveDataError("an archive file lacks required columns")
                    table = pf.read(columns=columns)
            except pa.ArrowInvalid:
                raise ArchiveDataError("an archive file is not a readable archive file") from None
            except (OSError, pa.ArrowException) as e:
                raise TransientArchiveError(f"reading the archive failed: {type(e).__name__}") from None
            if "occurred_at" in columns:
                ns = table.column("occurred_at").cast(pa.int64())
                table = table.drop_columns(["occurred_at"]).append_column("occurred_at_ns", ns)
            for batch in table.to_batches(max_chunksize=8192):
                for row in batch.to_pylist():
                    # The archive never mixes tenants in a file; checked anyway.
                    if str(row.get("tenant_id", "")).lower() != tenant:
                        raise ArchiveDataError("an archive file holds another tenant's event")
                    yield row


def s3_filesystem(endpoint: str, region: str, access_key: str, secret_key: str) -> pafs.S3FileSystem:
    kwargs: dict[str, Any] = {
        "access_key": access_key,
        "secret_key": secret_key,
        "region": region,
        "connect_timeout": 10,
        "request_timeout": 60,
    }
    if endpoint:
        scheme, _, host = endpoint.partition("://")
        kwargs["scheme"] = scheme
        kwargs["endpoint_override"] = host
    return pafs.S3FileSystem(**kwargs)
