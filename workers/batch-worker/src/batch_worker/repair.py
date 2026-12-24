"""Model repair (Task 43, ADR-0035): train a replacement and compare it.

No I/O. ``repair`` takes past predictions whose correct answer is known,
oldest 60 % to learn, next 20 % to tune, newest 20 % to test, and compares on
the same test rows:

- ``current``: the answers the model gave (as stored);
- ``quick_fix``: the current model with another cut-off (yes/no with a score)
  or a constant added (numbers);
- ``new_model``: gradient-boosted trees trained on the oldest rows;
- ``simple_guess``: always the same answer, as a floor.

A candidate is better only if the 95 % range of its gain (bootstrap over the
test rows) is above zero and it beats the simple guess. The new model is
returned as an ONNX file, checked against the trained model on the test rows.

Numbers are 32-bit from the start: ONNX tree models compare in 32 bits, and a
model trained in 64 bits answers some rows differently.
"""

from __future__ import annotations

import hashlib
import math
import os
from collections import Counter
from collections.abc import Mapping, Sequence
from dataclasses import dataclass
from datetime import UTC, datetime
from typing import Any

import numpy as np

from . import concept
from .concept_job import Target

# onnxruntime reports its use (computer, model names and hashes) to Microsoft
# unless this is set before it is first loaded.
os.environ["ORT_DISABLE_TELEMETRY"] = "1"

MIN_ROWS = 1_000
MIN_DAYS = 5
MIN_PER_GROUP = 50
MAX_GROUPS = 50
MAX_ROWS = 200_000
MAX_CELLS = 40_000_000
MAX_FILE_BYTES = 20 * 1024 * 1024
WORDS_PER_INPUT = 50
MIN_WORD_ROWS = 20
MAX_WORD_LENGTH = 256
RESAMPLES = 1_000
CUT_OFFS = [round(0.05 * i, 2) for i in range(1, 20)]
OPSET = 18
DAY_NS = 86_400 * 1_000_000_000


class Refused(Exception):
    """The repair cannot be made; ``code`` is the job's error code."""

    def __init__(self, code: str):
        super().__init__(code)
        self.code = code


@dataclass
class Example:
    """One past prediction whose correct answer is known.

    ``truth`` and ``predicted`` are bool (yes/no: is it the positive answer),
    str (groups) or float (numbers)."""

    at: int  # occurred_at, ns
    features: dict[str, Any]
    truth: Any
    predicted: Any
    score: float | None = None


@dataclass
class Outcome:
    result: dict[str, Any]
    file: bytes | None


# ---- inputs ----

@dataclass
class _Input:
    name: str
    type: str
    words: list[str] | None = None


def _word(v: Any) -> str:
    return v if isinstance(v, str) else ""


def _inputs(schema: Mapping[str, str], learn: Sequence[Example]) -> tuple[list[_Input], list[dict[str, str]]]:
    used, left_out = [], []
    for name in sorted(schema):
        kind = schema[name]
        if kind in ("number", "boolean"):
            v = _numbers(name, learn)
            seen = v[~np.isnan(v)]
            if len(seen) == 0 or (len(seen) == len(v) and (seen == seen[0]).all()):
                left_out.append({"name": name, "reason": "always_the_same"})
            else:
                used.append(_Input(name, kind))
        elif kind == "string":
            counts = Counter(_word(e.features.get(name)) for e in learn)
            words = sorted(w for w, n in counts.most_common(WORDS_PER_INPUT)
                           if n >= MIN_WORD_ROWS and len(w) <= MAX_WORD_LENGTH and "\x00" not in w)
            if len(counts) == 1:
                left_out.append({"name": name, "reason": "always_the_same"})
            elif not words:
                left_out.append({"name": name, "reason": "no_common_words"})
            else:
                used.append(_Input(name, kind, words))
        else:
            left_out.append({"name": name, "reason": "unsupported"})
    return used, left_out


def _numbers(name: str, rows: Sequence[Example]) -> np.ndarray:
    out = np.full(len(rows), np.nan, dtype=np.float32)
    with np.errstate(over="ignore"):
        for i, e in enumerate(rows):
            v = e.features.get(name)
            if isinstance(v, bool | int | float):
                out[i] = np.float32(v)
    out[~np.isfinite(out)] = np.nan  # too large for 32 bits: treated as missing
    return out


def _columns(inputs: Sequence[_Input], rows: Sequence[Example]) -> dict[str, np.ndarray]:
    """One [n, 1] array per input: 32-bit numbers (missing = NaN) or text (missing = "")."""
    return {i.name: (_numbers(i.name, rows).reshape(-1, 1) if i.words is None else
                     np.array([_word(e.features.get(i.name)) for e in rows], dtype=object).reshape(-1, 1))
            for i in inputs}


def _table(inputs: Sequence[_Input], rows: Sequence[Example]) -> np.ndarray:
    cols = _columns(inputs, rows)
    out = np.empty((len(rows), len(inputs)), dtype=object)
    for j, i in enumerate(inputs):
        out[:, j] = cols[i.name][:, 0]
    return out


# ---- the model and its file ----

def _train(inputs: Sequence[_Input], rows: Sequence[Example], y: np.ndarray, task: str):
    from sklearn.compose import ColumnTransformer
    from sklearn.ensemble import HistGradientBoostingClassifier, HistGradientBoostingRegressor
    from sklearn.pipeline import Pipeline
    from sklearn.preprocessing import OneHotEncoder

    numbers = [j for j, i in enumerate(inputs) if i.words is None]
    texts = [j for j, i in enumerate(inputs) if i.words is not None]
    parts = []
    if numbers:
        parts.append(("numbers", "passthrough", numbers))
    if texts:
        parts.append(("words", OneHotEncoder(categories=[inputs[j].words for j in texts], handle_unknown="ignore",
                                             sparse_output=False, dtype=np.float32), texts))
    trees = (HistGradientBoostingRegressor(loss="absolute_error", random_state=0) if task == "regression"
             else HistGradientBoostingClassifier(random_state=0))
    return Pipeline([("inputs", ColumnTransformer(parts)), ("trees", trees)]).fit(_table(inputs, rows), y)


def _answers(model, inputs: Sequence[_Input], rows: Sequence[Example], task: str,
             cut_off: float | None) -> tuple[np.ndarray, np.ndarray | None]:
    """The trained model's answers and scores (yes/no: the score of yes)."""
    x = _table(inputs, rows)
    if task == "regression":
        return model.predict(x).astype(np.float64), None
    p = model.predict_proba(x)
    if task == "binary":
        yes = p[:, list(model.classes_).index(1)]
        return yes >= cut_off, yes
    return model.classes_[p.argmax(axis=1)], p


def _to_file(model, inputs: Sequence[_Input], task: str, cut_off: float | None) -> tuple[bytes, list[dict[str, str]]]:
    """The model as ONNX: one input per feature, by the feature's name;
    outputs ``answer`` and, unless it is a number, ``score``."""
    from onnx import TensorProto, checker, helper
    from skl2onnx import to_onnx
    from skl2onnx.common.data_types import FloatTensorType, StringTensorType

    types = [(f"i{j}", (FloatTensorType if i.words is None else StringTensorType)([None, 1]))
             for j, i in enumerate(inputs)]
    options = {} if task == "regression" else {"options": {"zipmap": False}}
    m = to_onnx(model, initial_types=types, target_opset=OPSET, **options)
    g = m.graph
    if any(a.type in (a.GRAPH, a.GRAPHS) for n in g.node for a in n.attribute):
        raise Refused("file_mismatch")  # never seen; renaming below would miss inner names
    # Everything inside gets a prefix, inputs the features' own names.
    names = {f"i{j}": i.name for j, i in enumerate(inputs)}
    taken = set(names.values())
    prefix = "fddp:"
    while any(t.startswith(prefix) for t in taken):
        prefix += ":"

    def renamed(n: str) -> str:
        return names.get(n, prefix + n) if n else n

    for t in g.initializer:
        t.name = prefix + t.name
    for n in g.node:
        n.input[:] = [renamed(x) for x in n.input]
        n.output[:] = [prefix + x if x else x for x in n.output]
    for v in g.input:
        v.name = renamed(v.name)
    inner = [prefix + o.name for o in g.output]
    del g.output[:]
    del g.value_info[:]

    def output(name: str) -> str:
        while name in taken:
            name += "_"
        taken.add(name)
        return name

    answer = output("answer")
    if task == "regression":
        g.node.append(helper.make_node("Identity", [inner[0]], [answer]))
        g.output.append(helper.make_tensor_value_info(answer, TensorProto.FLOAT, [None, 1]))
        outputs = [{"name": answer, "type": "number"}]
    elif task == "binary":
        score = output("score")
        yes = list(model.classes_).index(1)
        g.initializer.extend([helper.make_tensor(prefix + "yes", TensorProto.INT64, [1], [yes]),
                              helper.make_tensor(prefix + "cut", TensorProto.FLOAT, [1], [cut_off])])
        g.node.extend([helper.make_node("Gather", [inner[1], prefix + "yes"], [score], axis=1),
                       helper.make_node("GreaterOrEqual", [score, prefix + "cut"], [prefix + "is_yes"]),
                       helper.make_node("Cast", [prefix + "is_yes"], [answer], to=TensorProto.INT64)])
        g.output.extend([helper.make_tensor_value_info(answer, TensorProto.INT64, [None, 1]),
                         helper.make_tensor_value_info(score, TensorProto.FLOAT, [None, 1])])
        outputs = [{"name": answer, "type": "1 or 0"}, {"name": score, "type": "number"}]
    else:
        score = output("score")
        g.initializer.append(helper.make_tensor(prefix + "shape", TensorProto.INT64, [2], [-1, 1]))
        g.node.extend([helper.make_node("Reshape", [inner[0], prefix + "shape"], [answer]),
                       helper.make_node("Identity", [inner[1]], [score])])
        g.output.extend([helper.make_tensor_value_info(answer, TensorProto.STRING, [None, 1]),
                         helper.make_tensor_value_info(score, TensorProto.FLOAT, [None, len(model.classes_)])])
        outputs = [{"name": answer, "type": "text"}, {"name": score, "type": "numbers"}]
    g.name, m.producer_name, m.doc_string = "fddp_repair", "fddp", ""
    checker.check_model(m)
    return m.SerializeToString(), outputs


def _check_file(content: bytes, model, inputs: Sequence[_Input], rows: Sequence[Example], task: str,
                cut_off: float | None) -> None:
    """The file must answer the test rows as the trained model does."""
    import onnxruntime as ort

    options = ort.SessionOptions()
    options.log_severity_level = 3
    session = ort.InferenceSession(content, options, providers=["CPUExecutionProvider"])
    out = session.run(None, _columns(inputs, rows))
    want, scores = _answers(model, inputs, rows, task, cut_off)
    got = out[0].ravel()
    if task == "regression":
        same = np.allclose(got, want, rtol=1e-4, atol=1e-4)
    elif task == "binary":
        # A score within rounding of the cut-off may fall on either side.
        near = np.abs(scores - cut_off) < 1e-5
        same = ((got == 1) == want)[~near].all() and np.allclose(out[1].ravel(), scores, atol=1e-4)
    else:
        top = np.sort(scores, axis=1)
        near = top[:, -1] - top[:, -2] < 1e-5
        same = (got == want)[~near].all() and np.allclose(out[1], scores, atol=1e-4)
    if not same:
        raise Refused("file_mismatch")


# ---- the comparison ----

class _Judge:
    """Scores answers against the truth on one set of rows. Lower is better."""

    def __init__(self, task: str, truth: np.ndarray, costs: Mapping[str, float] | None):
        self.task, self.truth, self.costs = task, truth, costs
        self.measure = "cost_per_row" if costs else "mae" if task == "regression" else "macro_f1"

    def row_errors(self, answer: np.ndarray) -> np.ndarray:
        """Per-row loss of the measures that are an average over rows."""
        if self.task == "regression":
            return np.abs(answer - self.truth) * (self.costs["per_unit_off"] if self.costs else 1.0)
        if self.task == "binary":
            missed, false = self.truth & ~answer, ~self.truth & answer
            return self.costs["missed_yes"] * missed + self.costs["false_yes"] * false
        return self.costs["wrong"] * (self.truth != answer)

    def loss(self, answer: np.ndarray) -> float:
        if self.measure == "macro_f1":
            return 1.0 - float(_macro_f1(*self._cells(answer, answer)[:2], self._groups())[0])
        return float(self.row_errors(answer).mean())

    def _groups(self) -> np.ndarray:
        return np.unique(self.truth)

    def _cells(self, current: np.ndarray, answer: np.ndarray):
        """Counts of each (truth, current, candidate) combination that occurs."""
        names = np.unique(np.concatenate([self.truth, current, answer]))
        code = [np.searchsorted(names, a) for a in (self.truth, current, answer)]
        k = len(names)
        cells, counts = np.unique(code[0] * k * k + code[1] * k + code[2], return_counts=True)
        t, c, a = names[cells // (k * k)], names[cells // k % k], names[cells % k]
        return counts[None, :], (t, a), (t, c)

    def gain(self, current: np.ndarray, answer: np.ndarray, rng: np.random.Generator) -> dict[str, float]:
        """How much better the candidate is, with its 95 % range."""
        n = len(self.truth)
        if self.measure == "macro_f1":
            counts, new, old = self._cells(current, answer)
            draws = rng.multinomial(n, counts[0] / n, size=RESAMPLES)
            groups = self._groups()
            d = _macro_f1(draws, new, groups) - _macro_f1(draws, old, groups)
            mean = _macro_f1(counts, new, groups)[0] - _macro_f1(counts, old, groups)[0]
        else:
            per_row = self.row_errors(current) - self.row_errors(answer)
            d = np.concatenate([per_row[rng.integers(0, n, (20, n))].mean(axis=1) for _ in range(RESAMPLES // 20)])
            mean = per_row.mean()
        low, high = np.percentile(d, [2.5, 97.5])
        return {"value": float(mean), "low": float(low), "high": float(high)}

    def metrics(self, answer: np.ndarray, scores: np.ndarray | None) -> dict[str, float]:
        if self.task == "regression":
            out = concept.regression_metrics(self.truth, answer)
        elif self.task == "binary":
            out = concept.binary_metrics(self.truth, answer, None if scores is None else scores)
            out["macro_f1"] = 1.0 - _Judge("binary", self.truth, None).loss(answer)
            out["missed_yes"] = int((self.truth & ~answer).sum())
            out["false_yes"] = int((~self.truth & answer).sum())
        else:
            counts, new, _ = self._cells(answer, answer)
            out = {"accuracy": float((self.truth == answer).mean()),
                   "macro_f1": float(_macro_f1(counts, new, self._groups())[0])}
        if self.costs:
            out["cost_per_row"] = float(self.row_errors(answer).mean())
        return {k: v for k, v in out.items() if math.isfinite(v)}


def _macro_f1(counts: np.ndarray, pair: tuple[np.ndarray, np.ndarray], groups: np.ndarray) -> np.ndarray:
    """Average F1 over the groups that occur, per row of ``counts``."""
    truth, answer = pair
    total = np.zeros(len(counts))
    for g in groups:
        t, a = truth == g, answer == g
        tp = counts[:, t & a].sum(axis=1)
        wrong = counts[:, t ^ a].sum(axis=1)
        total += np.where(tp > 0, 2 * tp / np.maximum(2 * tp + wrong, 1), 0.0)
    return total / len(groups)


def _best_cut_off(judge: _Judge, scores: np.ndarray, default: float) -> float:
    """The cut-off with the smallest loss; ties go to the one nearest the default."""
    return min(sorted({*CUT_OFFS, default}, key=lambda c: (abs(c - default), c)), key=lambda c: judge.loss(scores >= c))


def _simple_guess(judge: _Judge, truth: np.ndarray) -> Any:
    if judge.task == "regression":
        return float(np.median(truth))
    options = [False, True] if judge.task == "binary" else [str(g) for g, _ in Counter(truth.tolist()).most_common(3)]
    return min(options, key=lambda g: judge.loss(np.full(len(truth), g, dtype=truth.dtype)))


def _truth(rows: Sequence[Example], task: str) -> np.ndarray:
    return np.array([e.truth for e in rows], dtype={"binary": bool, "regression": np.float64}.get(task, object))


def _predicted(rows: Sequence[Example], task: str) -> np.ndarray:
    return np.array([e.predicted for e in rows], dtype={"binary": bool, "regression": np.float64}.get(task, object))


def _day(ns: int) -> str:
    return datetime.fromtimestamp(ns // 1_000_000_000, UTC).date().isoformat()


def repair(examples: Sequence[Example], schema: Mapping[str, str], target: Target,
           costs: Mapping[str, float] | None = None) -> Outcome:
    """Trains, compares and returns the result and, if the new model is
    better, its file. Raises ``Refused`` with the job's error code."""
    task = target.task
    if len(examples) < MIN_ROWS:
        raise Refused("not_enough_rows")
    rows = sorted(examples, key=lambda e: e.at)[-MAX_ROWS:]
    inputs, left_out = _inputs(schema, rows[:int(len(rows) * 0.6)])
    if not inputs:
        raise Refused("no_usable_inputs")
    width = sum(1 if i.words is None else len(i.words) for i in inputs)
    rows = rows[-max(MAX_CELLS // width, 1):]
    if len(rows) < MIN_ROWS:
        raise Refused("too_large")
    if len({e.at // DAY_NS for e in rows}) < MIN_DAYS:
        raise Refused("not_enough_days")
    a, b = int(len(rows) * 0.6), int(len(rows) * 0.8)
    learn, tune, test = rows[:a], rows[a:b], rows[b:]
    y_learn, y_tune, y_test = (_truth(r, task) for r in (learn, tune, test))
    if task != "regression":
        groups = Counter(y_test.tolist())
        if len(set(y_learn.tolist())) < 2 or len(groups) < 2:
            raise Refused("one_answer_only")
        if len(set(y_learn.tolist()) | set(groups)) > MAX_GROUPS:
            raise Refused("too_many_groups")
        if min(groups.values()) < MIN_PER_GROUP:
            raise Refused("not_enough_per_group")
    elif (y_learn == y_learn[0]).all():
        raise Refused("one_answer_only")

    on_tune, on_test = _Judge(task, y_tune, costs), _Judge(task, y_test, costs)
    model = _train(inputs, learn, y_learn.astype(np.int64) if task == "binary" else y_learn, task)
    cut_off = None
    if task == "binary":
        cut_off = _best_cut_off(on_tune, _answers(model, inputs, tune, task, 0.5)[1], 0.5)
    new, new_scores = _answers(model, inputs, test, task, cut_off)

    current = _predicted(test, task)
    stored = np.array([e.score for e in test], dtype=np.float64) if task == "binary" and target.score else None
    guess = np.full(len(test), _simple_guess(_Judge(task, y_learn, costs), y_learn), dtype=y_test.dtype)
    floor = on_test.loss(guess)
    rng = np.random.default_rng(0)

    def candidate(name: str, answer: np.ndarray, scores: np.ndarray | None, **extra: float) -> dict[str, Any]:
        gain = on_test.gain(current, answer, rng)
        return {"name": name, "metrics": on_test.metrics(answer, scores), "gain": gain,
                "better": bool(gain["low"] > 0 and on_test.loss(answer) < floor), **extra}

    candidates = [{"name": "current", "metrics": on_test.metrics(current, stored)}]
    losses = {}
    if stored is not None:
        c = _best_cut_off(on_tune, np.array([e.score for e in tune], dtype=np.float64), target.threshold)
        candidates.append(candidate("quick_fix", stored >= c, stored, cut_off=c))
        losses["quick_fix"] = on_test.loss(stored >= c)
    elif task == "regression":
        add = float(np.median(y_tune - _predicted(tune, task)))
        candidates.append(candidate("quick_fix", current + add, None, add=add))
        losses["quick_fix"] = on_test.loss(current + add)
    candidates.append(candidate("new_model", new, new_scores if task == "binary" else None,
                                **({} if cut_off is None else {"cut_off": cut_off})))
    losses["new_model"] = on_test.loss(new)
    candidates.append({"name": "simple_guess", "metrics": on_test.metrics(guess, None)})

    better = [c["name"] for c in candidates if c.get("better")]
    result: dict[str, Any] = {
        "task": task, "measure": on_test.measure,
        "rows": {"used": len(rows), "learn": len(learn), "tune": len(tune), "test": len(test)},
        "days": {"from": _day(rows[0].at), "to": _day(rows[-1].at), "test_from": _day(test[0].at)},
        "candidates": candidates, "best": min(better, key=losses.__getitem__) if better else None,
        "inputs": [{"name": i.name, "type": i.type} for i in inputs], "left_out": left_out,
    }
    if task == "multiclass":
        result["groups"] = [str(c) for c in model.classes_]
    if "new_model" not in better:
        return Outcome(result, None)
    content, outputs = _to_file(model, inputs, task, cut_off)
    if len(content) > MAX_FILE_BYTES:
        raise Refused("too_large")
    _check_file(content, model, inputs, test, task, cut_off)
    result["outputs"] = outputs
    result["file"] = {"format": "onnx", "bytes": len(content), "sha256": hashlib.sha256(content).hexdigest()}
    return Outcome(result, content)
