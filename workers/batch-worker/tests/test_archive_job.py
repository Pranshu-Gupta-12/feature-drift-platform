from __future__ import annotations

import datetime as dt
import os

import pyarrow as pa
import pyarrow.parquet as pq
import pytest
from helpers import DAY0, NS, T, V, baseline
from pyarrow import fs as pafs

from batch_worker.archive import ArchiveDataError, ArchiveReader
from batch_worker.compute import InvalidData
from batch_worker.config import ConfigError, load
from batch_worker.job import Deps, run_tenant_day
from batch_worker.model import DayRequest, workflow_id

FEATURE = pa.struct([("name", pa.string()), ("kind", pa.string()), ("numeric", pa.float64()),
                     ("categorical", pa.string()), ("boolean", pa.bool_())])


def write_day(root: str, tenant: str, day: str, name: str, rows: list[dict]) -> None:
    d = os.path.join(root, "bucket", f"tenant_id={tenant}", f"date={day}")
    os.makedirs(d, exist_ok=True)
    table = pa.table({
        "event_id": pa.array([f"e{r['off']}" for r in rows]),
        "tenant_id": pa.array([tenant] * len(rows)),
        "model_version_id": pa.array([V] * len(rows)),
        "occurred_at": pa.array([r["t"] * NS + 123 for r in rows], type=pa.timestamp("ns")),
        "kafka_partition": pa.array([0] * len(rows), type=pa.int32()),
        "kafka_offset": pa.array([r["off"] for r in rows], type=pa.int64()),
        "features": pa.array([[{"name": "x", "kind": "numeric", "numeric": r["x"], "categorical": None,
                                "boolean": None}] for r in rows], type=pa.list_(FEATURE)),
    })
    pq.write_table(table, os.path.join(d, name))


class FakeOLTP:
    def __init__(self, stats):
        self.stats = stats

    def latest_baseline(self, tenant_id, model_version_id):
        return None if self.stats is None else ("b1", self.stats)


class FakeMetrics:
    def __init__(self):
        self.calls = []

    def write_day(self, tenant_id, model_version_id, rows_5m, rollups):
        self.calls.append((tenant_id, model_version_id, list(rows_5m), list(rollups)))


def deps(tmp_path, stats=None):
    reader = ArchiveReader(pafs.SubTreeFileSystem(str(tmp_path), pafs.LocalFileSystem()), "bucket")
    return Deps(oltp=FakeOLTP(stats if stats is not None else baseline()), metrics=FakeMetrics(), archive=reader)


DAY = dt.datetime.fromtimestamp(DAY0, dt.UTC).date().isoformat()


def test_run_tenant_day_recomputes_and_writes_one_day(tmp_path):
    write_day(str(tmp_path), T, DAY, "a.parquet", [{"off": i, "t": DAY0 + 7 * i, "x": 0.05 * i} for i in range(60)])
    write_day(str(tmp_path), T, DAY, "b.parquet", [{"off": 5, "t": DAY0 + 35, "x": 0.25}])  # a duplicate
    d = deps(tmp_path)
    res = run_tenant_day(d, DayRequest(T, V, DAY))
    assert res.status == "done" and res.events == 60 and res.duplicates == 1
    (tenant, version, rows_5m, rollups) = d.metrics.calls[0]
    assert (tenant, version) == (T, V)
    assert {s for s, _ in rows_5m} == {DAY0, DAY0 + 300}  # 60 events 7 s apart span 413 s: two windows
    assert {r[0] for r in rollups} == {"1h", "1d"}
    assert all(r[2] == {"1h": 3600, "1d": 86400}[r[0]] for r in rollups)
    assert res.rows_5m == len(rows_5m) and res.rows_1h + res.rows_1d == len(rollups)


def test_no_data_and_no_baseline(tmp_path):
    assert run_tenant_day(deps(tmp_path), DayRequest(T, V, DAY)).status == "no_data"
    write_day(str(tmp_path), T, DAY, "a.parquet", [{"off": 1, "t": DAY0, "x": 0.1}])
    d = deps(tmp_path)
    d.oltp.stats = None
    assert run_tenant_day(d, DayRequest(T, V, DAY)).status == "no_baseline"
    assert d.metrics.calls == []


def test_invalid_requests_and_other_tenants_rows(tmp_path):
    with pytest.raises(InvalidData):
        run_tenant_day(deps(tmp_path), DayRequest("not-a-uuid", V, DAY))
    with pytest.raises(InvalidData):
        run_tenant_day(deps(tmp_path), DayRequest(T, V, "2025/12/15"))
    other = "99999999-9999-4999-8999-999999999999"
    write_day(str(tmp_path), T, DAY, "a.parquet", [{"off": 1, "t": DAY0, "x": 0.1}])
    # A file under tenant T's prefix that holds another tenant's event is refused.
    d = os.path.join(str(tmp_path), "bucket", f"tenant_id={T}", f"date={DAY}")
    t = pq.ParquetFile(os.path.join(d, "a.parquet")).read()  # no Hive partition inference
    t = t.set_column(t.schema.get_field_index("tenant_id"), "tenant_id", pa.array([other]))
    pq.write_table(t, os.path.join(d, "a.parquet"))
    with pytest.raises(ArchiveDataError):
        run_tenant_day(deps(tmp_path), DayRequest(T, V, DAY))


def test_workflow_id_and_config():
    assert workflow_id(DayRequest(T, V, DAY)) == f"batch/{T}/{V}/{DAY}"
    env = {"POSTGRES_PASSWORD": "p", "TIMESCALE_PASSWORD": "q", "ARCHIVE_S3_ACCESS_KEY_ID": "a",
           "ARCHIVE_S3_SECRET_ACCESS_KEY": "s"}
    cfg = load(env)
    assert (cfg.pg["user"], cfg.ts["user"], cfg.schedule_cron, cfg.purge_5m_days, cfg.purge_1h_days) == (
        "fddp_batch", "fddp_metrics_batch", "0 2 * * *", 14, 90)
    assert "p" not in cfg.summary().split() and "s" not in cfg.summary().split()
    for bad in ({"BATCH_PURGE_5M_DAYS": "3"}, {"BATCH_PURGE_1H_DAYS": "10"},
                {"BATCH_PURGE_5M_DAYS": "60", "BATCH_PURGE_1H_DAYS": "40"}, {"POSTGRES_PASSWORD": ""}):
        with pytest.raises(ConfigError):
            load(env | bad)


def test_temporal_modules_import():
    pytest.importorskip("temporalio")
    from batch_worker import activities, schedules, workflows

    assert workflows.TenantDay and workflows.NightlyBatch and workflows.Purge
    assert activities.Activities and schedules.NIGHTLY_ID == "fddp-batch-nightly"
