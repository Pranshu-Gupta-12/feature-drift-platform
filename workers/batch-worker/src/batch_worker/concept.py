"""Concept-drift metrics and the CUSUM statistic (Task 27, ADR-0017).

Pure functions, no I/O. Owner decisions C4 (metrics) and C5 (change points):

- binary targets: ``accuracy``, ``f1`` (positive class), and with a score
  ``auc``, ``brier`` and ``ece`` (10 equal-width bins);
- multiclass targets: ``accuracy``, ``macro_f1``;
- regression targets (Task 39B, ADR-0030): ``mae``, ``rmse`` and ``bias``
  (the mean of prediction minus truth), in the label's own unit;
- ``label_count`` always;
- a standardized one-sided CUSUM toward "worse" over the daily series:
  reference = the first 14 days of the window, slack k = 0.5; a change
  point is the first day the statistic reaches h = 5 (h is for readers;
  the statistic itself is stored).
"""

from __future__ import annotations

import math
import sys
from collections.abc import Sequence

import numpy as np

METRIC_NAMES = ("accuracy", "f1", "auc", "brier", "ece", "macro_f1", "mae", "rmse", "bias", "label_count")
CUSUM_OF = {"accuracy": "down", "f1": "down", "auc": "down", "macro_f1": "down", "brier": "up", "ece": "up",
            "mae": "up", "rmse": "up"}  # bias has no worse direction, so no CUSUM
CUSUM_REFERENCE_DAYS = 14
CUSUM_WINDOW_DAYS = 90
CUSUM_K = 0.5
CUSUM_H = 5.0
# Concept metrics lie in [0, 1]; a reference period with (almost) no spread
# would make any change look huge, so the spread is floored at 0.01.
CUSUM_MIN_SPREAD = 0.01
# Errors of a regression target are in the label's unit, so no fixed floor
# suits them: theirs is 5% of the reference mean (Task 39B). The statistic is
# capped, because a reference without any error has no scale at all.
CUSUM_RELATIVE = frozenset({"mae", "rmse"})
CUSUM_RELATIVE_SPREAD = 0.05
CUSUM_MAX = 1e6
ECE_BINS = 10


def binary_metrics(y_true: Sequence[bool], y_pred: Sequence[bool],
                   scores: Sequence[float] | None = None) -> dict[str, float]:
    """Metrics of one binary target over one window (same-length inputs).

    ``f1`` is skipped when there is no positive in the labels or the
    predictions; ``auc`` when only one class is labelled; the score metrics
    when no score is given.
    """
    t = np.asarray(y_true, dtype=bool)
    p = np.asarray(y_pred, dtype=bool)
    n = t.size
    out: dict[str, float] = {}
    if n == 0:
        return out
    out["accuracy"] = float(np.mean(t == p))
    tp = int(np.sum(t & p))
    fp = int(np.sum(~t & p))
    fn = int(np.sum(t & ~p))
    if tp + fp + fn > 0:
        out["f1"] = 2.0 * tp / (2.0 * tp + fp + fn)
    if scores is not None:
        s = np.asarray(scores, dtype=float)
        pos = int(np.sum(t))
        if 0 < pos < n:
            out["auc"] = auc(t, s)
        out["brier"] = float(np.mean((s - t.astype(float)) ** 2))
        out["ece"] = ece(t, s)
    return out


def auc(t: np.ndarray, s: np.ndarray) -> float:
    """ROC AUC as the Mann-Whitney statistic with average ranks for ties."""
    ranks = _average_ranks(s)
    pos = int(np.sum(t))
    neg = t.size - pos
    rank_sum = float(np.sum(ranks[t]))
    return (rank_sum - pos * (pos + 1) / 2.0) / (pos * neg)


def _average_ranks(x: np.ndarray) -> np.ndarray:
    order = np.argsort(x, kind="mergesort")
    ranks = np.empty(x.size, dtype=float)
    xs = x[order]
    i = 0
    while i < x.size:
        j = i
        while j + 1 < x.size and xs[j + 1] == xs[i]:
            j += 1
        ranks[order[i:j + 1]] = (i + j) / 2.0 + 1.0
        i = j + 1
    return ranks


def ece(t: np.ndarray, s: np.ndarray, bins: int = ECE_BINS) -> float:
    """Expected calibration error: bins [0,0.1), ..., [0.9,1.0] (1.0 in the
    last bin); sum over bins of |bin| / n * |mean label - mean score|."""
    idx = np.minimum((s * bins).astype(int), bins - 1)
    total = 0.0
    for b in range(bins):
        m = idx == b
        if np.any(m):
            total += np.sum(m) / s.size * abs(float(np.mean(t[m])) - float(np.mean(s[m])))
    return float(total)


def multiclass_metrics(y_true: Sequence[str], y_pred: Sequence[str]) -> dict[str, float]:
    """Accuracy and macro F1 over the classes seen in labels or predictions."""
    n = len(y_true)
    if n == 0:
        return {}
    correct = sum(1 for a, b in zip(y_true, y_pred, strict=True) if a == b)
    f1s = []
    for c in sorted(set(y_true) | set(y_pred)):
        tp = sum(1 for a, b in zip(y_true, y_pred, strict=True) if a == c and b == c)
        fp = sum(1 for a, b in zip(y_true, y_pred, strict=True) if a != c and b == c)
        fn = sum(1 for a, b in zip(y_true, y_pred, strict=True) if a == c and b != c)
        f1s.append(2.0 * tp / (2.0 * tp + fp + fn))
    return {"accuracy": correct / n, "macro_f1": float(np.mean(f1s))}


def regression_metrics(y_true: Sequence[float], y_pred: Sequence[float]) -> dict[str, float]:
    """Mean absolute error, root mean squared error and bias. A value too
    large for a double is left out by the caller, which stores finite ones."""
    if len(y_true) == 0:
        return {}
    with np.errstate(over="ignore", invalid="ignore"):
        d = np.asarray(y_pred, dtype=float) - np.asarray(y_true, dtype=float)
        return {"mae": float(np.mean(np.abs(d))), "rmse": float(np.sqrt(np.mean(d * d))), "bias": float(np.mean(d))}


def cusum(values: Sequence[float], direction: str, reference_days: int = CUSUM_REFERENCE_DAYS,
          k: float = CUSUM_K, relative: bool = False) -> list[float] | None:
    """The one-sided standardized CUSUM of a daily series (oldest first).

    The reference is the first ``reference_days`` values: mean and sample
    standard deviation (floored at CUSUM_MIN_SPREAD, or with ``relative`` at
    CUSUM_RELATIVE_SPREAD of the mean). For each value z is its
    standardized distance from the reference mean, signed so that "worse" is
    positive; S_t = max(0, S_{t-1} + z_t - k). Returns one statistic per
    value, or None with fewer than ``reference_days`` values.
    """
    if direction not in ("down", "up"):
        raise ValueError("direction must be down or up")
    x = np.asarray(values, dtype=float)
    if x.size < reference_days:
        return None
    ref = x[:reference_days]
    mu = float(np.mean(ref))
    sd = float(np.std(ref, ddof=1)) if reference_days > 1 else 0.0
    if relative:
        sd = max(sd, CUSUM_RELATIVE_SPREAD * abs(mu), sys.float_info.min)
    else:
        sd = max(sd, CUSUM_MIN_SPREAD)
    sign = -1.0 if direction == "down" else 1.0
    out = []
    s = 0.0
    for v in x:
        z = sign * (float(v) - mu) / sd
        s = min(max(0.0, s + z - k), CUSUM_MAX)
        out.append(s)
    return out


def finite(v: float) -> bool:
    return isinstance(v, float) and math.isfinite(v)
