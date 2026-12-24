"""Task 43 (ADR-0035): training a replacement model and comparing it fairly.

All data is made up. ``world(kind, ...)`` draws rows whose true answer follows
one pattern while the current model still answers by another one.
"""

from __future__ import annotations

import json
import os

import numpy as np
import pytest

from batch_worker import repair  # before onnxruntime: it switches the usage reports off

pytest.importorskip("sklearn")
pytest.importorskip("skl2onnx")
ort = pytest.importorskip("onnxruntime")

from batch_worker.concept_job import Target  # noqa: E402
from batch_worker.repair import Example, Refused  # noqa: E402

SCHEMA = {"amount": "number", "age": "number", "place": "string", "member": "boolean"}
DAY_NS = 86_400 * 1_000_000_000
TARGETS = {
    "binary": Target("bad", "binary", score="risk", positive=True, threshold=0.5),
    "multiclass": Target("size", "multiclass"),
    "regression": Target("price", "regression"),
}


def test_onnxruntime_does_not_report_its_use():
    assert os.environ["ORT_DISABLE_TELEMETRY"] == "1"


def world(kind: str, n: int = 3000, seed: int = 0, changed: bool = True, days: int = 10,
          shift: float = 0.0) -> list[Example]:
    rng = np.random.default_rng(seed)
    out = []
    for i in range(n):
        amount, age = float(np.round(rng.lognormal(8, 1.2), 2)), float(rng.normal(40, 12))
        place, member = str(rng.choice(["north", "south", "east"])), bool(rng.random() < 0.4)
        la, home = np.log(amount) - 8, {"north": 1.0, "south": -1.0}.get(place, 0.0)
        before = la + home + (age - 40) / 12
        now = (-la - home + (age - 40) / 12 + 0.8 * member if changed else before) + shift + rng.normal(0, 0.3)
        features = {"amount": amount, "place": place, "member": member}
        if rng.random() > 0.05:
            features["age"] = age
        if kind == "binary":
            risk = float(1 / (1 + np.exp(-2 * before)))
            truth, predicted, score = bool(now > 0), risk >= 0.5, risk
        elif kind == "multiclass":
            names = ("small", "medium", "large")
            truth, predicted, score = names[int(np.digitize(now, [-0.6, 0.6]))], \
                names[int(np.digitize(before, [-0.6, 0.6]))], None
        else:
            truth, predicted, score = 1000 + 100 * float(now), 1000 + 100 * float(before), None
        out.append(Example(at=int(i * days * DAY_NS / n), features=features, truth=truth, predicted=predicted,
                           score=score))
    return out


def by_name(outcome):
    return {c["name"]: c for c in outcome.result["candidates"]}


def ask(content: bytes, rows: list[dict]):
    """Uses the file as a company would: one input per feature, by its name."""
    s = ort.InferenceSession(content, providers=["CPUExecutionProvider"])
    feed = {}
    for i in s.get_inputs():
        if i.type == "tensor(string)":
            feed[i.name] = np.array([[str(r.get(i.name, ""))] for r in rows], dtype=object)
        else:
            feed[i.name] = np.array([[float(r[i.name]) if i.name in r else np.nan] for r in rows], dtype=np.float32)
    names = [o.name for o in s.get_outputs()]
    return dict(zip(names, s.run(names, feed), strict=True))


@pytest.mark.parametrize("kind", ["binary", "multiclass", "regression"])
def test_a_changed_pattern_is_repaired(kind):
    data = world(kind)
    o = repair.repair(data, SCHEMA, TARGETS[kind])
    c = by_name(o)
    assert o.result["best"] == "new_model" and c["new_model"]["better"] is True
    assert c["new_model"]["gain"]["low"] > 0
    assert o.file is not None and len(o.file) == o.result["file"]["bytes"]
    assert o.result["rows"] == {"used": 3000, "learn": 1800, "tune": 600, "test": 600}
    # The file alone gives a person the same quality on the test rows.
    test = sorted(data, key=lambda e: e.at)[2400:]
    answer = ask(o.file, [e.features for e in test])["answer"].ravel()
    if kind == "regression":
        mae = float(np.mean([abs(a - e.truth) for a, e in zip(answer, test, strict=True)]))
        assert mae == pytest.approx(c["new_model"]["metrics"]["mae"], rel=1e-4)
    else:
        right = [(bool(a) if kind == "binary" else a) == e.truth for a, e in zip(answer, test, strict=True)]
        assert float(np.mean(right)) == pytest.approx(c["new_model"]["metrics"]["accuracy"])
    json.dumps(o.result, allow_nan=False)


@pytest.mark.parametrize("kind", ["binary", "multiclass", "regression"])
def test_nothing_changed_means_no_better_model(kind):
    better = 0
    for seed in range(4):
        o = repair.repair(world(kind, n=1500, seed=seed, changed=False), SCHEMA, TARGETS[kind])
        if o.result["best"] is not None:
            better += 1
        else:
            assert o.file is None and "file" not in o.result
    assert better <= 1


def test_quick_fix_when_only_the_level_moved():
    o = repair.repair(world("binary", changed=False, shift=1.2), SCHEMA, TARGETS["binary"])
    q = by_name(o)["quick_fix"]
    assert q["better"] is True and q["cut_off"] < 0.5
    o = repair.repair(world("regression", changed=False, shift=2.0), SCHEMA, TARGETS["regression"])
    q = by_name(o)["quick_fix"]
    assert q["better"] is True and q["add"] == pytest.approx(200, abs=10)
    assert "quick_fix" not in by_name(repair.repair(world("multiclass"), SCHEMA, TARGETS["multiclass"]))


def test_without_a_stored_score_there_is_no_quick_fix():
    data = [Example(e.at, e.features, e.truth, e.predicted, None) for e in world("binary")]
    o = repair.repair(data, SCHEMA, Target("bad", "binary", positive=True))
    assert "quick_fix" not in by_name(o) and o.result["best"] == "new_model"


def test_costs_decide_when_given():
    data = world("binary")
    plain = by_name(repair.repair(data, SCHEMA, TARGETS["binary"]))["new_model"]
    o = repair.repair(data, SCHEMA, TARGETS["binary"], {"missed_yes": 100.0, "false_yes": 1.0})
    c = by_name(o)["new_model"]
    assert o.result["measure"] == "cost_per_row"
    assert c["metrics"]["missed_yes"] <= plain["metrics"]["missed_yes"] and c["cut_off"] <= plain["cut_off"]
    m = c["metrics"]
    assert m["cost_per_row"] == pytest.approx((100 * m["missed_yes"] + m["false_yes"]) / 600)


def test_rare_yes_is_not_answered_by_never_saying_yes():
    data = world("binary", n=12000, seed=3, shift=-4.0)
    share = float(np.mean([e.truth for e in data]))
    assert 0.01 < share < 0.08
    o = repair.repair(data, SCHEMA, TARGETS["binary"])
    c = by_name(o)
    assert o.result["measure"] == "macro_f1"
    assert c["simple_guess"]["metrics"]["macro_f1"] <= 0.5 < c["new_model"]["metrics"]["macro_f1"]
    assert c["new_model"]["metrics"]["f1"] > 0.5


def test_identifier_columns_do_not_break_or_bloat_the_file():
    data = world("binary")
    for i, e in enumerate(data):
        e.features["customer"] = f"customer-{i}"
        e.features["vector"] = None
    o = repair.repair(data, {**SCHEMA, "customer": "string", "vector": "number-array"}, TARGETS["binary"])
    assert {(x["name"], x["reason"]) for x in o.result["left_out"]} == {
        ("customer", "no_common_words"), ("vector", "unsupported")}
    assert [i["name"] for i in o.result["inputs"]] == ["age", "amount", "member", "place"]
    assert len(o.file) < 2_000_000 and b"customer-7" not in o.file


def test_a_group_the_old_model_never_answered():
    data = world("multiclass")
    for e in data:
        if e.truth == "large":
            e.truth = "huge"
    o = repair.repair(data, SCHEMA, TARGETS["multiclass"])
    assert o.result["best"] == "new_model" and o.result["groups"] == ["huge", "medium", "small"]


def test_feature_names_that_clash_with_the_files_own_names():
    data = world("binary", n=1500)
    schema = {"answer": "number", "score": "string", "label": "boolean", "probabilities": "number"}
    for e in data:
        f = e.features
        e.features = {"answer": f["amount"], "score": f["place"], "label": f["member"]}
        if "age" in f:
            e.features["probabilities"] = f["age"]
    o = repair.repair(data, schema, TARGETS["binary"])
    s = ort.InferenceSession(o.file, providers=["CPUExecutionProvider"])
    assert sorted(i.name for i in s.get_inputs()) == sorted(schema)
    assert [x.name for x in s.get_outputs()] == ["answer_", "score_"] == [x["name"] for x in o.result["outputs"]]


def test_unseen_words_and_missing_values_are_answered():
    o = repair.repair(world("regression"), SCHEMA, TARGETS["regression"])
    out = ask(o.file, [{"amount": 10.0, "place": "never seen \u00e9"}, {}])
    assert np.isfinite(out["answer"]).all() and out["answer"].shape == (2, 1)


@pytest.mark.parametrize(("change", "code"), [
    (lambda d: d[:999], "not_enough_rows"),
    (lambda d: [Example(e.at // 3, e.features, e.truth, e.predicted, e.score) for e in d], "not_enough_days"),
    (lambda d: [Example(e.at, e.features, i % 40 == 0, e.predicted, e.score) for i, e in enumerate(d)],
     "not_enough_per_group"),
    (lambda d: [Example(e.at, e.features, True, e.predicted, e.score) for e in d], "one_answer_only"),
    (lambda d: [Example(e.at, {"amount": 1.0}, e.truth, e.predicted, e.score) for e in d], "no_usable_inputs"),
])
def test_refusals(change, code):
    with pytest.raises(Refused) as e:
        repair.repair(change(world("binary")), SCHEMA, TARGETS["binary"])
    assert e.value.code == code


def test_too_many_groups():
    data = world("multiclass")
    for i, e in enumerate(data):
        e.truth = f"g{i % 60}"
    with pytest.raises(Refused) as e:
        repair.repair(data, SCHEMA, TARGETS["multiclass"])
    assert e.value.code == "too_many_groups"


def test_a_file_that_answers_differently_is_refused(monkeypatch):
    real = repair._answers

    def wrong(*args):
        a, s = real(*args)
        a = a.copy()
        a[0] = a[0] + 50
        return a, s

    monkeypatch.setattr(repair, "_answers", wrong)
    with pytest.raises(Refused) as e:
        repair.repair(world("regression"), SCHEMA, TARGETS["regression"])
    assert e.value.code == "file_mismatch"


def test_only_the_newest_rows_are_used(monkeypatch):
    monkeypatch.setattr(repair, "MAX_ROWS", 2000)
    o = repair.repair(world("binary"), SCHEMA, TARGETS["binary"])
    assert o.result["rows"]["used"] == 2000
    monkeypatch.setattr(repair, "MAX_CELLS", 100)
    with pytest.raises(Refused) as e:
        repair.repair(world("binary"), SCHEMA, TARGETS["binary"])
    assert e.value.code == "too_large"


def test_the_order_of_the_input_does_not_matter():
    data = world("binary", n=1500)
    a = repair.repair(data, SCHEMA, TARGETS["binary"])
    b = repair.repair(list(reversed(data)), SCHEMA, TARGETS["binary"])
    assert a.result["candidates"] == b.result["candidates"]
