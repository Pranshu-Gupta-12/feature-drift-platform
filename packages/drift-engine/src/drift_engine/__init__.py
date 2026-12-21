"""fddp-drift-engine — the pure drift-computation library shared by the
stream and batch workers (EDD §18, §20).

Main entry point: :func:`compute`. Lower-level pure functions are exported
for direct use and testing.
"""

from .binning import bin_numeric, count_categories
from .detectors import chi_squared_homogeneity, js_divergence, ks_binned, psi
from .engine import compute
from .errors import (
    DriftEngineError,
    InputLimitError,
    InvalidBaselineError,
    InvalidConfigError,
    InvalidInputError,
    UnsupportedDetectorError,
    UnsupportedFeatureTypeError,
)
from .models import (
    CANONICAL_DETECTOR_ORDER,
    FORMAT_VERSION,
    BaselineStats,
    CategoricalBaseline,
    DetectorConfig,
    DetectorResult,
    DriftReport,
    FeatureResult,
    NumericBaseline,
    baseline_from_dict,
)

__all__ = [
    "compute",
    "psi",
    "ks_binned",
    "chi_squared_homogeneity",
    "js_divergence",
    "bin_numeric",
    "count_categories",
    "BaselineStats",
    "NumericBaseline",
    "CategoricalBaseline",
    "baseline_from_dict",
    "DetectorConfig",
    "DriftReport",
    "FeatureResult",
    "DetectorResult",
    "CANONICAL_DETECTOR_ORDER",
    "FORMAT_VERSION",
    "DriftEngineError",
    "InvalidConfigError",
    "InvalidBaselineError",
    "InvalidInputError",
    "UnsupportedDetectorError",
    "UnsupportedFeatureTypeError",
    "InputLimitError",
]
