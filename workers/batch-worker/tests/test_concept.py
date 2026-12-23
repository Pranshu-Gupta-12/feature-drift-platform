"""Task 27 (ADR-0017): concept metrics, CUSUM and the label join."""

from __future__ import annotations

import math
from contextlib import contextmanager
from typing import Any

import pytest

from batch_worker import concept
from batch_worker.compute import InvalidData
from batch_worker.concept_job import ConceptDeps, Target, compute_target, parse_spec, run_concept_day

T = "11111111-1111-4111-8111-111111111111"
V = "22222222-2222-4222-8222-222222222222"
V2 = "33333333-3333-4333-8333-333333333333"
NS = 1_000_000_000
DAY = 86_400


# ---- metrics against hand-computed values ----

def test_binary_metrics_hand_computed():
    y = [True, True, False, False, True]
    p = [True, False, False, True, True]
    s = [0.9, 0.4, 0.2, 0.6, 0.8]
    m = concept.binary_metrics(y, p, s)
    assert m["accuracy"] == pytest.approx(3 / 5)
    # tp=2 fp=1 fn=1 -> f1 = 4/6
    assert m["f1"] == pytest.approx(4 / 6)
    # positives' scores 0.9 0.4 0.8 vs negatives 0.2 0.6: pairs won 5 of 6
    assert m["auc"] == pytest.approx(5 / 6)
    assert m["brier"] == pytest.approx(((0.1) ** 2 + 0.6 ** 2 + 0.2 ** 2 + 0.6 ** 2 + 0.2 ** 2) / 5)
    # bins: 0.2 (bin 2, y0), 0.4 (bin 4, y1), 0.6 (bin 6, y0), 0.8 (bin 8, y1), 0.9 (bin 9, y1)
    want_ece = (abs(0 - 0.2) + abs(1 - 0.4) + abs(0 - 0.6) + abs(1 - 0.8) + abs(1 - 0.9)) / 5
    assert m["ece"] == pytest.approx(want_ece)


def test_auc_with_ties_uses_average_ranks():
    import numpy as np

    t = np.array([True, False, True, False])
    s = np.array([0.5, 0.5, 0.7, 0.3])
    # pairs (pos, neg): (0.5,0.5)=0.5 (0.5,0.3)=1 (0.7,0.5)=1 (0.7,0.3)=1 -> 3.5/4
    assert concept.auc(t, s) == pytest.approx(3.5 / 4)


def test_binary_skips_undefined_metrics():
    m = concept.binary_metrics([False, False], [False, False], [0.1, 0.2])
    assert "f1" not in m  # no positive anywhere
    assert "auc" not in m  # one class only
    assert m["accuracy"] == 1.0 and "brier" in m and "ece" in m
    assert set(concept.binary_metrics([True], [True])) == {"accuracy", "f1"}  # no score metrics without score


def test_ece_score_one_lands_in_last_bin():
    import numpy as np

    assert concept.ece(np.array([True]), np.array([1.0])) == pytest.approx(0.0)


def test_multiclass_metrics_hand_computed():
    y = ["a", "a", "b", "c"]
    p = ["a", "b", "b", "a"]
    m = concept.multiclass_metrics(y, p)
    assert m["accuracy"] == pytest.approx(2 / 4)
    # a: tp1 fp1 fn1 -> 0.5; b: tp1 fp1 fn0 -> 2/3; c: tp0 fp0 fn1 -> 0
    assert m["macro_f1"] == pytest.approx((0.5 + 2 / 3 + 0) / 3)


# ---- CUSUM ----

def test_cusum_needs_reference_days():
    assert concept.cusum([0.9] * 13, "down") is None


def test_cusum_flat_then_drop_crosses_h():
    series = [0.90, 0.91, 0.89, 0.90, 0.92, 0.88, 0.90, 0.91, 0.89, 0.90, 0.90, 0.91, 0.89, 0.90] + [0.80] * 6
    s = concept.cusum(series, "down")
    assert s is not None and len(s) == len(series)
    assert max(s[:14]) < concept.CUSUM_H
    first = next(i for i, v in enumerate(s) if v >= concept.CUSUM_H)
    assert first >= 14
    assert all(b >= a for a, b in zip(s[14:], s[15:], strict=False))  # keeps rising while worse


def test_cusum_direction_up_for_brier_and_floor():
    flat = [0.1] * 14 + [0.1, 0.2]
    up = concept.cusum(flat, "up")
    down = concept.cusum(flat, "down")
    # spread floored at 0.01: +0.1 is 10 spreads -> 9.5 after slack
    assert up[-1] == pytest.approx(9.5)
    assert down[-1] == 0.0
    with pytest.raises(ValueError):
        concept.cusum(flat, "sideways")


# ---- spec parsing and one target ----

def test_parse_spec_and_malformed():
    ts = parse_spec('{"targets":[{"label":"y","task":"binary","positive":true,"threshold":0.5,"score":"p"}]}')
    assert ts == [Target("y", "binary", "p", True, 0.5)]
    with pytest.raises(InvalidData):
        parse_spec('{"targets":[{"task":"binary"}]}')
    with pytest.raises(InvalidData):
        parse_spec('{"targets":[]}')


# ---- the join (fake archive and store) ----

def nv(name: str, value: Any) -> dict[str, Any]:
    base = {"name": name, "kind": "unset", "numeric": None, "categorical": None, "boolean": None}
    if isinstance(value, bool):
        base.update(kind="boolean", boolean=value)
    elif isinstance(value, int | float):
        base.update(kind="numeric", numeric=float(value))
    else:
        base.update(kind="categorical", categorical=value)
    return base


class FakeArchive:
    def __init__(self):
        self.pred: dict[str, list[dict[str, Any]]] = {}
        self.lab: dict[str, list[dict[str, Any]]] = {}
        self.offset = 0

    def add_prediction(self, day: str, t_sec: int, eid: str, score: float, y_pred: bool, version: str = V,
                       inline: dict[str, Any] | None = None, tenant: str = T):
        self.offset += 1
        self.pred.setdefault(day, []).append({
            "tenant_id": tenant, "event_id": eid, "model_version_id": version, "occurred_at_ns": t_sec * NS,
            "kafka_partition": 0, "kafka_offset": self.offset,
            "prediction": [nv("score", score), nv("y", y_pred)],
            "has_ground_truth": inline is not None,
            "ground_truth_labels": [nv(k, v) for k, v in (inline or {}).items()]})

    def add_label(self, day: str, t_sec: int, eid: str, labels: dict[str, Any], version: str = V):
        self.offset += 1
        self.lab.setdefault(day, []).append({
            "tenant_id": T, "model_version_id": version, "prediction_event_id": eid, "occurred_at_ns": t_sec * NS,
            "kafka_partition": 1, "kafka_offset": self.offset, "labels": [nv(k, v) for k, v in labels.items()]})

    def day_files(self, tenant_id, day):
        return [f"p/{day}"] if day in self.pred else []

    def label_day_files(self, tenant_id, day):
        return [f"l/{day}"] if day in self.lab else []

    def read(self, tenant_id, files, columns):
        for f in files:
            kind, day = f.split("/")
            for r in (self.pred if kind == "p" else self.lab)[day]:
                assert r["tenant_id"] == tenant_id
                yield {k: v for k, v in r.items() if k in columns or k == "occurred_at_ns"}


class FakeSession:
    def __init__(self, store):
        self.store = store

    def replace(self, version, label, day, kind, values):
        names = concept.METRIC_NAMES if kind == "metrics" else tuple("cusum_" + m for m in concept.CUSUM_OF)
        for n in names:
            self.store.rows.pop((version, label, day, n), None)
        for n, v in values.items():
            assert n in names
            self.store.rows[(version, label, day, n)] = v

    def series(self, version, label, metric, first, last):
        return sorted((d, v[0]) for (vv, ll, d, n), v in self.store.rows.items()
                      if vv == version and ll == label and n == metric and first <= d <= last)


class FakeStore:
    def __init__(self):
        self.rows: dict[tuple[str, str, str, str], tuple[float, int]] = {}
        self.tenants: list[str] = []

    @contextmanager
    def session(self, tenant_id):
        self.tenants.append(tenant_id)
        yield FakeSession(self)


SPEC = {V: [Target("y", "binary", "score", True, 0.5)]}
D0 = 1_765_756_800  # 2025-12-15


def eid(i: int) -> str:
    return f"00000000-0000-4000-8000-{i:012d}"


def test_join_metrics_corrections_and_drops():
    a, st = FakeArchive(), FakeStore()
    # 40 predictions on 2025-12-15, scores alternate high/low
    for i in range(40):
        a.add_prediction("2025-12-15", D0 + i, eid(i), 0.9 if i % 2 else 0.1, i % 2 == 1)
    # labels arrive on 2025-12-16: truth = odd index (perfect), except i=0 labelled True first then corrected
    for i in range(40):
        a.add_label("2025-12-16", D0 + DAY + 10, eid(i), {"y": i % 2 == 1 or i == 0})
    a.add_label("2025-12-16", D0 + DAY + 20, eid(0), {"y": False})  # later arrival wins
    a.add_label("2025-12-16", D0 + DAY + 30, eid(999), {"y": True})  # unknown prediction
    a.add_label("2025-12-16", D0 + DAY + 40, eid(1), {"y": True}, version=V2)  # other version: no spec
    res = run_concept_day(ConceptDeps(a, st, lookback_days=30, min_labels=30), T, "2025-12-16", SPEC)
    assert res.status == "done" and res.labels == 43 and res.matched == 41 and res.unmatched == 1 and res.no_spec == 1
    got = {n: v for (vv, ll, d, n), v in st.rows.items() if d == "2025-12-15"}
    assert got["label_count"] == (40.0, 40)
    assert got["accuracy"] == (1.0, 40)  # the correction made i=0 right
    assert got["auc"][0] == pytest.approx(1.0)
    assert got["f1"][0] == pytest.approx(1.0)
    assert st.tenants == [T]


def test_below_minimum_only_label_count_and_inline_labels_count():
    a, st = FakeArchive(), FakeStore()
    for i in range(5):
        a.add_prediction("2025-12-15", D0 + i, eid(i), 0.8, True, inline={"y": True})
    res = run_concept_day(ConceptDeps(a, st, min_labels=30), T, "2025-12-15", SPEC)
    assert res.status == "done"
    got = {n: v for (vv, ll, d, n), v in st.rows.items() if d == "2025-12-15"}
    assert got == {"label_count": (5.0, 5)}


def test_delayed_label_beats_inline_and_lookback_limits_join():
    a, st = FakeArchive(), FakeStore()
    a.add_prediction("2025-12-15", D0, eid(1), 0.9, True, inline={"y": True})
    a.add_label("2025-12-16", D0 + DAY, eid(1), {"y": False})
    run_concept_day(ConceptDeps(a, st, lookback_days=30, min_labels=1), T, "2025-12-16", SPEC)
    assert st.rows[(V, "y", "2025-12-15", "accuracy")] == (0.0, 1)
    # a label 31 days after its prediction is outside a 30-day lookback
    a2, st2 = FakeArchive(), FakeStore()
    a2.add_prediction("2025-11-14", D0 - 31 * DAY, eid(2), 0.9, True)
    a2.add_label("2025-12-15", D0, eid(2), {"y": True})
    res = run_concept_day(ConceptDeps(a2, st2, lookback_days=30, min_labels=1), T, "2025-12-15", SPEC)
    assert res.unmatched == 1 and res.matched == 0 and not st2.rows


def test_cusum_rows_written_from_stored_series():
    a, st = FakeArchive(), FakeStore()
    # 20 earlier days of accuracy 0.9 already stored, then a bad day
    for k in range(20):
        day = f"2025-11-{k + 6:02d}"
        st.rows[(V, "y", day, "accuracy")] = (0.9 if k % 2 else 0.91, 50)
    for i in range(40):
        a.add_prediction("2025-12-15", D0 + i, eid(i), 0.9, True, inline={"y": i < 20})  # accuracy 0.5
    run_concept_day(ConceptDeps(a, st, min_labels=30), T, "2025-12-15", SPEC)
    cus = st.rows[(V, "y", "2025-12-15", "cusum_accuracy")][0]
    assert cus >= concept.CUSUM_H
    assert (V, "y", "2025-11-06", "cusum_accuracy") in st.rows


def test_no_spec_and_bad_input():
    a, st = FakeArchive(), FakeStore()
    assert run_concept_day(ConceptDeps(a, st), T, "2025-12-15", {}).status == "no_spec"
    assert run_concept_day(ConceptDeps(a, st), T, "2025-12-15", SPEC).status == "no_labels"
    with pytest.raises(InvalidData):
        run_concept_day(ConceptDeps(a, st), "x", "2025-12-15", SPEC)
    with pytest.raises(InvalidData):
        run_concept_day(ConceptDeps(a, st), T, "2025-02-30", SPEC)


def test_compute_target_multiclass_and_wrong_types_skipped():
    from batch_worker.concept_job import _Merged

    rows = [_Merged(V, {"seg": ("categorical", "a")}, {"seg": ((1, 0, 0), ("categorical", "a"))}),
            _Merged(V, {"seg": ("categorical", "b")}, {"seg": ((1, 0, 0), ("categorical", "a"))}),
            _Merged(V, {"seg": ("numeric", 1.0)}, {"seg": ((1, 0, 0), ("categorical", "a"))})]
    out = compute_target(Target("seg", "multiclass"), rows, min_labels=1)
    assert out["label_count"] == (2.0, 2) and out["accuracy"] == (0.5, 2)
    assert all(math.isfinite(v[0]) for v in out.values())


class FakeQueue:
    """Task 29: concept_enqueue (0030); a repeated (target-day, values) is not new."""

    def __init__(self):
        self.items: dict[tuple[str, str, str, str], list[dict[str, float]]] = {}

    def enqueue(self, tenant_id, model_version_id, label, day, values):
        key = (tenant_id, model_version_id, label, day)
        seen = self.items.setdefault(key, [])
        if dict(values) in seen:
            return False
        seen.append(dict(values))
        return True


def test_written_target_days_are_queued_once_per_values():
    a, st, qu = FakeArchive(), FakeStore(), FakeQueue()
    for k in range(20):
        st.rows[(V, "y", f"2025-11-{k + 6:02d}", "accuracy")] = (0.9 if k % 2 else 0.91, 50)
    for i in range(40):
        a.add_prediction("2025-12-15", D0 + i, eid(i), 0.9, True, inline={"y": i < 20})
    res = run_concept_day(ConceptDeps(a, st, queue=qu, min_labels=30), T, "2025-12-15", SPEC)
    today = qu.items[(T, V, "y", "2025-12-15")][0]
    assert today["accuracy"] == 0.5 and today["label_count"] == 40.0 and today["cusum_accuracy"] >= concept.CUSUM_H
    # only days inside the 30-day revision window are queued
    assert all(d >= "2025-11-15" for (_t, _v, _l, d) in qu.items)
    assert res.enqueued == sum(len(v) for v in qu.items.values()) > 0
    # a re-run with the same values queues nothing new
    again = run_concept_day(ConceptDeps(a, st, queue=qu, min_labels=30), T, "2025-12-15", SPEC)
    assert again.enqueued == 0
    # without a queue nothing is queued (and nothing fails)
    assert run_concept_day(ConceptDeps(a, st, min_labels=30), T, "2025-12-15", SPEC).enqueued == 0


# ---- Task 39B (ADR-0030): regression targets ----

def test_regression_metrics_hand_computed():
    m = concept.regression_metrics([10.0, 20.0, 30.0, 40.0], [12.0, 19.0, 33.0, 40.0])  # errors +2 -1 +3 0
    assert m == {"mae": pytest.approx(1.5), "rmse": pytest.approx(math.sqrt(14 / 4)), "bias": pytest.approx(1.0)}
    assert concept.regression_metrics([], []) == {}


def _merged(truth, pred, kind="numeric"):
    from batch_worker.concept_job import _Merged

    m = _Merged(version=V, prediction={"price": ("numeric", pred)})
    m.put((0, 0, 0), "price", (kind, truth))
    return m


def test_compute_target_regression():
    t = parse_spec('{"targets":[{"label":"price","task":"regression"}]}')[0]
    rows = [_merged(100.0 + i, 101.0 + i) for i in range(30)]
    got = compute_target(t, rows, 30)
    assert {k: v[0] for k, v in got.items()} == {"label_count": 30.0, "mae": 1.0, "rmse": 1.0, "bias": 1.0}
    assert all(n == 30 for _, n in got.values())
    assert set(compute_target(t, rows[:29], 30)) == {"label_count"}  # below the minimum
    # a label or prediction that is not a finite number does not count
    odd = [_merged("a", 1.0, "categorical"), _merged(1.0, math.inf), _merged(math.nan, 1.0)]
    assert compute_target(t, rows + odd, 30) == got
    # squares beyond a double: rmse is left out, the rest stays
    assert "rmse" not in compute_target(t, [_merged(0.0, 1e200) for _ in range(30)], 30)


@pytest.mark.parametrize("unit", [0.001, 1.0, 1e6])
def test_regression_cusum_does_not_depend_on_the_unit(unit):
    series = [10.0, 10.1, 9.9, 10.0, 10.2, 9.8, 10.0] * 2 + [10.1, 9.9]
    steady = concept.cusum([v * unit for v in series], "up", relative=True)
    worse = concept.cusum([v * unit for v in series + [14.0] * 3], "up", relative=True)
    assert max(steady) < 1 and worse[-1] >= concept.CUSUM_H
    assert worse == pytest.approx(concept.cusum(series + [14.0] * 3, "up", relative=True))
    assert max(concept.cusum([v * unit for v in series + [6.0] * 3], "up", relative=True)) < 1  # better is not worse


def test_regression_cusum_is_capped_without_reference_error():
    s = concept.cusum([0.0] * 14 + [1.0, 1e300], "up", relative=True)
    assert s[13] == 0.0 and s[14:] == [concept.CUSUM_MAX] * 2


def test_bias_has_no_cusum():
    assert "bias" not in concept.CUSUM_OF and concept.CUSUM_OF["mae"] == concept.CUSUM_OF["rmse"] == "up"
