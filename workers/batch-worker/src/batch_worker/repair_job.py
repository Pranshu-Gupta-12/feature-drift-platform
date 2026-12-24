"""One repair job (Task 43, ADR-0035): collect, repair, store. No Temporal.

A job has one step, so it is claimed with a lease (migration 0042): a thread
reports every 30 s that the worker is alive, and a worker whose job was taken
over or stopped cannot store anything.

Nothing from a prediction is logged or put into an error; a failed job has a
code only.
"""

from __future__ import annotations

import heapq
import logging
import threading
import time
from collections.abc import Callable, Mapping
from contextlib import contextmanager
from dataclasses import dataclass
from datetime import UTC, date, datetime, timedelta
from typing import Any, Protocol

from . import repair
from .archive import ArchiveDataError, TransientArchiveError
from .compute import InvalidData
from .concept_job import Archive, Target, _days, _limited, _values, judge, parse_spec
from .repair import Example, Outcome, Refused

LOG = logging.getLogger("batch-worker")
MAX_ANSWERS = 2_000_000  # late answers held in memory
BEAT_SECONDS = 30
KINDS = {"number": "numeric", "string": "categorical", "boolean": "boolean"}
LABEL_COLUMNS = ["tenant_id", "model_version_id", "prediction_event_id", "labels", "occurred_at",
                 "kafka_partition", "kafka_offset"]
EXAMPLE_COLUMNS = ["tenant_id", "event_id", "model_version_id", "occurred_at", "features", "prediction",
                   "has_ground_truth", "ground_truth_labels"]


class Lost(Exception):
    """The job is no longer this worker's, or the worker is stopping."""


@dataclass(frozen=True)
class Job:
    id: str
    tenant_id: str
    model_version_id: str
    from_day: str
    to_day: str
    target: str
    costs: dict[str, float] | None
    attempt: int


class Jobs(Protocol):
    def claim(self, stale_seconds: int) -> Job | None: ...
    def inputs(self, job_id: str, attempt: int) -> tuple[Any, Any, int | None] | None: ...
    def heartbeat(self, job_id: str, attempt: int) -> bool: ...
    def finish(self, job_id: str, attempt: int, result: Mapping[str, Any], file: bytes | None) -> bool: ...
    def fail(self, job_id: str, attempt: int, code: str) -> bool: ...
    def purge(self) -> int: ...


@dataclass
class Collected:
    examples: list[Example]
    predictions: int  # of this version, on the days read
    known: int  # of them, with a usable correct answer


def collect(archive: Archive, job: Job, schema: Mapping[str, str], target: Target, lookback_days: int,
            raw_archive_days: int | None, today: date, check: Callable[[], None]) -> Collected:
    """The newest predictions of the job's days whose correct answer is known.

    Answers are matched as the nightly job does (concept_job): inline or late,
    the latest arrival wins, at most ``lookback_days`` after the prediction.
    Days older than the workspace's retention are never read."""
    tenant, version = job.tenant_id.lower(), job.model_version_id.lower()
    first, last = date.fromisoformat(job.from_day), min(date.fromisoformat(job.to_day), today)
    if raw_archive_days is not None:
        first = max(first, today - timedelta(days=raw_archive_days))
    if last < first:
        raise Refused("not_enough_rows")

    late: dict[str, tuple[tuple[int, int, int], tuple[str, Any]]] = {}
    for day in _days(first, min(last + timedelta(days=lookback_days), today)):
        for row in _limited(archive.read(tenant, archive.label_day_files(tenant, day), LABEL_COLUMNS)):
            check()
            if str(row["model_version_id"]).lower() != version:
                continue
            value = _values(row.get("labels")).get(target.label)
            if value is None:
                continue
            event = str(row["prediction_event_id"]).lower()
            order = (int(row["occurred_at_ns"]), int(row["kafka_partition"]), int(row["kafka_offset"]))
            if event not in late or order > late[event][0]:
                late[event] = (order, value)
                if len(late) > MAX_ANSWERS:
                    raise Refused("too_large")

    newest: list[tuple[int, int, Example]] = []  # a heap of at most MAX_ROWS, oldest first
    seen: set[str] = set()
    out = Collected([], 0, 0)
    for day in reversed(_days(first, last)):
        if len(newest) >= repair.MAX_ROWS:
            break
        for row in _limited(archive.read(tenant, archive.day_files(tenant, day), EXAMPLE_COLUMNS)):
            check()
            if str(row["model_version_id"]).lower() != version:
                continue
            out.predictions += 1
            at = int(row["occurred_at_ns"])
            label = None
            if row.get("has_ground_truth"):
                inline = _values(row.get("ground_truth_labels")).get(target.label)
                label = ((at, -1, -1), inline) if inline is not None else None
            event = str(row["event_id"]).lower()
            hit = late.get(event)
            if hit is not None and (hit[0][0] - at) <= (lookback_days + 1) * repair.DAY_NS and (
                    label is None or hit[0] > label[0]):
                label = hit
            judged = judge(target, label[1] if label else None, _values(row.get("prediction")))
            if judged is None:
                continue
            if event in seen:  # sent twice
                out.predictions -= 1
                continue
            seen.add(event)
            out.known += 1
            features = {name: v for name, (kind, v) in _values(row.get("features")).items()
                        if KINDS.get(schema.get(name, "")) == kind}
            item = (at, out.known, Example(at, features, *judged))
            if len(newest) < repair.MAX_ROWS:
                heapq.heappush(newest, item)
            else:
                heapq.heappushpop(newest, item)
    out.examples = [e for _, _, e in newest]
    return out


def run(archive: Archive, job: Job, inputs: tuple[Any, Any, int | None], lookback_days: int, today: date,
        check: Callable[[], None]) -> Outcome:
    schema, spec, raw_archive_days = inputs
    target = next((t for t in parse_spec(spec) if t.label == job.target), None)
    if target is None or not isinstance(schema, dict):
        raise InvalidData("the job's target is not in the performance_spec")
    got = collect(archive, job, schema, target, lookback_days, raw_archive_days, today, check)
    check()
    outcome = repair.repair(got.examples, schema, target, job.costs)
    outcome.result["answers"] = {"predictions": got.predictions, "known": got.known}
    return outcome


@contextmanager
def _alive(jobs: Jobs, job: Job, stop: threading.Event):
    """Reports every BEAT_SECONDS; yields a check that raises Lost."""
    done, lost = threading.Event(), threading.Event()

    def beat() -> None:
        while not done.wait(BEAT_SECONDS):
            try:
                if not jobs.heartbeat(job.id, job.attempt):
                    lost.set()
                    return
            except Exception as e:  # noqa: BLE001 - the next beat retries; the lease outlasts many beats
                LOG.warning("repair heartbeat failed: job=%s %s", job.id, type(e).__name__)

    def check() -> None:
        if lost.is_set() or stop.is_set():
            raise Lost

    t = threading.Thread(target=beat, daemon=True)
    t.start()
    try:
        yield check
    finally:
        done.set()
        t.join()


def work(jobs: Jobs, archive: Archive, job: Job, stop: threading.Event, lookback_days: int,
         today: date | None = None) -> str:
    """Runs one claimed job to its end; returns what became of it."""
    code = None
    started = time.monotonic()
    try:
        inputs = jobs.inputs(job.id, job.attempt)
        if inputs is None:
            raise Lost
        with _alive(jobs, job, stop) as check:
            outcome = run(archive, job, inputs, lookback_days, today or datetime.now(UTC).date(), check)
        ended = "completed" if jobs.finish(job.id, job.attempt, outcome.result, outcome.file) else "lost"
    except Lost:
        ended = "lost"
    except Refused as e:
        code = e.code
    except MemoryError:
        code = "too_large"
    except (ArchiveDataError, TransientArchiveError):
        code = "archive_unreadable"
    except Exception as e:  # noqa: BLE001 - the type only: a message may hold customer data
        LOG.error("repair job error: job=%s %s", job.id, type(e).__name__)
        code = "internal"
    if code is not None:
        ended = code if jobs.fail(job.id, job.attempt, code) else "lost"
    LOG.info("repair job ended: job=%s attempt=%d outcome=%s seconds=%d", job.id, job.attempt, ended,
             time.monotonic() - started)
    return ended


def serve(jobs: Jobs, archive: Archive, stop: threading.Event, lookback_days: int, poll_seconds: int,
          stale_seconds: int) -> None:
    """Claims and runs jobs until ``stop``; deletes expired files every hour."""
    purge_at = 0.0
    while not stop.is_set():
        job = None
        try:
            if time.monotonic() >= purge_at:
                n = jobs.purge()
                purge_at = time.monotonic() + 3600
                if n:
                    LOG.info("repair files deleted: %d", n)
            job = jobs.claim(stale_seconds)
            if job is not None:
                LOG.info("repair job started: job=%s attempt=%d", job.id, job.attempt)
                work(jobs, archive, job, stop, lookback_days)
        except Exception as e:  # noqa: BLE001 - the next poll retries
            LOG.warning("repair poll failed: %s", type(e).__name__)
            job = None
        if job is None:
            stop.wait(poll_seconds)
