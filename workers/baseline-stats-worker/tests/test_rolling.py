"""Task 39B (ADR-0030): the window of a rolling baseline, on Parquet files."""

import json
from datetime import date, timedelta

import pytest
from helpers import BUCKET, FEATURE_SCHEMA, OTHER_TENANT, OTHER_VERSION, TENANT, VERSION, row, write_archive
from pyarrow import fs as pafs

from baseline_stats_worker import window
from baseline_stats_worker.archive import ArchiveReader, TransientArchiveError
from baseline_stats_worker.db import RollingWindow, TransientDBError
from baseline_stats_worker.worker import Worker

LAST = date(2026, 12, 10)
SCHEMA = {"x": "number"}


@pytest.fixture
def root(tmp_path):
    return str(tmp_path)


def reader(root):
    return ArchiveReader(pafs.SubTreeFileSystem(root, pafs.LocalFileSystem()))


def day_file(root, day, values, tenant=TENANT, version=VERSION, name="a", start=0):
    write_archive(root, f"tenant_id={tenant}/date={day.isoformat()}/{name}.parquet",
                  [row(start + day.toordinal() * 1_000_000 + i, {"x": float(v)},
                       tenant=tenant, version=version) for i, v in enumerate(values)])


def due(days=7, last=LAST, bid="r1", tenant=TENANT):
    return RollingWindow(tenant, bid, VERSION, last - timedelta(days=days - 1), last)


class RollingStore:
    def __init__(self, windows, schema=SCHEMA, still_due=True):
        self.windows, self.schema, self.still_due = list(windows), schema, still_due
        self.done, self.failed, self.down = {}, {}, False

    def list_pending(self, limit):
        return []

    def list_rolling(self, limit):
        settled = set(self.done) | set(self.failed)
        return [w for w in self.windows if w.baseline_id not in settled][:limit]

    def rolling_schema(self, w):
        if self.down:
            raise TransientDBError("OperationalError")
        return self.schema

    def rolling_done(self, w, data_days, stats_json, skipped):
        if self.still_due:
            self.done[w.baseline_id] = (data_days, json.loads(stats_json), skipped)
        return self.still_due

    def rolling_failed(self, w, error):
        self.failed[w.baseline_id] = error
        return True


def run(root, store, max_rows=1_000_000):
    return Worker(store, reader(root), BUCKET, batch_size=20, max_rows=max_rows).run_once()


def seen(root, w, max_rows=1_000_000):
    r = reader(root)
    days = window.scan(r, BUCKET, w.tenant_id, w.model_version_id, w.first, w.last)
    rows = window.rows(r, days, w.tenant_id, w.model_version_id, max_rows)
    return days, [x["features"][0]["numeric"] for x in rows]


def test_exactly_the_windows_days(root):
    for back in range(0, 10):  # one value per day: how many days back it is
        day_file(root, LAST - timedelta(days=back), [back])
    day_file(root, LAST + timedelta(days=1), [-1])
    days, values = seen(root, due(days=7))
    assert [d.day for d in days] == [LAST - timedelta(days=k) for k in range(6, -1, -1)]
    assert values == [6, 5, 4, 3, 2, 1, 0]
    # the next night's window has moved by one day
    assert seen(root, due(days=7, last=LAST + timedelta(days=1)))[1] == [5, 4, 3, 2, 1, 0, -1]


def test_only_this_tenant_and_version(root):
    day_file(root, LAST, [1, 2])
    day_file(root, LAST, [100], version=OTHER_VERSION, name="b")
    day_file(root, LAST - timedelta(days=1), [200], version=OTHER_VERSION)
    day_file(root, LAST, [300], tenant=OTHER_TENANT)
    days, values = seen(root, due())
    assert values == [1, 2]
    assert [d.day for d in days] == [LAST]  # a day with other versions only holds no data


def test_over_the_cap_each_day_has_an_equal_even_share(root):
    big, small = LAST - timedelta(days=1), LAST
    day_file(root, big, range(1000))
    day_file(root, small, range(5000, 5010))
    _, values = seen(root, due(), max_rows=100)
    first = [v for v in values if v < 5000]
    assert len(first) == 50 and len(values) == 60
    gaps = {b - a for a, b in zip(first, first[1:], strict=False)}
    assert gaps == {20}  # spread over the whole day, not its first rows
    assert seen(root, due(), max_rows=100)[1] == values


def test_statistics_of_the_window_are_stored(root):
    for back in range(3):
        day_file(root, LAST - timedelta(days=back), range(100))
    store = RollingStore([due()])
    res = run(root, store)
    assert (res.ready, res.failed, res.retry) == (1, 0, 0)
    data_days, stats, skipped = store.done["r1"]
    assert data_days == 3 and "x" in stats["features"] and skipped == {}


def test_an_empty_window_fails_with_a_reason(root):
    day_file(root, LAST - timedelta(days=30), [1])
    store = RollingStore([due()])
    assert run(root, store).failed == 1
    assert store.failed["r1"] == "no archived predictions of this model version in the window"


def test_reasons_do_not_mention_a_pointer(root):
    write_archive(root, f"tenant_id={TENANT}/date={LAST}/a.parquet", [row(0, {"y": 1.0})])
    store = RollingStore([due()], schema={"embedding": "number-array", "x": "number"})
    run(root, store)
    assert "reference_pointer" not in store.failed["r1"] and "in the window" in store.failed["r1"]


def test_outages_leave_the_window_due(root):
    day_file(root, LAST, [1, 2])
    store = RollingStore([due()])
    store.down = True
    assert run(root, store).retry == 1

    class Broken(ArchiveReader):
        def list_files(self, prefix):
            raise TransientArchiveError("listing the archive failed")

    store.down = False
    res = Worker(store, Broken(None), BUCKET, batch_size=20, max_rows=10).run_once()
    assert res.retry == 1 and not store.done and not store.failed


def test_a_window_no_longer_due_is_not_counted(root):
    day_file(root, LAST, [1, 2])
    res = run(root, RollingStore([due()], still_due=False))
    assert (res.ready, res.failed, res.retry) == (0, 0, 0)


def test_full_schema(root):
    write_archive(root, f"tenant_id={TENANT}/date={LAST}/a.parquet",
                  [row(i, {"age": float(i), "income": 1.0 + i, "country": "de", "active": i % 2 == 0})
                   for i in range(50)])
    store = RollingStore([due()], schema=FEATURE_SCHEMA)
    assert run(root, store).ready == 1
    assert store.done["r1"][2] == {"embedding": "unsupported type: number-array"}
