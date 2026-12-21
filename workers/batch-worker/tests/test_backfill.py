"""Task 28 (ADR-0018): one day of a reprocess job, without Temporal."""

from __future__ import annotations

import datetime as dt

import pytest
from helpers import DAY0, T, V, baseline
from pyarrow import fs as pafs
from test_archive_job import DAY, deps, write_day

import batch_worker.backfill_job as bj
from batch_worker.archive import ArchiveReader
from batch_worker.backfill_job import BackfillDeps, DayRefused, JobInputs, day_list, includes_5m, run_backfill_day
from batch_worker.config import ConfigError, load
from batch_worker.job import run_tenant_day
from batch_worker.model import DayRequest, reprocess_workflow_id

JOB = "44444444-4444-4444-8444-444444444444"
B = "55555555-5555-4555-8555-555555555555"


class FakeJobs:
    def __init__(self, **kw):
        base = dict(tenant_id=T, model_version_id=V, baseline_id=B, computed_stats=baseline(), from_day=DAY,
                    to_day=DAY, days_done=0, status="running", cancel_requested=False, raw_archive_days=None)
        base.update(kw)
        self.inputs = JobInputs(**base)

    def job_inputs(self, job_id):
        return self.inputs if job_id == JOB else None


class FakeWriter:
    def __init__(self):
        self.calls = []

    def replace_day(self, inputs, job_id, day, rows):
        self.calls.append((inputs.tenant_id, job_id, day, list(rows)))


def bdeps(tmp_path, **kw):
    reader = ArchiveReader(pafs.SubTreeFileSystem(str(tmp_path), pafs.LocalFileSystem()), "bucket")
    return BackfillDeps(jobs=FakeJobs(**kw), metrics=FakeWriter(), archive=reader)


def events(tmp_path):
    write_day(str(tmp_path), T, DAY, "a.parquet", [{"off": i, "t": DAY0 + 97 * i, "x": 0.03 * i} for i in range(80)])


def test_day_list_and_5m_horizon():
    assert day_list("2026-02-27", "2026-03-02") == ["2026-02-27", "2026-02-28", "2026-03-01", "2026-03-02"]
    assert day_list("2026-11-01", "2026-11-01") == ["2026-11-01"]
    with pytest.raises(DayRefused):
        day_list("2026-11-02", "2026-11-01")
    today = dt.date(2026, 12, 19)
    assert includes_5m("2026-12-19", today, 14) and includes_5m("2026-12-06", today, 14)
    assert not includes_5m("2026-12-05", today, 14)


def test_reprocess_equals_the_nightly_computation_with_the_same_baseline(tmp_path):
    events(tmp_path)
    d = bdeps(tmp_path)
    res = run_backfill_day(d, JOB, DAY, include_5m=True)
    assert res.status == "done" and res.events == 80
    (tenant, job, day, rows) = d.metrics.calls[0]
    assert (tenant, job, day) == (T, JOB, DAY)
    nightly = deps(tmp_path)
    run_tenant_day(nightly, DayRequest(T, V, DAY))
    (_t, _v, rows_5m, rollups) = nightly.metrics.calls[0]
    want = {(r.feature_name, r.metric_type, "5m", s, r.value, r.sample_count) for s, r in rows_5m}
    want |= {(r.feature_name, r.metric_type, res_, s, r.value, r.sample_count) for res_, s, _len, r in rollups}
    assert set(rows) == want and len(rows) == len(want)
    assert res.rows_5m == len(rows_5m) and res.rows_1h + res.rows_1d == len(rollups)


def test_no_5m_outside_the_horizon_and_empty_days_replace_nothing_stale(tmp_path):
    events(tmp_path)
    d = bdeps(tmp_path)
    res = run_backfill_day(d, JOB, DAY, include_5m=False)
    rows = d.metrics.calls[0][3]
    assert res.rows_5m == 0 and rows and {r[2] for r in rows} == {"1h", "1d"}
    empty = bdeps(tmp_path / "none")
    assert run_backfill_day(empty, JOB, DAY, include_5m=True).status == "no_data"
    assert empty.metrics.calls == [(T, JOB, DAY, [])]


def test_refusals_carry_codes(tmp_path):
    events(tmp_path)
    with pytest.raises(DayRefused) as e:
        run_backfill_day(bdeps(tmp_path), "99999999-9999-4999-8999-999999999999", DAY, True)
    assert e.value.code == "job_missing"
    with pytest.raises(DayRefused) as e:
        run_backfill_day(bdeps(tmp_path, computed_stats=None), JOB, DAY, True)
    assert e.value.code == "baseline_unusable"
    with pytest.raises(DayRefused) as e:
        run_backfill_day(bdeps(tmp_path, computed_stats={"format_version": 99}), JOB, DAY, True)
    assert e.value.code == "baseline_unusable"
    with pytest.raises(DayRefused) as e:
        run_backfill_day(bdeps(tmp_path), JOB, "2020-01-01", True)
    assert e.value.code == "invalid_request"
    with pytest.raises(DayRefused) as e:
        run_backfill_day(bdeps(tmp_path), "nope", DAY, True)
    assert e.value.code == "invalid_request"
    assert DayRefused("Bad Code!", "x").code == "invalid_data"


def test_too_many_events_and_not_running(tmp_path, monkeypatch):
    events(tmp_path)
    monkeypatch.setattr(bj, "MAX_EVENTS_PER_DAY", 10)
    with pytest.raises(DayRefused) as e:
        run_backfill_day(bdeps(tmp_path), JOB, DAY, True)
    assert e.value.code == "too_many_events"
    d = bdeps(tmp_path, status="cancelled")
    assert run_backfill_day(d, JOB, DAY, True).status == "not_running" and d.metrics.calls == []


def test_backfill_config_and_workflow_id():
    env = {"POSTGRES_PASSWORD": "p", "TIMESCALE_PASSWORD": "q", "ARCHIVE_S3_ACCESS_KEY_ID": "a",
           "ARCHIVE_S3_SECRET_ACCESS_KEY": "s"}
    cfg = load(env, backfill=True)
    assert (cfg.pg["user"], cfg.ts["user"], cfg.backfill_task_queue, cfg.backfill_max_concurrent,
            cfg.backfill_poll_seconds, cfg.backfill_result_days) == (
        "fddp_backfill", "fddp_metrics_backfill", "fddp-backfill", 2, 10, 90)
    assert load(env).pg["user"] == "fddp_batch"
    with pytest.raises(ConfigError):
        load(env | {"BACKFILL_MAX_CONCURRENT": "0"}, backfill=True)
    assert reprocess_workflow_id(JOB.upper()) == f"reprocess/{JOB}"


def test_backfill_temporal_modules_import():
    pytest.importorskip("temporalio")
    from batch_worker import activities, schedules, workflows

    assert workflows.ReprocessJob and workflows.BackfillPurge and activities.BackfillActivities
    assert schedules.BACKFILL_PURGE_ID == "fddp-backfill-purge"
