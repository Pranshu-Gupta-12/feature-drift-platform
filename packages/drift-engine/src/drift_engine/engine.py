"""``compute(window_data, baseline_stats, detector_config) -> DriftReport``
— the EDD §20 entry point shared by the stream and batch workers.

For each baseline feature (in name order) the engine counts the window
values against that baseline (numeric: the baseline's own bin edges;
categorical: category counts) and runs the configured detectors in
canonical order. It is pure: no I/O, logging, clock, randomness or
global mutable state.
"""

from __future__ import annotations

from collections.abc import Mapping
from typing import Any

from .binning import bin_numeric, count_categories
from .detectors import REGISTRY
from .errors import (
    InputLimitError,
    InvalidConfigError,
    InvalidInputError,
    UnsupportedFeatureTypeError,
)
from .models import (
    STATUS_INSUFFICIENT_DATA,
    STATUS_OK,
    BaselineStats,
    CategoricalBaseline,
    DetectorConfig,
    DetectorResult,
    DriftReport,
    FeatureResult,
    NumericBaseline,
)


def _baselines(baseline_stats: Any) -> dict[str, Any]:
    if isinstance(baseline_stats, BaselineStats):
        return baseline_stats.as_mapping()
    if not isinstance(baseline_stats, Mapping):
        raise InvalidInputError(
            "baseline_stats must be a BaselineStats or a mapping of feature baselines"
        )
    out: dict[str, Any] = {}
    for name, b in baseline_stats.items():
        if not isinstance(name, str) or not name:
            raise InvalidInputError("feature names must be non-empty strings")
        if not isinstance(b, (NumericBaseline, CategoricalBaseline)):
            raise UnsupportedFeatureTypeError(
                f"feature {name!r}: baseline must be a NumericBaseline or CategoricalBaseline"
            )
        out[name] = b
    return out


def _insufficient(names: tuple[str, ...]) -> tuple[DetectorResult, ...]:
    return tuple(
        DetectorResult(n, None, None, STATUS_INSUFFICIENT_DATA, REGISTRY[n].approximate)
        for n in names
    )


def compute(
    window_data: Mapping[str, Any],
    baseline_stats: BaselineStats | Mapping[str, NumericBaseline | CategoricalBaseline],
    detector_config: DetectorConfig | None = None,
) -> DriftReport:
    """Compare window data with baseline statistics, per feature.

    * A window feature without a baseline raises :class:`InvalidInputError`.
    * A baseline feature without window data, or with fewer than
      ``min_window_count`` usable values, yields ``insufficient_data``
      results (it does not abort the report).
    * NaN numeric values are excluded and reported as ``invalid_count``.
    """
    config = DetectorConfig() if detector_config is None else detector_config
    if not isinstance(config, DetectorConfig):
        raise InvalidConfigError("detector_config must be a DetectorConfig")
    if not isinstance(window_data, Mapping):
        raise InvalidInputError("window_data must be a mapping of feature name to values")
    baselines = _baselines(baseline_stats)

    for name in window_data:
        if not isinstance(name, str) or not name:
            raise InvalidInputError("feature names must be non-empty strings")
    extra = sorted(set(window_data) - set(baselines))
    if extra:
        raise InvalidInputError(
            f"window feature(s) without a baseline: {', '.join(repr(n) for n in extra)}"
        )
    if len(baselines) > config.max_features:
        raise InputLimitError(
            f"{len(baselines)} features exceed the limit of {config.max_features}"
        )

    results: list[FeatureResult] = []
    for name in sorted(baselines):
        results.append(_compute_feature(name, baselines[name], window_data.get(name), config))
    return DriftReport(features=tuple(results))


def _compute_feature(
    name: str, baseline: Any, values: Any, config: DetectorConfig
) -> FeatureResult:
    detectors = config.detectors_for(baseline.feature_type)

    if isinstance(baseline, NumericBaseline):
        if baseline.internal_bin_count > config.max_bins:
            raise InputLimitError(
                f"feature {name!r}: {baseline.internal_bin_count} bins exceed "
                f"the limit of {config.max_bins}"
            )
        b_counts: Any = baseline.counts
        if values is None:
            w_counts: Any = None
            window_count = invalid = 0
        else:
            try:
                w_counts, invalid = bin_numeric(
                    values, baseline.bin_edges, config.max_window_values
                )
            except (InvalidInputError, InputLimitError) as e:
                raise type(e)(f"feature {name!r}: {e}") from None
            window_count = sum(w_counts)
    else:
        if len(baseline.counts) > config.max_categories:
            raise InputLimitError(
                f"feature {name!r}: {len(baseline.counts)} categories exceed "
                f"the limit of {config.max_categories}"
            )
        b_counts = baseline.as_dict()
        invalid = 0
        if values is None:
            w_counts, window_count = None, 0
        else:
            try:
                w_counts = count_categories(values, config.max_window_values, config.max_categories)
            except (InvalidInputError, InputLimitError) as e:
                raise type(e)(f"feature {name!r}: {e}") from None
            union = len(set(b_counts) | set(w_counts))
            if union > config.max_categories:
                raise InputLimitError(
                    f"feature {name!r}: {union} categories exceed "
                    f"the limit of {config.max_categories}"
                )
            window_count = sum(w_counts.values())

    if w_counts is None or window_count < config.min_window_count:
        detector_results = _insufficient(detectors)
    else:
        out = []
        for d in detectors:
            spec = REGISTRY[d]
            value, p_value = spec.run(b_counts, w_counts, config.psi_epsilon)
            out.append(DetectorResult(d, value, p_value, STATUS_OK, spec.approximate))
        detector_results = tuple(out)

    return FeatureResult(
        name=name,
        feature_type=baseline.feature_type,
        window_count=window_count,
        baseline_count=baseline.total,
        invalid_count=invalid,
        detector_results=detector_results,
    )
