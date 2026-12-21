"""The four Phase 2 detectors (EDD §20, §33) and the fixed registry.

All functions are pure. They take counts (not raw values), so stream and
batch callers that produce the same counts get the same scores.

=============  ===========  =================================================
metric_type    feature      definition
=============  ===========  =================================================
psi            numeric      sum((p - q) * ln(p / q)) after an epsilon floor
ks             numeric      max |F_baseline - F_window| over bin edges (binned,
                            approximate)
chi_squared    categorical  Pearson 2xk test of homogeneity (statistic, p)
js_divergence  categorical  Jensen-Shannon divergence, log base 2, in [0, 1]
=============  ===========  =================================================

The engine measures; it never applies thresholds (EDD §21).
"""

from __future__ import annotations

import math
from collections.abc import Callable, Mapping
from dataclasses import dataclass
from types import MappingProxyType
from typing import Any

import numpy as np
from scipy.stats import chi2_contingency

from .errors import InvalidInputError
from .models import CANONICAL_DETECTOR_ORDER, CATEGORICAL, NUMERIC, _is_real

DEFAULT_PSI_EPSILON = 1e-4


def _counts_vector(x: Any, what: str) -> np.ndarray:
    if isinstance(x, (str, bytes, Mapping)):
        raise InvalidInputError(f"{what} must be a sequence of counts")
    seq = x.tolist() if isinstance(x, np.ndarray) else list(x)
    for v in seq:
        if not _is_real(v) or not math.isfinite(float(v)) or float(v) < 0:
            raise InvalidInputError(f"{what} must contain finite, non-negative numbers")
    arr = np.asarray(seq, dtype=np.float64)
    if arr.ndim != 1 or arr.size == 0:
        raise InvalidInputError(f"{what} must be a non-empty one-dimensional sequence")
    if arr.sum() <= 0:
        raise InvalidInputError(f"{what} must have a positive total")
    return arr


def _aligned(baseline: Any, window: Any) -> tuple[np.ndarray, np.ndarray]:
    b = _counts_vector(baseline, "baseline counts")
    w = _counts_vector(window, "window counts")
    if b.size != w.size:
        raise InvalidInputError("baseline and window counts must have the same number of bins")
    return b, w


def _category_counts(x: Any, what: str) -> dict[str, float]:
    if not isinstance(x, Mapping):
        raise InvalidInputError(f"{what} must be a mapping of category to count")
    out: dict[str, float] = {}
    for k, v in x.items():
        if not isinstance(k, str):
            raise InvalidInputError(f"{what} categories must be strings")
        if not _is_real(v) or not math.isfinite(float(v)) or float(v) < 0:
            raise InvalidInputError(f"{what} must contain finite, non-negative counts")
        out[k] = float(v)
    if not out or sum(out.values()) <= 0:
        raise InvalidInputError(f"{what} must have a positive total")
    return out


def align_categories(
    baseline: Mapping[str, Any], window: Mapping[str, Any]
) -> tuple[tuple[str, ...], np.ndarray, np.ndarray]:
    """Union of categories in Unicode code-point order; a category missing on
    one side gets count 0 there."""
    b = _category_counts(baseline, "baseline counts")
    w = _category_counts(window, "window counts")
    cats = tuple(sorted(set(b) | set(w)))
    return (
        cats,
        np.array([b.get(c, 0.0) for c in cats], dtype=np.float64),
        np.array([w.get(c, 0.0) for c in cats], dtype=np.float64),
    )


def _finite(x: float, what: str) -> float:
    if not math.isfinite(x):  # defensive: the formulas below cannot produce this
        raise InvalidInputError(f"{what} produced a non-finite result")
    return x


def psi(baseline_counts: Any, window_counts: Any, epsilon: float = DEFAULT_PSI_EPSILON) -> float:
    """Population Stability Index over aligned bins.

    ``p`` = baseline proportions, ``q`` = window proportions. Each
    distribution is floored at ``epsilon`` (so empty bins don't produce
    ``ln(0)``) and then renormalized to sum to 1 before computing
    ``sum((p - q) * ln(p / q))``. Natural log. Every term is non-negative,
    so PSI >= 0, and identical distributions give exactly 0.
    """
    if not _is_real(epsilon) or not math.isfinite(float(epsilon)) or not 0 < float(epsilon) < 1:
        raise InvalidInputError("epsilon must be a finite number in (0, 1)")
    b, w = _aligned(baseline_counts, window_counts)
    p = np.maximum(b / b.sum(), epsilon)
    q = np.maximum(w / w.sum(), epsilon)
    p = p / p.sum()
    q = q / q.sum()
    return _finite(float(np.sum((p - q) * np.log(p / q))), "psi")


def ks_binned(baseline_counts: Any, window_counts: Any) -> float:
    """Binned two-sample Kolmogorov-Smirnov statistic.

    ``D = max |F_baseline - F_window|`` where both empirical CDFs are
    evaluated at the bin boundaries from cumulative histogram counts.

    APPROXIMATE: only histograms are available, so the CDFs are known at the
    bin edges, not between them. The result equals the exact KS statistic
    when every value lies on a bin edge and is otherwise a lower bound on
    it. No p-value is computed from binned data.
    """
    b, w = _aligned(baseline_counts, window_counts)
    fb = np.cumsum(b) / b.sum()
    fw = np.cumsum(w) / w.sum()
    d = float(np.max(np.abs(fb - fw)))
    return _finite(min(max(d, 0.0), 1.0), "ks")


def chi_squared_homogeneity(
    baseline_counts: Mapping[str, Any], window_counts: Mapping[str, Any]
) -> tuple[float, float]:
    """Pearson chi-squared test of homogeneity on the 2 x k table
    (baseline row, window row) over the union of categories.

    Categories that are zero on both sides are dropped (they carry no
    information and would make expected counts zero). If fewer than two
    categories remain, the distributions cannot differ: returns
    ``(0.0, 1.0)``. No continuity correction is applied (consistent for
    every k). Returns ``(statistic, p_value)``.
    """
    _, b, w = align_categories(baseline_counts, window_counts)
    keep = (b + w) > 0
    b, w = b[keep], w[keep]
    if b.size < 2:
        return 0.0, 1.0
    res = chi2_contingency(np.vstack([b, w]), correction=False)
    stat = _finite(float(res.statistic), "chi_squared statistic")
    p = _finite(float(res.pvalue), "chi_squared p-value")
    return max(stat, 0.0), min(max(p, 0.0), 1.0)


def js_divergence(baseline_counts: Mapping[str, Any], window_counts: Mapping[str, Any]) -> float:
    """Jensen-Shannon DIVERGENCE with log base 2 (bounded to [0, 1]).

    ``JS(P, Q) = 0.5 * KL(P || M) + 0.5 * KL(Q || M)``, ``M = (P + Q) / 2``,
    with ``0 * log 0 = 0`` (no smoothing needed). Identical distributions
    give 0, disjoint supports give 1.

    Note: this is the divergence, not ``scipy.spatial.distance.jensenshannon``,
    which returns the Jensen-Shannon *distance* (the square root).
    """
    _, b, w = align_categories(baseline_counts, window_counts)
    p = b / b.sum()
    q = w / w.sum()
    m = (p + q) / 2.0

    def kl_to_m(x: np.ndarray) -> float:
        nz = x > 0
        return float(np.sum(x[nz] * np.log2(x[nz] / m[nz])))

    js = 0.5 * kl_to_m(p) + 0.5 * kl_to_m(q)
    return _finite(min(max(js, 0.0), 1.0), "js_divergence")


# ---------------------------------------------------------------------------
# Fixed registry (no dynamic plugin loading)
# ---------------------------------------------------------------------------


@dataclass(frozen=True)
class DetectorSpec:
    name: str
    feature_type: str
    approximate: bool
    #: (baseline_counts, window_counts, psi_epsilon) -> (value, p_value)
    run: Callable[[Any, Any, float], tuple[float, float | None]]


REGISTRY: Mapping[str, DetectorSpec] = MappingProxyType(
    {
        "psi": DetectorSpec("psi", NUMERIC, False, lambda b, w, eps: (psi(b, w, eps), None)),
        "ks": DetectorSpec("ks", NUMERIC, True, lambda b, w, eps: (ks_binned(b, w), None)),
        "chi_squared": DetectorSpec(
            "chi_squared", CATEGORICAL, False, lambda b, w, eps: chi_squared_homogeneity(b, w)
        ),
        "js_divergence": DetectorSpec(
            "js_divergence", CATEGORICAL, False, lambda b, w, eps: (js_divergence(b, w), None)
        ),
    }
)

if tuple(REGISTRY) != CANONICAL_DETECTOR_ORDER:  # pragma: no cover - import-time invariant
    raise RuntimeError("detector registry is out of canonical order")
