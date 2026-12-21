"""Typed errors raised by the drift engine.

Every error message describes *what* is wrong (a field, a feature name, a
size) and never echoes feature values, category values or other tenant
data.

Data conditions that are normal in operation (an empty or too-small
window, a feature absent from the window) are NOT errors: they are
reported as ``status="insufficient_data"`` results so one sparse feature
never aborts a whole report.
"""


class DriftEngineError(Exception):
    """Base class for every error raised by the drift engine."""


class InvalidConfigError(DriftEngineError):
    """The detector configuration is invalid (bad values, duplicates, or a
    detector that does not apply to the feature type it is configured for)."""


class InvalidBaselineError(DriftEngineError):
    """Baseline statistics are malformed (bad structure, edges or counts)."""


class InvalidInputError(DriftEngineError):
    """Window data is malformed or does not match the baseline (e.g. a
    window feature with no baseline, or values of the wrong kind)."""


class UnsupportedDetectorError(DriftEngineError):
    """A detector name that is not in the engine's fixed registry."""


class UnsupportedFeatureTypeError(DriftEngineError):
    """A feature type the engine does not support (e.g. embeddings)."""


class InputLimitError(DriftEngineError):
    """A configured safety cap was exceeded (window size, categories, bins,
    features). Caps are robustness limits, not performance targets."""
