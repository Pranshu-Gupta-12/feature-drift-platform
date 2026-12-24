"""Task 43 (ADR-0035): collecting stored rows, and the life of one repair job."""

from __future__ import annotations

import threading
from datetime import date

import pytest

from batch_worker import repair, repair_job
from batch_worker.archive import ArchiveDataError, TransientArchiveError
from batch_worker.concept_job import Target
from batch_worker.config import ConfigError, load_repair
from batch_worker.repair import Outcome, Refused
from batch_worker.repair_job import Job, collect, serve, work

T = "11111111-1111-4111-8111-111111111111"
V = "22222222-2222-4222-8222-222222222222"
V2 = "33333333-3333-4333-8333-333333333333"
DAY_NS = 86_400 * 1_000_000_000
D1 = date(2026, 12, 1)
JOB = Job("44444444-4444-4444-8444-444444444444", T, V, "2026-12-01", "2026-12-10", "bad", None, 1)
SCHEMA = {"x": "number", "place": "string", "ok": "boolean"}
TARGET = Target("bad", "binary", score="risk", positive=True, threshold=0.5)
SPEC = {"targets": [{"label": "bad", "task": "binary", "score": "risk", "positive": True, "threshold": 0.5}]}


def ns(day: int, second: int = 0) -> int:
    return (D1.toordinal() - date(1970, 1, 1).toordinal() + day - 1) * DAY_NS + second * 1_000_000_000


def value(name, v):
    kind = "boolean" if isinstance(v, bool) else "numeric" if isinstance(v, float) else "categorical"
    return {"name": name, "kind": kind, "numeric": None, "categorical": None, "boolean": None, kind: v}


def prediction(event, day, second=0, inline=None, version=V, risk=0.9, **features):
    return {"tenant_id": T, "event_id": event, "model_version_id": version, "occurred_at_ns": ns(day, second),
            "features": [value(k, v) for k, v in (features or {"x": 1.0}).items()], "prediction": [value("risk", risk)],
            "has_ground_truth": inline is not None,
            "ground_truth_labels": [] if inline is None else [value("bad", inline)]}


def answer(event, day, bad, second=0, offset=0, version=V):
    return {"tenant_id": T, "model_version_id": version, "prediction_event_id": event, "labels": [value("bad", bad)],
            "occurred_at_ns": ns(day, second), "kafka_partition": 0, "kafka_offset": offset}


class FakeArchive:
    def __init__(self, predictions=(), answers=()):
        self.rows = {}
        self.read_days = []
        for kind, rows in (("p", predictions), ("a", answers)):
            for r in rows:
                day = date.fromordinal(date(1970, 1, 1).toordinal() + r["occurred_at_ns"] // DAY_NS).isoformat()
                self.rows.setdefault((kind, day), []).append(r)

    def day_files(self, tenant, day):
        return [("p", day)]

    def label_day_files(self, tenant, day):
        return [("a", day)]

    def read(self, tenant, files, columns):
        for f in files:
            self.read_days.append(f)
            for r in self.rows.get(f, []):
                yield {k: v for k, v in r.items() if k in columns or k == "occurred_at_ns"}


def get(archive, job=JOB, retention=None, today=date(2026, 12, 24)):
    return collect(archive, job, SCHEMA, TARGET, 30, retention, today, lambda: None)


def test_inline_and_late_answers_the_latest_wins():
    c = get(FakeArchive(
        [prediction("a", 1, inline=False), prediction("b", 1), prediction("c", 2, inline=True), prediction("d", 2)],
        [answer("a", 3, True), answer("b", 5, True, offset=1), answer("b", 5, False, offset=2),
         answer("d", 6, True, version=V2)]))
    assert [(e.truth, e.predicted, e.score) for e in sorted(c.examples, key=lambda e: e.at)] == [
        (True, True, 0.9), (False, True, 0.9), (True, True, 0.9)]
    assert (c.predictions, c.known) == (4, 3)


def test_an_answer_later_than_the_lookback_is_not_used():
    job = Job(**{**JOB.__dict__, "to_day": "2027-01-20"})
    c = get(FakeArchive([prediction("a", 1), prediction("b", 1)], [answer("a", 31, True), answer("b", 40, True)]),
            job=job, today=date(2027, 1, 31))
    assert c.known == 1


def test_other_versions_other_days_and_repeats_are_left_out():
    c = get(FakeArchive([prediction("a", 1, inline=True), prediction("a", 2, inline=True),
                         prediction("b", 1, inline=True, version=V2), prediction("c", 11, inline=True)]))
    assert (c.predictions, c.known, len(c.examples)) == (1, 1, 1)


def test_days_older_than_the_retention_are_never_read():
    a = FakeArchive([prediction("a", 1, inline=True), prediction("b", 9, inline=True)])
    assert get(a, retention=20).known == 1
    assert min(d for _, d in a.read_days) == "2026-12-04"
    with pytest.raises(Refused) as e:
        get(a, retention=7)
    assert e.value.code == "not_enough_rows"


def test_a_value_of_another_type_than_declared_is_left_out():
    c = get(FakeArchive([prediction("a", 1, inline=True, x="text", place="north", ok=True, other=1.0)]))
    assert c.examples[0].features == {"place": "north", "ok": True}


def test_only_the_newest_rows_are_kept(monkeypatch):
    monkeypatch.setattr(repair, "MAX_ROWS", 3)
    a = FakeArchive([prediction(f"{d}-{s}", d, 9 - s, inline=True, x=float(d * 10 + 9 - s))
                     for d in (1, 2, 3) for s in range(2)])
    c = get(a)
    assert sorted(e.features["x"] for e in c.examples) == [29.0, 38.0, 39.0]
    assert ("p", "2026-12-01") not in a.read_days


def test_too_many_late_answers(monkeypatch):
    monkeypatch.setattr(repair_job, "MAX_ANSWERS", 1)
    with pytest.raises(Refused) as e:
        get(FakeArchive([], [answer("a", 1, True), answer("b", 1, True)]))
    assert e.value.code == "too_large"


class FakeJobs:
    def __init__(self, queue=(), inputs=(SCHEMA, SPEC, None), alive=True, stored=True):
        self.queue, self._inputs, self.alive, self.stored = list(queue), inputs, alive, stored
        self.calls = []

    def claim(self, stale):
        return self.queue.pop(0) if self.queue else None

    def inputs(self, job, attempt):
        return self._inputs

    def heartbeat(self, job, attempt):
        return self.alive

    def finish(self, job, attempt, result, file):
        self.calls.append(("finish", attempt, result, file))
        return self.stored

    def fail(self, job, attempt, code):
        self.calls.append(("fail", attempt, code))
        return self.stored

    def purge(self):
        self.calls.append(("purge",))
        return 0


@pytest.fixture
def trained(monkeypatch):
    seen = {}

    def fake(examples, schema, target, costs):
        seen.update(examples=examples, target=target, costs=costs)
        return Outcome({"best": None}, None)

    monkeypatch.setattr(repair, "repair", fake)
    return seen


def test_a_job_is_run_and_stored(trained):
    jobs = FakeJobs()
    job = Job(**{**JOB.__dict__, "costs": {"missed_yes": 5, "false_yes": 1}, "attempt": 2})
    a = FakeArchive([prediction("a", 1, inline=True), prediction("b", 1)])
    assert work(jobs, a, job, threading.Event(), 30) == "completed"
    assert jobs.calls == [("finish", 2, {"best": None, "answers": {"predictions": 2, "known": 1}}, None)]
    assert trained["target"] == TARGET and trained["costs"] == {"missed_yes": 5, "false_yes": 1}


@pytest.mark.parametrize(("error", "code"), [
    (Refused("not_enough_days"), "not_enough_days"), (ArchiveDataError("x"), "archive_unreadable"),
    (TransientArchiveError("x"), "archive_unreadable"), (MemoryError(), "too_large"),
    (ValueError("customer 4711"), "internal"),
])
def test_every_failure_has_a_code_and_no_customer_data(monkeypatch, caplog, error, code):
    def broken(*_):
        raise error

    monkeypatch.setattr(repair, "repair", broken)
    jobs = FakeJobs()
    assert work(jobs, FakeArchive(), JOB, threading.Event(), 30) == code
    assert jobs.calls == [("fail", 1, code)]
    assert "4711" not in caplog.text


def test_a_target_that_is_gone_fails():
    jobs = FakeJobs(inputs=(SCHEMA, {"targets": [{"label": "other", "task": "regression"}]}, None))
    assert work(jobs, FakeArchive(), JOB, threading.Event(), 30) == "internal"


def test_a_lost_job_stores_nothing(trained, monkeypatch):
    jobs = FakeJobs(inputs=None)
    assert work(jobs, FakeArchive(), JOB, threading.Event(), 30) == "lost" and jobs.calls == []
    # The setting was turned off, or another worker took over: the next check stops.
    monkeypatch.setattr(repair_job, "BEAT_SECONDS", 0.01)
    jobs = FakeJobs(alive=False)

    class Slow(FakeArchive):
        def read(self, tenant, files, columns):
            for i in range(1000):
                threading.Event().wait(0.005)
                yield prediction(str(i), 1) if files[0][0] == "p" else answer(str(i), 1, True)

    assert work(jobs, Slow(), JOB, threading.Event(), 30) == "lost" and jobs.calls == []
    # Fenced off at the very end.
    assert work(FakeJobs(stored=False), FakeArchive(), JOB, threading.Event(), 30) == "lost"


def test_serve_runs_every_job_and_survives_errors(trained):
    stop = threading.Event()

    class Jobs(FakeJobs):
        polls = 0

        def claim(self, stale):
            self.polls += 1
            if self.polls == 1:
                raise RuntimeError("database away")
            if not self.queue:
                stop.set()
            return super().claim(stale)

    jobs = Jobs(queue=[JOB, JOB])
    serve(jobs, FakeArchive(), stop, 30, 0.01, 900)
    assert [c[0] for c in jobs.calls] == ["purge", "finish", "finish"]


def test_settings():
    env = {"POSTGRES_PASSWORD": "p1-secret", "ARCHIVE_S3_ACCESS_KEY_ID": "k",
           "ARCHIVE_S3_SECRET_ACCESS_KEY": "s3-secret"}
    cfg = load_repair(env)
    assert cfg.pg["user"] == "fddp_repair" and cfg.stale_seconds == 900 and cfg.poll_seconds == 10
    assert "secret" not in cfg.summary()
    for key in env:
        with pytest.raises(ConfigError):
            load_repair({k: v for k, v in env.items() if k != key})
    with pytest.raises(ConfigError):
        load_repair({**env, "REPAIR_STALE_SECONDS": "30"})
