"""Reading the raw prediction archive (Task 13 layout) in a fixed order.

Files are listed under the baseline's prefix and read in ascending key
order, rows in file order, so the same archive always yields the same row
sequence. Only the columns the statistics need are decoded.

Error classes:

* :class:`TransientArchiveError` - storage unreachable or a request failed;
  the baseline stays pending and is retried on a later poll.
* :class:`stats.StatsError` - nothing to read or a file is not a valid
  archive file; the baseline is marked failed.
"""

from __future__ import annotations

from collections.abc import Iterator
from typing import Any

import pyarrow as pa
import pyarrow.parquet as pq
from pyarrow import fs as pafs

from .pointer import ArchivePrefix
from .stats import StatsError

COLUMNS = ["tenant_id", "model_version_id", "kafka_partition", "kafka_offset", "features"]
_UNREADABLE = "an archive file under reference_pointer is not a readable archive file"


class TransientArchiveError(Exception):
    """Object storage could not be reached; retry later."""


class ArchiveReader:
    """Reads archive files through a pyarrow filesystem.

    Production uses ``pyarrow.fs.S3FileSystem``; tests use a
    ``SubTreeFileSystem`` over a temporary directory. Paths are
    ``<bucket>/<key>``, as pyarrow's S3 filesystem expects.
    """

    def __init__(self, filesystem: pafs.FileSystem):
        self._fs = filesystem

    def list_files(self, prefix: ArchivePrefix) -> list[str]:
        base = f"{prefix.bucket}/{prefix.key}"
        try:
            if not prefix.key.endswith("/"):
                info = self._fs.get_file_info(base)
                return [base] if info.type == pafs.FileType.File else []
            infos = self._fs.get_file_info(
                pafs.FileSelector(base.rstrip("/"), recursive=True, allow_not_found=True)
            )
        except (OSError, pa.ArrowException) as e:
            raise TransientArchiveError(f"listing the archive failed: {type(e).__name__}") from None
        files = [
            i.path for i in infos
            if i.type == pafs.FileType.File and i.path.startswith(base) and i.path.endswith(".parquet")
        ]
        return sorted(files)

    def count(self, files: list[str], tenant_id: str, model_version_id: str) -> int:
        """Rows of one tenant's model version (ids in lower case)."""
        n = 0
        for batch in self._batches(files, ["tenant_id", "model_version_id"]):
            for t, v in zip(batch.column(0).to_pylist(), batch.column(1).to_pylist(), strict=True):
                n += str(t).lower() == tenant_id and str(v).lower() == model_version_id
        return n

    def rows(self, files: list[str]) -> Iterator[dict[str, Any]]:
        for batch in self._batches(files, COLUMNS):
            yield from batch.to_pylist()

    def _batches(self, files: list[str], columns: list[str]) -> Iterator[pa.RecordBatch]:
        for path in files:
            # One file at a time through ParquetFile, never pq.read_table(path):
            # read_table treats the path as a dataset and infers Hive partitions
            # from "tenant_id=<x>/date=<d>/", which clashes with the columns.
            try:
                with self._fs.open_input_file(path) as fh:
                    pf = pq.ParquetFile(fh)
                    if any(c not in pf.schema_arrow.names for c in COLUMNS):
                        raise StatsError("an archive file under reference_pointer lacks required columns")
                    table = pf.read(columns=columns)
            except pa.ArrowInvalid:
                raise StatsError(_UNREADABLE) from None
            except (OSError, pa.ArrowException) as e:
                raise TransientArchiveError(f"reading the archive failed: {type(e).__name__}") from None
            # Batch-wise to bound peak memory to one record batch of one file.
            yield from table.select(columns).to_batches(max_chunksize=8192)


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
