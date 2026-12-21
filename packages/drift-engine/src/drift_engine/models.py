"""Immutable data models: baseline statistics, detector configuration and
results.

Baseline statistics use a versioned, JSON-serializable format
(``format_version`` 1). The library defines and validates the format; it
never persists it anywhere.

Numeric baselines are histograms over caller-supplied bin edges ``e0 <
e1 < ... < eb`` with ``b + 2`` bins::

    (-inf, e0)  [e0, e1)  ...  [e(b-1), eb)  [eb, +inf)
     underflow        b internal bins          overflow

Categorical baselines are ``{category: count}`` maps.

Counts must be integers in ``[0, 2**53]`` (exactly representable as
float64) and every baseline must have a total count of at least 1.
"""

from __future__ import annotations

import math
import numbers
from collections.abc import Iterable, Mapping
from dataclasses import dataclass, field
from typing import Any

from .errors import (
    InvalidBaselineError,
    InvalidConfigError,
    UnsupportedDetectorError,
    UnsupportedFeatureTypeError,
)

FORMAT_VERSION = 1

NUMERIC = "numeric"
CATEGORICAL = "categorical"

STATUS_OK = "ok"
STATUS_INSUFFICIENT_DATA = "insufficient_data"

#: Detector names (stored as ``metric_type``) in canonical output order.
CANONICAL_DETECTOR_ORDER: tuple[str, ...] = ("psi", "ks", "chi_squared", "js_divergence")

#: The feature type each detector applies to (EDD §20).
DETECTOR_FEATURE_TYPE: Mapping[str, str] = {
    "psi": NUMERIC,
    "ks": NUMERIC,
    "chi_squared": CATEGORICAL,
    "js_divergence": CATEGORICAL,
}

#: Largest count accepted: counts and totals stay exact in float64.
MAX_EXACT_COUNT = 2**53


def _is_bool(x: Any) -> bool:
    # Python bool and NumPy bool_ (bool_ is not a subclass of bool).
    return isinstance(x, bool) or type(x).__name__ == "bool_"


def _is_int(x: Any) -> bool:
    return isinstance(x, numbers.Integral) and not _is_bool(x)


def _is_real(x: Any) -> bool:
    return isinstance(x, numbers.Real) and not _is_bool(x)


def _validate_count(x: Any, what: str, error: type[Exception]) -> int:
    if not _is_int(x):
        raise error(f"{what} must be an integer")
    x = int(x)
    if x < 0 or x > MAX_EXACT_COUNT:
        raise error(f"{what} must be between 0 and 2**53")
    return x


def _require_keys(d: Any, required: set[str], where: str) -> None:
    if not isinstance(d, Mapping):
        raise InvalidBaselineError(f"{where} must be an object")
    for k in d:
        if not isinstance(k, str):
            raise InvalidBaselineError(f"{where} has a non-string key")
    keys = set(d)
    missing = required - keys
    if missing:
        raise InvalidBaselineError(f"{where} is missing key(s): {', '.join(sorted(missing))}")
    unknown = keys - required
    if unknown:
        raise InvalidBaselineError(f"{where} has unknown key(s): {', '.join(sorted(unknown))}")


# ---------------------------------------------------------------------------
# Baselines
# ---------------------------------------------------------------------------


@dataclass(frozen=True)
class NumericBaseline:
    """Histogram baseline for a numeric feature (see module docstring)."""

    bin_edges: tuple[float, ...]
    counts: tuple[int, ...]

    def __post_init__(self) -> None:
        edges = self.bin_edges
        if isinstance(edges, (str, bytes)) or not isinstance(edges, Iterable):
            raise InvalidBaselineError("bin_edges must be a list of numbers")
        edges = tuple(edges)
        if len(edges) < 2:
            raise InvalidBaselineError("bin_edges must contain at least 2 edges (1 internal bin)")
        clean: list[float] = []
        for e in edges:
            if not _is_real(e):
                raise InvalidBaselineError("bin_edges must contain only numbers")
            f = float(e)
            if not math.isfinite(f):
                raise InvalidBaselineError("bin_edges must be finite")
            clean.append(f)
        if any(b <= a for a, b in zip(clean, clean[1:], strict=False)):
            raise InvalidBaselineError("bin_edges must be strictly increasing")

        counts = self.counts
        if isinstance(counts, (str, bytes)) or not isinstance(counts, Iterable):
            raise InvalidBaselineError("counts must be a list of integers")
        counts = tuple(_validate_count(c, "counts entries", InvalidBaselineError) for c in counts)
        if len(counts) != len(clean) + 1:
            raise InvalidBaselineError(
                "counts must have len(bin_edges) + 1 entries (underflow, internal bins, overflow)"
            )
        total = sum(counts)
        if total < 1:
            raise InvalidBaselineError("baseline total count must be at least 1")
        if total > MAX_EXACT_COUNT:
            raise InvalidBaselineError("baseline total count must not exceed 2**53")
        object.__setattr__(self, "bin_edges", tuple(clean))
        object.__setattr__(self, "counts", counts)

    @property
    def feature_type(self) -> str:
        return NUMERIC

    @property
    def internal_bin_count(self) -> int:
        return len(self.bin_edges) - 1

    @property
    def total(self) -> int:
        return sum(self.counts)

    def to_dict(self) -> dict[str, Any]:
        return {
            "feature_type": NUMERIC,
            "bin_edges": list(self.bin_edges),
            "counts": list(self.counts),
        }

    @classmethod
    def from_dict(cls, d: Any) -> NumericBaseline:
        _require_keys(d, {"feature_type", "bin_edges", "counts"}, "numeric baseline")
        if d["feature_type"] != NUMERIC:
            raise InvalidBaselineError('numeric baseline must have feature_type "numeric"')
        if not isinstance(d["bin_edges"], list) or not isinstance(d["counts"], list):
            raise InvalidBaselineError("bin_edges and counts must be lists")
        return cls(bin_edges=tuple(d["bin_edges"]), counts=tuple(d["counts"]))


@dataclass(frozen=True)
class CategoricalBaseline:
    """Category-count baseline for a categorical (or boolean) feature.

    ``counts`` may be given as a mapping or as ``(category, count)`` pairs;
    it is stored as pairs sorted by Unicode code point, so equality and
    serialization never depend on dictionary order. Boolean features use the
    canonical categories ``"true"`` and ``"false"``.
    """

    counts: tuple[tuple[str, int], ...]

    def __post_init__(self) -> None:
        raw = self.counts
        if isinstance(raw, Mapping):
            pairs = list(raw.items())
        elif isinstance(raw, (str, bytes)) or not isinstance(raw, Iterable):
            raise InvalidBaselineError("categorical counts must be a mapping of category to count")
        else:
            pairs = []
            for p in raw:
                if not isinstance(p, tuple) or len(p) != 2:
                    raise InvalidBaselineError("categorical counts must be (category, count) pairs")
                pairs.append(p)
        seen: set[str] = set()
        clean: list[tuple[str, int]] = []
        for cat, cnt in pairs:
            if not isinstance(cat, str):
                raise InvalidBaselineError("categories must be strings")
            if cat in seen:
                raise InvalidBaselineError("categories must be unique")
            seen.add(cat)
            clean.append((cat, _validate_count(cnt, "category counts", InvalidBaselineError)))
        if not clean:
            raise InvalidBaselineError("categorical baseline must have at least one category")
        total = sum(c for _, c in clean)
        if total < 1:
            raise InvalidBaselineError("baseline total count must be at least 1")
        if total > MAX_EXACT_COUNT:
            raise InvalidBaselineError("baseline total count must not exceed 2**53")
        clean.sort(key=lambda kv: kv[0])
        object.__setattr__(self, "counts", tuple(clean))

    @property
    def feature_type(self) -> str:
        return CATEGORICAL

    @property
    def total(self) -> int:
        return sum(c for _, c in self.counts)

    def as_dict(self) -> dict[str, int]:
        """Category counts as a dict in sorted (code point) order."""
        return dict(self.counts)

    def to_dict(self) -> dict[str, Any]:
        return {"feature_type": CATEGORICAL, "counts": self.as_dict()}

    @classmethod
    def from_dict(cls, d: Any) -> CategoricalBaseline:
        _require_keys(d, {"feature_type", "counts"}, "categorical baseline")
        if d["feature_type"] != CATEGORICAL:
            raise InvalidBaselineError('categorical baseline must have feature_type "categorical"')
        if not isinstance(d["counts"], Mapping):
            raise InvalidBaselineError("categorical counts must be an object")
        return cls(counts=d["counts"])


Baseline = NumericBaseline | CategoricalBaseline


def baseline_from_dict(d: Any) -> Baseline:
    """Parse one feature's baseline, dispatching on ``feature_type``."""
    if not isinstance(d, Mapping):
        raise InvalidBaselineError("feature baseline must be an object")
    ft = d.get("feature_type")
    if not isinstance(ft, str):
        raise InvalidBaselineError("feature_type must be a string")
    if ft == NUMERIC:
        return NumericBaseline.from_dict(d)
    if ft == CATEGORICAL:
        return CategoricalBaseline.from_dict(d)
    raise UnsupportedFeatureTypeError(
        f"unsupported feature_type {ft!r} (supported: numeric, categorical)"
    )


@dataclass(frozen=True)
class BaselineStats:
    """All baselines for one model version, in the versioned format::

    {"format_version": 1, "features": {"<name>": {...}, ...}}
    """

    features: tuple[tuple[str, Baseline], ...]

    def __post_init__(self) -> None:
        raw = self.features
        items = list(raw.items()) if isinstance(raw, Mapping) else list(raw)
        seen: set[str] = set()
        clean: list[tuple[str, Baseline]] = []
        for name, b in items:
            if not isinstance(name, str) or not name:
                raise InvalidBaselineError("feature names must be non-empty strings")
            if name in seen:
                raise InvalidBaselineError("feature names must be unique")
            if not isinstance(b, (NumericBaseline, CategoricalBaseline)):
                raise InvalidBaselineError("each feature baseline must be numeric or categorical")
            seen.add(name)
            clean.append((name, b))
        clean.sort(key=lambda kv: kv[0])
        object.__setattr__(self, "features", tuple(clean))

    def as_mapping(self) -> dict[str, Baseline]:
        return dict(self.features)

    def to_dict(self) -> dict[str, Any]:
        return {
            "format_version": FORMAT_VERSION,
            "features": {name: b.to_dict() for name, b in self.features},
        }

    @classmethod
    def from_dict(cls, d: Any) -> BaselineStats:
        _require_keys(d, {"format_version", "features"}, "baseline statistics")
        if type(d["format_version"]) is not int or d["format_version"] != FORMAT_VERSION:
            raise InvalidBaselineError(f"format_version must be the integer {FORMAT_VERSION}")
        feats = d["features"]
        if not isinstance(feats, Mapping):
            raise InvalidBaselineError("features must be an object")
        parsed: list[tuple[str, Baseline]] = []
        for name, fd in feats.items():
            if not isinstance(name, str) or not name:
                raise InvalidBaselineError("feature names must be non-empty strings")
            parsed.append((name, baseline_from_dict(fd)))
        return cls(features=tuple(parsed))


# ---------------------------------------------------------------------------
# Configuration
# ---------------------------------------------------------------------------


def _detector_tuple(value: Any, feature_type: str, field_name: str) -> tuple[str, ...]:
    if isinstance(value, (str, bytes)) or not isinstance(value, Iterable):
        raise InvalidConfigError(f"{field_name} must be a list of detector names")
    names = list(value)
    for n in names:
        if not isinstance(n, str):
            raise InvalidConfigError(f"{field_name} must contain only strings")
        if n not in DETECTOR_FEATURE_TYPE:
            raise UnsupportedDetectorError(
                f"unknown detector {n!r} (supported: {', '.join(CANONICAL_DETECTOR_ORDER)})"
            )
        if DETECTOR_FEATURE_TYPE[n] != feature_type:
            raise InvalidConfigError(f"detector {n!r} does not apply to {feature_type} features")
    if len(set(names)) != len(names):
        raise InvalidConfigError(f"{field_name} contains duplicate detectors")
    return tuple(sorted(names, key=CANONICAL_DETECTOR_ORDER.index))


def _positive_int(value: Any, field_name: str) -> int:
    if not _is_int(value) or int(value) < 1:
        raise InvalidConfigError(f"{field_name} must be an integer >= 1")
    return int(value)


@dataclass(frozen=True)
class DetectorConfig:
    """Which detectors run, and the engine's tunables and safety caps.

    The ``max_*`` fields are robustness limits against pathological input,
    not performance targets.
    """

    numeric_detectors: tuple[str, ...] = ("psi", "ks")
    categorical_detectors: tuple[str, ...] = ("chi_squared", "js_divergence")
    psi_epsilon: float = 1e-4
    min_window_count: int = 1
    max_window_values: int = 1_000_000
    max_categories: int = 10_000
    max_bins: int = 1_024
    max_features: int = 1_000

    def __post_init__(self) -> None:
        object.__setattr__(
            self,
            "numeric_detectors",
            _detector_tuple(self.numeric_detectors, NUMERIC, "numeric_detectors"),
        )
        object.__setattr__(
            self,
            "categorical_detectors",
            _detector_tuple(self.categorical_detectors, CATEGORICAL, "categorical_detectors"),
        )
        eps = self.psi_epsilon
        if not _is_real(eps) or not math.isfinite(float(eps)) or not 0 < float(eps) < 1:
            raise InvalidConfigError("psi_epsilon must be a finite number in (0, 1)")
        object.__setattr__(self, "psi_epsilon", float(eps))
        for name in (
            "min_window_count",
            "max_window_values",
            "max_categories",
            "max_bins",
            "max_features",
        ):
            object.__setattr__(self, name, _positive_int(getattr(self, name), name))

    def detectors_for(self, feature_type: str) -> tuple[str, ...]:
        return self.numeric_detectors if feature_type == NUMERIC else self.categorical_detectors


# ---------------------------------------------------------------------------
# Results
# ---------------------------------------------------------------------------


@dataclass(frozen=True)
class DetectorResult:
    """One measurement. ``value`` maps to ``drift_metrics.value`` and
    ``metric_type`` to ``drift_metrics.metric_type`` (EDD §15.3).

    ``value`` and ``p_value`` are ``None`` when ``status`` is
    ``insufficient_data``. ``approximate`` is true for the binned KS
    statistic. The engine reports measurements only — there is no
    threshold or drift/no-drift decision (that is the Alert Engine, §21).
    """

    metric_type: str
    value: float | None
    p_value: float | None
    status: str
    approximate: bool

    def to_dict(self) -> dict[str, Any]:
        return {
            "metric_type": self.metric_type,
            "value": self.value,
            "p_value": self.p_value,
            "status": self.status,
            "approximate": self.approximate,
        }


@dataclass(frozen=True)
class FeatureResult:
    """Results for one feature. ``window_count`` counts usable window values
    (``drift_metrics.sample_count``); ``invalid_count`` counts excluded NaN
    values (always 0 for categorical features)."""

    name: str
    feature_type: str
    window_count: int
    baseline_count: int
    invalid_count: int
    detector_results: tuple[DetectorResult, ...] = field(default_factory=tuple)

    def to_dict(self) -> dict[str, Any]:
        return {
            "name": self.name,
            "feature_type": self.feature_type,
            "window_count": self.window_count,
            "baseline_count": self.baseline_count,
            "invalid_count": self.invalid_count,
            "detector_results": [r.to_dict() for r in self.detector_results],
        }


@dataclass(frozen=True)
class DriftReport:
    """Per-feature results, sorted by feature name."""

    features: tuple[FeatureResult, ...]

    def to_dict(self) -> dict[str, Any]:
        return {"features": [f.to_dict() for f in self.features]}
