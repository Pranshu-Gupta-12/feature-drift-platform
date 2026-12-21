import copy
import json

import numpy as np
import pytest

from drift_engine import (
    BaselineStats,
    CategoricalBaseline,
    DetectorConfig,
    InvalidBaselineError,
    InvalidConfigError,
    NumericBaseline,
    UnsupportedDetectorError,
    UnsupportedFeatureTypeError,
    baseline_from_dict,
)

VALID = {
    "format_version": 1,
    "features": {
        "age": {"feature_type": "numeric", "bin_edges": [0, 18.5, 65], "counts": [0, 3, 10, 2]},
        "country": {"feature_type": "categorical", "counts": {"US": 4, "IN": 6, "UK": 0}},
    },
}


def test_round_trip_is_exact_and_canonical():
    stats = BaselineStats.from_dict(VALID)
    out = stats.to_dict()
    assert out == {
        "format_version": 1,
        "features": {
            "age": {
                "feature_type": "numeric",
                "bin_edges": [0.0, 18.5, 65.0],
                "counts": [0, 3, 10, 2],
            },
            "country": {"feature_type": "categorical", "counts": {"IN": 6, "UK": 0, "US": 4}},
        },
    }
    assert list(out["features"]["country"]["counts"]) == ["IN", "UK", "US"]
    again = BaselineStats.from_dict(json.loads(json.dumps(out)))
    assert again == stats and again.to_dict() == out


def test_feature_order_does_not_affect_equality_or_serialization():
    rev = {"format_version": 1, "features": dict(reversed(list(VALID["features"].items())))}
    a, b = BaselineStats.from_dict(VALID), BaselineStats.from_dict(rev)
    assert a == b
    assert json.dumps(a.to_dict()) == json.dumps(b.to_dict())


def test_constructors_accept_numpy_values():
    nb = NumericBaseline(bin_edges=np.array([0.0, 1.0]), counts=np.array([1, 2, 3]))
    assert nb.counts == (1, 2, 3) and nb.total == 6 and nb.internal_bin_count == 1
    cb = CategoricalBaseline(counts={"b": np.int64(2), "a": 1})
    assert cb.counts == (("a", 1), ("b", 2))


def mutate(path, value=None, delete=False):
    d = copy.deepcopy(VALID)
    cur = d
    for k in path[:-1]:
        cur = cur[k]
    if delete:
        del cur[path[-1]]
    else:
        cur[path[-1]] = value
    return d


@pytest.mark.parametrize(
    "doc",
    [
        "not an object",
        mutate(["format_version"], 2),
        mutate(["format_version"], "1"),
        mutate(["format_version"], True),
        mutate(["format_version"], delete=True),
        mutate(["extra"], 1),
        mutate(["features"], []),
        mutate(["features", ""], {"feature_type": "categorical", "counts": {"a": 1}}),
        mutate(["features", "age", "extra"], 1),
        mutate(["features", "age", "counts"], delete=True),
        mutate(["features", "age", "feature_type"], 5),
        # invalid edges
        mutate(["features", "age", "bin_edges"], [0]),
        mutate(["features", "age", "bin_edges"], [0, 0, 65]),
        mutate(["features", "age", "bin_edges"], [65, 18.5, 0]),
        mutate(["features", "age", "bin_edges"], [0, float("inf"), 65]),
        mutate(["features", "age", "bin_edges"], [0, float("nan"), 65]),
        mutate(["features", "age", "bin_edges"], [0, "18", 65]),
        mutate(["features", "age", "bin_edges"], [0, True, 65]),
        mutate(["features", "age", "bin_edges"], "0,1"),
        # invalid counts
        mutate(["features", "age", "counts"], [0, 3, 10]),
        mutate(["features", "age", "counts"], [0, 3, 10, 2, 1]),
        mutate(["features", "age", "counts"], [0, -3, 10, 2]),
        mutate(["features", "age", "counts"], [0, 3.0, 10, 2]),
        mutate(["features", "age", "counts"], [0, True, 10, 2]),
        mutate(["features", "age", "counts"], [0, 0, 0, 0]),
        mutate(["features", "age", "counts"], [0, 2**53, 1, 0]),
        mutate(["features", "country", "counts"], {}),
        mutate(["features", "country", "counts"], {"a": 0}),
        mutate(["features", "country", "counts"], {"a": "1"}),
        mutate(["features", "country", "counts"], [["a", 1]]),
        mutate(["features", "country", "counts"], {"a": -1}),
    ],
)
def test_malformed_baselines_rejected(doc):
    with pytest.raises(InvalidBaselineError):
        BaselineStats.from_dict(doc)


def test_unsupported_feature_type():
    with pytest.raises(UnsupportedFeatureTypeError):
        baseline_from_dict({"feature_type": "embedding", "dims": 3})


def test_numeric_and_categorical_from_dict_check_their_own_type():
    with pytest.raises(InvalidBaselineError):
        NumericBaseline.from_dict(
            {"feature_type": "categorical", "bin_edges": [0, 1], "counts": [1, 1, 1]}
        )
    with pytest.raises(InvalidBaselineError):
        CategoricalBaseline.from_dict({"feature_type": "numeric", "counts": {"a": 1}})


def test_duplicate_categories_rejected():
    with pytest.raises(InvalidBaselineError):
        CategoricalBaseline(counts=(("a", 1), ("a", 2)))


def test_baselines_are_immutable():
    nb = NumericBaseline(bin_edges=(0, 1), counts=(1, 1, 1))
    with pytest.raises(AttributeError):
        nb.counts = (2, 2, 2)


# ---------------------------------------------------------------- DetectorConfig


def test_default_config():
    c = DetectorConfig()
    assert c.numeric_detectors == ("psi", "ks")
    assert c.categorical_detectors == ("chi_squared", "js_divergence")
    assert (c.psi_epsilon, c.min_window_count) == (1e-4, 1)
    assert (c.max_window_values, c.max_categories, c.max_bins, c.max_features) == (
        1_000_000,
        10_000,
        1_024,
        1_000,
    )


def test_config_detectors_are_stored_in_canonical_order():
    c = DetectorConfig(numeric_detectors=["ks", "psi"], categorical_detectors=["js_divergence"])
    assert c.numeric_detectors == ("psi", "ks")
    assert c.categorical_detectors == ("js_divergence",)


def test_unknown_detector():
    for name in ["wasserstein", "kl", "mmd", "PSI"]:
        with pytest.raises(UnsupportedDetectorError):
            DetectorConfig(numeric_detectors=[name])


@pytest.mark.parametrize(
    "kwargs",
    [
        {"numeric_detectors": ["chi_squared"]},
        {"categorical_detectors": ["psi"]},
        {"numeric_detectors": ["psi", "psi"]},
        {"numeric_detectors": "psi"},
        {"numeric_detectors": [1]},
        {"psi_epsilon": 0},
        {"psi_epsilon": 1},
        {"psi_epsilon": float("nan")},
        {"psi_epsilon": "0.1"},
        {"min_window_count": 0},
        {"min_window_count": 1.5},
        {"max_bins": 0},
        {"max_features": True},
    ],
)
def test_invalid_config(kwargs):
    with pytest.raises(InvalidConfigError):
        DetectorConfig(**kwargs)
