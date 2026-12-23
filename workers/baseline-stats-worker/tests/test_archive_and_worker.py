"""Archive reading and the worker loop, on Parquet files in a temp directory."""

import json
import os

import pytest
from helpers import (
    BUCKET,
    FEATURE_SCHEMA,
    OTHER_TENANT,
    TENANT,
    VERSION,
    row,
    sample_rows,
    write_archive,
)
from pyarrow import fs as pafs

from baseline_stats_worker.archive import ArchiveReader, TransientArchiveError
from baseline_stats_worker.db import Pending, TransientDBError
from baseline_stats_worker.pointer import ArchivePrefix
from baseline_stats_worker.stats import StatsError
from baseline_stats_worker.worker import Worker

PREFIX = f"tenant_id={TENANT}/"


@pytest.fixture
def root(tmp_path):
    return str(tmp_path)


def reader(root):
    return ArchiveReader(pafs.SubTreeFileSystem(root, pafs.LocalFileSystem()))


def test_files_are_listed_in_key_order_and_only_under_the_prefix(root):
    z = "0" * 18
    for key in (f"date=2026-12-02/predictions.raw-p00000-{z}10-{z}19.parquet",
                f"date=2026-12-01/predictions.raw-p00001-{z}00-{z}09.parquet",
                f"date=2026-12-01/predictions.raw-p00000-{z}00-{z}09.parquet"):
        write_archive(root, PREFIX + key, sample_rows(1))
    write_archive(root, f"tenant_id={OTHER_TENANT}/date=2026-12-01/x.parquet", sample_rows(1))
    write_archive(root, f"{PREFIX}date=2026-12-01/notes.txt.parquet.bak", sample_rows(1))
    files = reader(root).list_files(ArchivePrefix(BUCKET, PREFIX))
    assert [f.rsplit("/", 2)[-2:] for f in files] == [
        ["date=2026-12-01", "predictions.raw-p00000-00000000000000000000-00000000000000000009.parquet"],
        ["date=2026-12-01", "predictions.raw-p00001-00000000000000000000-00000000000000000009.parquet"],
        ["date=2026-12-02", "predictions.raw-p00000-00000000000000000010-00000000000000000019.parquet"],
    ]


def test_missing_prefix_lists_nothing(root):
    assert reader(root).list_files(ArchivePrefix(BUCKET, PREFIX)) == []


def test_single_object_pointer(root):
    key = f"{PREFIX}date=2026-12-01/a.parquet"
    write_archive(root, key, sample_rows(2))
    r = reader(root)
    assert r.list_files(ArchivePrefix(BUCKET, key)) == [f"{BUCKET}/{key}"]
    assert r.list_files(ArchivePrefix(BUCKET, f"{PREFIX}date=2026-12-01/b.parquet")) == []


def test_rows_come_back_in_file_then_row_order(root):
    write_archive(root, f"{PREFIX}d/b.parquet", [row(5, {"x": 5.0}), row(6, {"x": 6.0})])
    write_archive(root, f"{PREFIX}d/a.parquet", [row(1, {"x": 1.0}), row(0, {"x": 0.0})])
    r = reader(root)
    offsets = [x["kafka_offset"] for x in r.rows(r.list_files(ArchivePrefix(BUCKET, PREFIX)))]
    assert offsets == [1, 0, 5, 6]


def test_corrupt_file_is_permanent(root):
    path = os.path.join(root, BUCKET, "tenant_id=" + TENANT, "bad.parquet")
    os.makedirs(os.path.dirname(path))
    with open(path, "wb") as f:
        f.write(b"not parquet")
    r = reader(root)
    with pytest.raises(StatsError):
        list(r.rows(r.list_files(ArchivePrefix(BUCKET, PREFIX))))


class BrokenFS:
    """Stands in for an unreachable S3 endpoint: every call fails like pyarrow's S3 errors."""

    def get_file_info(self, *_):
        raise OSError("connection refused")

    def open_input_file(self, *_):
        raise OSError("connection refused")


def test_unreachable_storage_is_transient():
    r = ArchiveReader(BrokenFS())
    with pytest.raises(TransientArchiveError):
        r.list_files(ArchivePrefix(BUCKET, PREFIX))
    with pytest.raises(TransientArchiveError):
        list(r.rows([f"{BUCKET}/{PREFIX}a.parquet"]))


def test_file_without_archive_columns_is_permanent(root):
    import pyarrow as pa
    import pyarrow.parquet as pq
    path = os.path.join(root, BUCKET, "tenant_id=" + TENANT, "other.parquet")
    os.makedirs(os.path.dirname(path))
    pq.write_table(pa.table({"a": [1]}), path)
    r = reader(root)
    with pytest.raises(StatsError, match="lacks required columns"):
        list(r.rows(r.list_files(ArchivePrefix(BUCKET, PREFIX))))


# ---- worker ----

class FakeStore:
    def __init__(self, pending, schema=FEATURE_SCHEMA):
        self.pending = list(pending)
        self.schema = schema
        self.ready = {}
        self.failed = {}
        self.fail_schema = False

    def list_pending(self, limit):
        done = set(self.ready) | set(self.failed)
        return [p for p in self.pending if p.baseline_id not in done][:limit]

    def feature_schema(self, p):
        if self.fail_schema:
            raise TransientDBError("OperationalError")
        return self.schema

    def mark_ready(self, p, stats_json, skipped):
        self.ready[p.baseline_id] = (stats_json, skipped)
        return True

    def mark_failed(self, p, error):
        self.failed[p.baseline_id] = error
        return True

    def list_rolling(self, limit):
        return []


def pending(bid, pointer, tenant=TENANT):
    return Pending(tenant_id=tenant, baseline_id=bid, model_version_id=VERSION, reference_pointer=pointer)


def worker(store, root, max_rows=1_000_000):
    return Worker(store, reader(root), BUCKET, batch_size=20, max_rows=max_rows)


def test_worker_marks_ready(root):
    write_archive(root, f"{PREFIX}date=2026-12-01/a.parquet", sample_rows(300))
    store = FakeStore([pending("b1", f"s3://{BUCKET}/{PREFIX}")])
    res = worker(store, root).run_once()
    assert (res.ready, res.failed, res.retry) == (1, 0, 0)
    stats, skipped = store.ready["b1"]
    assert json.loads(stats)["format_version"] == 1
    assert skipped == {"embedding": "unsupported type: number-array"}


def test_cross_tenant_pointer_fails_without_reading(root):
    # Tenant B points at tenant A's data: failed, and nothing is read.
    write_archive(root, f"{PREFIX}date=2026-12-01/a.parquet", sample_rows(10))
    store = FakeStore([pending("b2", f"s3://{BUCKET}/{PREFIX}", tenant=OTHER_TENANT)])
    res = worker(store, root).run_once()
    assert res.failed == 1 and "outside the baseline tenant" in store.failed["b2"]


def test_no_files_fails(root):
    store = FakeStore([pending("b3", f"s3://{BUCKET}/{PREFIX}date=2030-01-01/")])
    worker(store, root).run_once()
    assert store.failed["b3"] == "no archive files under reference_pointer"


def test_transient_errors_leave_the_baseline_pending(root):
    store = FakeStore([pending("b4", f"s3://{BUCKET}/{PREFIX}")])
    store.fail_schema = True
    res = worker(store, root).run_once()
    assert res.retry == 1 and not store.ready and not store.failed


def test_failure_message_is_bounded_and_has_no_values(root):
    write_archive(root, f"{PREFIX}d/a.parquet", [row(0, {"secret_feature": "SECRET-VALUE"})])
    store = FakeStore([pending("b5", f"s3://{BUCKET}/{PREFIX}")], schema={"other": "number"})
    worker(store, root).run_once()
    assert "SECRET" not in store.failed["b5"]
    assert len(store.failed["b5"]) <= 1024
