"""One window through the frozen drift engine, as the stream worker does it.

The stream worker's Python bridge (workers/stream-worker/bridge/
drift_bridge.py, ``handle``) drops features the baseline does not have
("no_baseline_feature") or whose kind does not match the baseline type
("type_mismatch"), then calls ``drift_engine.compute(window, baseline,
DetectorConfig())``. Its Go side (metrics_writer.go, ``rowsFromReport``)
stores one row per (feature, detector) result with status "ok", a value,
and a stored metric type; ``sample_count`` is the feature's usable window
count. EDD §18: one computation library for stream and batch.
"""

from __future__ import annotations

import math
from collections.abc import Mapping
from dataclasses import dataclass
from typing import Any

from .windows import FeatureBuffer

STORED_METRIC_TYPES = frozenset({"psi", "ks", "chi_squared", "js_divergence"})
KIND_TO_BASELINE_TYPE = {"numeric": "numeric", "categorical": "categorical", "boolean": "categorical"}


class InvalidData(Exception):
    """Permanent: the stored baseline or the data cannot be used."""


@dataclass(frozen=True)
class MetricRow:
    feature_name: str
    metric_type: str
    value: float
    sample_count: int


def load_baseline(computed_stats: Any) -> Any:
    from drift_engine import BaselineStats
    from drift_engine.errors import InvalidBaselineError

    try:
        return BaselineStats.from_dict(computed_stats)
    except (InvalidBaselineError, OverflowError, ValueError, TypeError) as e:
        raise InvalidData(f"baseline statistics are malformed ({type(e).__name__})") from None


def compute_window(baseline: Any, buffers: Mapping[str, FeatureBuffer]) -> list[MetricRow]:
    """Rows of one window, or [] when no feature is usable."""
    from drift_engine import DetectorConfig, compute

    types = {name: b.feature_type for name, b in baseline.features}
    data: dict[str, list[Any]] = {}
    for name in sorted(buffers):
        fb = buffers[name]
        if fb.mixed or not fb.values or fb.kind is None:
            continue
        if name not in types or KIND_TO_BASELINE_TYPE[fb.kind] != types[name]:
            continue
        data[name] = list(fb.values)
    if not data:
        return []
    report = compute(data, baseline, DetectorConfig())
    rows: list[MetricRow] = []
    for f in report.features:
        for d in f.detector_results:
            if d.status != "ok" or d.value is None or d.metric_type not in STORED_METRIC_TYPES:
                continue
            v = float(d.value)
            if not math.isfinite(v) or f.window_count < 0:
                raise InvalidData("the drift engine returned an invalid measurement")
            rows.append(MetricRow(f.name, d.metric_type, v, int(f.window_count)))
    return rows
