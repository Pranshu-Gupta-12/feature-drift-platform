"""One tenant's concept-drift night (Task 27, ADR-0017; no Temporal here).

For arrival day D (owner decision C2):

1. Read the delayed labels that arrived on D (label archive
   ``ground_truth/tenant_id=<t>/date=<D>/``), keeping those of model
   versions with a performance_spec. Labels sent inline with a prediction
   count as arriving with it, so predictions made on D that carry labels
   make D an affected day too.
2. Find each label's prediction by ``event_id`` in the tenant's prediction
   archive for days D-lookback ... D. A label whose prediction is not found
   there, or belongs to another model version, is counted and dropped.
3. For every prediction day P that received a label: load all of P's
   predictions and every label for them (inline, and delayed ones that
   arrived P ... D); the latest arrival wins per (prediction, label name),
   ties broken by Kafka partition and offset. Compute the C4 metrics per
   target and replace P's rows (kind "metrics").
4. For every target that changed: recompute the C5 CUSUM over the 90 days
   ending at D from the stored daily values and replace each day's
   ``cusum_*`` rows (kind "cusum").
"""

from __future__ import annotations

import json
import math
import re
from collections.abc import Iterable, Iterator, Mapping
from contextlib import AbstractContextManager
from dataclasses import dataclass, field
from datetime import date, timedelta
from typing import Any, Protocol

from . import concept
from .compute import InvalidData
from .windows import map_feature

DAY = re.compile(r"^\d{4}-\d{2}-\d{2}$")
UUID = re.compile(r"^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$")
MAX_ROWS_PER_DAY = 2_000_000

SCAN_COLUMNS = ["tenant_id", "event_id", "model_version_id", "has_ground_truth"]
PREDICTION_COLUMNS = ["tenant_id", "event_id", "model_version_id", "occurred_at", "kafka_partition", "kafka_offset",
                      "prediction", "has_ground_truth", "ground_truth_labels"]


@dataclass(frozen=True)
class Target:
    label: str
    task: str  # binary | multiclass | regression
    score: str | None = None
    positive: Any = None
    threshold: float = 0.5


@dataclass
class ConceptResult:
    status: str  # done | no_spec | no_labels
    labels: int = 0
    matched: int = 0
    unmatched: int = 0
    no_spec: int = 0
    days: int = 0
    rows: int = 0
    enqueued: int = 0  # Task 29: target-days queued for alert evaluation (new values only)


def parse_spec(raw: Any) -> list[Target]:
    """A stored (registry-normalized) performance_spec as targets."""
    spec = json.loads(raw) if isinstance(raw, str | bytes) else raw
    try:
        out = []
        for t in spec["targets"]:
            out.append(Target(label=str(t["label"]), task=str(t["task"]), score=t.get("score") or None,
                              positive=t.get("positive"), threshold=float(t.get("threshold", 0.5))))
    except (KeyError, TypeError, ValueError):
        raise InvalidData("a performance_spec is malformed") from None
    if not out:
        raise InvalidData("a performance_spec has no targets")
    return out


class Archive(Protocol):
    def day_files(self, tenant_id: str, day: str) -> list[str]: ...
    def label_day_files(self, tenant_id: str, day: str) -> list[str]: ...
    def read(self, tenant_id: str, files: list[str], columns: list[str]) -> Iterator[dict[str, Any]]: ...


class ConceptSession(Protocol):
    def replace(self, model_version_id: str, label: str, day: str, kind: str,
                values: Mapping[str, tuple[float, int]]) -> None: ...
    def series(self, model_version_id: str, label: str, metric: str,
               first: str, last: str) -> list[tuple[str, float]]: ...


class ConceptStore(Protocol):
    def session(self, tenant_id: str) -> AbstractContextManager[ConceptSession]: ...


class AlertQueue(Protocol):
    def enqueue(self, tenant_id: str, model_version_id: str, label: str, day: str,
                values: Mapping[str, float]) -> bool: ...


@dataclass
class ConceptDeps:
    archive: Archive
    store: ConceptStore
    lookback_days: int = 30
    min_labels: int = 30
    # Task 29 (ADR-0019): where written target-days are queued for alert
    # evaluation (migration 0030); None = no queue.
    queue: AlertQueue | None = None


@dataclass
class _Label:
    arrival_ns: int
    partition: int
    offset: int
    labels: dict[str, tuple[str, Any]]  # name -> (kind, value)


@dataclass
class _Merged:
    version: str
    prediction: dict[str, tuple[str, Any]]
    labels: dict[str, tuple[tuple[int, int, int], tuple[str, Any]]] = field(default_factory=dict)

    def put(self, order: tuple[int, int, int], name: str, value: tuple[str, Any]) -> None:
        cur = self.labels.get(name)
        if cur is None or order > cur[0]:
            self.labels[name] = (order, value)


def _values(entries: Iterable[Mapping[str, Any]] | None) -> dict[str, tuple[str, Any]]:
    out: dict[str, tuple[str, Any]] = {}
    for fv in entries or ():
        m = map_feature(fv)
        if m is not None:
            out[str(fv["name"])] = m
    return out


def _days(first: date, last: date) -> list[str]:
    return [(first + timedelta(days=i)).isoformat() for i in range((last - first).days + 1)]


def _limited(rows: Iterable[dict[str, Any]]) -> Iterator[dict[str, Any]]:
    for n, row in enumerate(rows, start=1):
        if n > MAX_ROWS_PER_DAY:
            raise InvalidData(f"more than {MAX_ROWS_PER_DAY} archived rows in one day")
        yield row


def judge(target: Target, label: tuple[str, Any] | None,
          prediction: Mapping[str, tuple[str, Any]]) -> tuple[Any, Any, float | None] | None:
    """(truth, answer, score) of one labelled prediction, or None if the
    target cannot be judged on it. Yes/no answers are bool: is it the positive
    answer. ``label`` and the values of ``prediction`` are (kind, value)."""
    if label is None:
        return None
    kind, value = label
    pv = prediction.get(target.label)
    if target.task == "binary":
        if isinstance(target.positive, bool) != (kind == "boolean") or kind not in ("boolean", "categorical"):
            return None
        truth = value == target.positive
        if target.score:
            sc = prediction.get(target.score)
            if sc is None or sc[0] != "numeric" or not math.isfinite(sc[1]) or not 0.0 <= sc[1] <= 1.0:
                return None
            return truth, sc[1] >= target.threshold, float(sc[1])
        if pv is None or pv[0] != kind:
            return None
        return truth, pv[1] == target.positive, None
    if target.task == "regression":
        if kind != "numeric" or pv is None or pv[0] != "numeric":
            return None
        if not math.isfinite(value) or not math.isfinite(pv[1]):
            return None
        return float(value), float(pv[1]), None
    if kind != "categorical" or pv is None or pv[0] != "categorical":
        return None
    return value, pv[1], None


def compute_target(target: Target, merged: list[_Merged], min_labels: int) -> dict[str, tuple[float, int]]:
    """The C4 metrics of one target over one day's labelled predictions."""
    y_true: list[Any] = []
    y_pred: list[Any] = []
    scores: list[float] = []
    for m in merged:
        lab = m.labels.get(target.label)
        judged = judge(target, lab[1] if lab else None, m.prediction)
        if judged is None:
            continue
        y_true.append(judged[0])
        y_pred.append(judged[1])
        if judged[2] is not None:
            scores.append(judged[2])
    n = len(y_true)
    if n == 0:
        return {}
    out: dict[str, tuple[float, int]] = {"label_count": (float(n), n)}
    if n < min_labels:
        return out
    if target.task == "binary":
        vals = concept.binary_metrics(y_true, y_pred, scores if target.score else None)
    elif target.task == "regression":
        vals = concept.regression_metrics(y_true, y_pred)
    else:
        vals = concept.multiclass_metrics(y_true, y_pred)
    for name, v in vals.items():
        if math.isfinite(v):
            out[name] = (float(v), n)
    return out


def validate(tenant_id: str, day: str) -> date:
    if not UUID.match(tenant_id) or not DAY.match(day):
        raise InvalidData("tenant or day is malformed")
    try:
        return date.fromisoformat(day)
    except ValueError:
        raise InvalidData("day is not a calendar date") from None


def run_concept_day(deps: ConceptDeps, tenant_id: str, day: str,
                    specs: Mapping[str, list[Target]]) -> ConceptResult:
    """``specs`` maps this tenant's model versions to their targets."""
    d = validate(tenant_id, day)
    tenant = tenant_id.lower()
    if not specs:
        return ConceptResult(status="no_spec")
    res = ConceptResult(status="no_labels")
    lookback = deps.lookback_days

    # 1. labels that arrived on D
    new: list[tuple[str, str]] = []  # (prediction event id, version)
    for row in _limited(deps.archive.read(tenant, deps.archive.label_day_files(tenant, day),
                                          ["tenant_id", "model_version_id", "prediction_event_id"])):
        res.labels += 1
        v = str(row["model_version_id"]).lower()
        if v not in specs:
            res.no_spec += 1
            continue
        new.append((str(row["prediction_event_id"]).lower(), v))
    needed = {e for e, _ in new}

    # 2. find their predictions (and inline labels on D)
    first = d - timedelta(days=lookback)
    found: dict[str, tuple[str, str]] = {}  # event id -> (prediction day, version)
    affected: set[tuple[str, str]] = set()  # (version, prediction day)
    for pday in _days(first, d):
        for row in _limited(deps.archive.read(tenant, deps.archive.day_files(tenant, pday), SCAN_COLUMNS)):
            eid = str(row["event_id"]).lower()
            v = str(row["model_version_id"]).lower()
            if eid in needed:
                found[eid] = (pday, v)
            if pday == day and row.get("has_ground_truth") and v in specs:
                affected.add((v, pday))
    for eid, v in new:
        hit = found.get(eid)
        if hit is None or hit[1] != v:
            res.unmatched += 1
            continue
        res.matched += 1
        affected.add((v, hit[0]))
    if not affected:
        return res

    # 3. every delayed label that may apply to the affected days
    min_day = min(date.fromisoformat(p) for _, p in affected)
    index: dict[str, list[_Label]] = {}
    for lday in _days(min_day, d):
        cols = ["tenant_id", "model_version_id", "prediction_event_id", "labels", "occurred_at",
                "kafka_partition", "kafka_offset"]
        for row in _limited(deps.archive.read(tenant, deps.archive.label_day_files(tenant, lday), cols)):
            if str(row["model_version_id"]).lower() not in specs:
                continue
            index.setdefault(str(row["prediction_event_id"]).lower(), []).append(_Label(
                int(row["occurred_at_ns"]), int(row["kafka_partition"]), int(row["kafka_offset"]),
                _values(row.get("labels"))))

    changed: set[tuple[str, str]] = set()  # (version, label)
    written: dict[tuple[str, str, str], dict[str, float]] = {}  # (version, label, day) -> values (Task 29)
    with deps.store.session(tenant) as s:
        for pday in sorted({p for _, p in affected}):
            versions = {v for v, p in affected if p == pday}
            merged: dict[str, _Merged] = {}
            seen: set[tuple[int, int]] = set()
            for row in _limited(deps.archive.read(tenant, deps.archive.day_files(tenant, pday), PREDICTION_COLUMNS)):
                v = str(row["model_version_id"]).lower()
                if v not in versions:
                    continue
                coord = (int(row["kafka_partition"]), int(row["kafka_offset"]))
                if coord in seen:
                    continue
                seen.add(coord)
                eid = str(row["event_id"]).lower()
                m = merged.setdefault(eid, _Merged(version=v, prediction=_values(row.get("prediction"))))
                if row.get("has_ground_truth"):
                    order = (int(row["occurred_at_ns"]), -1, -1)
                    for name, val in _values(row.get("ground_truth_labels")).items():
                        m.put(order, name, val)
            pdate = date.fromisoformat(pday)
            for eid, m in merged.items():
                for lab in index.get(eid, ()):
                    arrival_day = date.fromordinal(date(1970, 1, 1).toordinal() + lab.arrival_ns // 86_400_000_000_000)
                    if (arrival_day - pdate).days > lookback:
                        continue
                    for name, val in lab.labels.items():
                        m.put((lab.arrival_ns, lab.partition, lab.offset), name, val)
            for v in sorted(versions):
                day_rows = [m for m in merged.values() if m.version == v]
                for t in specs[v]:
                    values = compute_target(t, day_rows, deps.min_labels)
                    s.replace(v, t.label, pday, "metrics", values)
                    res.rows += len(values)
                    changed.add((v, t.label))
                    if values:
                        written.setdefault((v, t.label, pday), {}).update({k: x for k, (x, _n) in values.items()})
            res.days += 1

        # 4. the CUSUM of every changed target over the 90 days ending at D
        window = _days(d - timedelta(days=concept.CUSUM_WINDOW_DAYS - 1), d)
        for v, label in sorted(changed):
            stats: dict[str, dict[str, tuple[float, int]]] = {}
            for metric, direction in concept.CUSUM_OF.items():
                series = s.series(v, label, metric, window[0], window[-1])
                cs = concept.cusum([x for _, x in series], direction, relative=metric in concept.CUSUM_RELATIVE)
                if cs is None:
                    continue
                for (sday, _), stat in zip(series, cs, strict=True):
                    stats.setdefault(sday, {})["cusum_" + metric] = (float(stat), 0)
            for wday in window:
                s.replace(v, label, wday, "cusum", stats.get(wday, {}))
                res.rows += len(stats.get(wday, {}))
                if stats.get(wday):
                    written.setdefault((v, label, wday), {}).update({k: x for k, (x, _n) in stats[wday].items()})

    # 5. Task 29: queue the written target-days of the revision window for alert
    #    evaluation, after the metrics committed (a crash in between is repaired by
    #    the next night's recompute; a repeated enqueue of the same values is a no-op)
    if deps.queue is not None:
        oldest = d - timedelta(days=lookback)
        for (v, label, wday), vals in sorted(written.items()):
            if date.fromisoformat(wday) < oldest:
                continue
            if deps.queue.enqueue(tenant, v, label, wday, vals):
                res.enqueued += 1
    res.status = "done"
    return res
