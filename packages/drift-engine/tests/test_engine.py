import math

import numpy as np
import pytest

from drift_engine import (
    BaselineStats,
    CategoricalBaseline,
    DetectorConfig,
    InputLimitError,
    InvalidConfigError,
    InvalidInputError,
    NumericBaseline,
    UnsupportedFeatureTypeError,
    compute,
    psi,
)

NUM = NumericBaseline(bin_edges=(0.0, 10.0, 20.0), counts=(0, 5, 5, 0))
CAT = CategoricalBaseline(counts={"IN": 6, "US": 4})
BOOL = CategoricalBaseline(counts={"true": 5, "false": 5})
BASE = {"age": NUM, "country": CAT, "member": BOOL}


def by_name(report):
    return {f.name: f for f in report.features}


def test_multiple_features_full_report():
    window = {
        "age": [1, 2, 15, 15, 25, float("nan")],
        "country": ["IN", "US", "US", "UK"],
        "member": [True, False, True],
    }
    r = by_name(compute(window, BASE))
    assert [f.name for f in compute(window, BASE).features] == ["age", "country", "member"]

    age = r["age"]
    assert (age.feature_type, age.window_count, age.baseline_count, age.invalid_count) == (
        "numeric",
        5,
        10,
        1,
    )
    assert [d.metric_type for d in age.detector_results] == ["psi", "ks"]
    psi_r, ks_r = age.detector_results
    assert psi_r.value == pytest.approx(psi([0, 5, 5, 0], [0, 2, 2, 1]), rel=1e-12)
    assert (psi_r.p_value, psi_r.status, psi_r.approximate) == (None, "ok", False)
    assert ks_r.value == pytest.approx(0.2, rel=1e-12)
    assert (ks_r.p_value, ks_r.approximate) == (None, True)

    country = r["country"]
    assert [d.metric_type for d in country.detector_results] == ["chi_squared", "js_divergence"]
    chi = country.detector_results[0]
    assert chi.value > 0 and 0 < chi.p_value < 1 and chi.status == "ok"
    assert country.detector_results[1].p_value is None

    # booleans mapped to "true"/"false" and compared with the baseline
    assert r["member"].window_count == 3 and r["member"].detector_results[0].status == "ok"


def test_baseline_feature_missing_from_window_is_insufficient_data():
    r = by_name(compute({"age": [5]}, BASE))
    for name in ("country", "member"):
        f = r[name]
        assert f.window_count == 0 and f.invalid_count == 0
        assert all(
            d.status == "insufficient_data" and d.value is None and d.p_value is None
            for d in f.detector_results
        )
    assert r["age"].detector_results[0].status == "ok"


def test_extra_window_feature_raises():
    with pytest.raises(InvalidInputError, match="without a baseline"):
        compute({"age": [1], "unknown": [1]}, BASE)


def test_empty_and_below_minimum_windows_do_not_abort_the_report():
    r = by_name(compute({"age": [], "country": ["IN"]}, BASE, DetectorConfig(min_window_count=2)))
    assert all(d.status == "insufficient_data" for d in r["age"].detector_results)
    assert all(d.status == "insufficient_data" for d in r["country"].detector_results)
    assert r["country"].window_count == 1
    # KS keeps its approximate flag even without data
    assert [d.approximate for d in r["age"].detector_results] == [False, True]


def test_all_nan_window_is_insufficient_with_invalid_count():
    f = by_name(compute({"age": [float("nan")] * 3}, BASE))["age"]
    assert (f.window_count, f.invalid_count) == (0, 3)
    assert all(d.status == "insufficient_data" for d in f.detector_results)


def test_config_selects_detectors():
    cfg = DetectorConfig(numeric_detectors=["ks"], categorical_detectors=[])
    r = by_name(compute({"age": [5], "country": ["IN"]}, BASE, cfg))
    assert [d.metric_type for d in r["age"].detector_results] == ["ks"]
    assert r["country"].detector_results == ()


def test_identical_window_gives_zero_scores():
    window = {"age": [5] * 5 + [15] * 5, "country": ["IN"] * 6 + ["US"] * 4}
    r = by_name(compute(window, {"age": NUM, "country": CAT}))
    assert r["age"].detector_results[0].value == pytest.approx(0.0, abs=1e-15)
    assert r["age"].detector_results[1].value == 0.0
    assert r["country"].detector_results[0].value == pytest.approx(0.0, abs=1e-12)
    assert r["country"].detector_results[1].value == 0.0


def test_accepts_baseline_stats_object_and_numpy_windows():
    stats = BaselineStats(features={"age": NUM, "country": CAT})
    r = compute({"age": np.array([1.0, 11.0]), "country": np.array(["IN", "US"])}, stats)
    assert [f.name for f in r.features] == ["age", "country"]


def test_invalid_configuration_object():
    with pytest.raises(InvalidConfigError):
        compute({}, BASE, {"numeric_detectors": ["psi"]})


def test_unsupported_feature_type_in_baseline_mapping():
    with pytest.raises(UnsupportedFeatureTypeError):
        compute({}, {"emb": {"feature_type": "embedding"}})


@pytest.mark.parametrize(
    "window",
    [
        {"age": ["5"]},  # strings for a numeric feature
        {"age": [True]},  # booleans are categorical, not numeric
        {"country": [1, 2]},  # numbers for a categorical feature
        {"member": [True, "false"]},  # mixed representations
        {"age": 5},  # not a sequence
        {1: [1]},  # non-string feature name
    ],
)
def test_window_baseline_mismatch(window):
    with pytest.raises(InvalidInputError):
        compute(window, BASE)


def test_bad_top_level_arguments():
    with pytest.raises(InvalidInputError):
        compute([("age", [1])], BASE)
    with pytest.raises(InvalidInputError):
        compute({}, [("age", NUM)])


def test_errors_do_not_leak_values():
    secret = "SSN-123-45-6789"
    with pytest.raises(InvalidInputError) as ei:
        compute({"age": [1.0, secret]}, BASE)
    assert secret not in str(ei.value)
    with pytest.raises(InvalidInputError) as ei:
        compute({"member": [True, secret]}, BASE)
    assert secret not in str(ei.value)


def test_results_are_never_nan_or_inf():
    rng = np.random.default_rng(7)  # randomness only in the test inputs
    edges = tuple(np.linspace(-3, 3, 21))
    nb = NumericBaseline(bin_edges=edges, counts=tuple(int(x) for x in rng.integers(0, 50, 22)))
    for shift in (-10, -1, 0, 0.5, 10):
        vals = list(rng.normal(shift, 1, 200)) + [float("inf"), float("-inf"), float("nan")]
        f = compute({"x": vals}, {"x": nb}).features[0]
        assert all(math.isfinite(d.value) for d in f.detector_results)


# ---------------------------------------------------------------- safety caps


def test_max_window_values():
    with pytest.raises(InputLimitError):
        compute({"age": [1.0] * 4}, BASE, DetectorConfig(max_window_values=3))
    with pytest.raises(InputLimitError):
        compute({"country": ["IN"] * 4}, BASE, DetectorConfig(max_window_values=3))


def test_max_categories():
    with pytest.raises(InputLimitError):  # baseline categories
        compute(
            {},
            {"c": CategoricalBaseline(counts={"a": 1, "b": 1, "c": 1})},
            DetectorConfig(max_categories=2),
        )
    with pytest.raises(InputLimitError):  # union of baseline and window
        compute(
            {"c": ["c"]},
            {"c": CategoricalBaseline(counts={"a": 1, "b": 1})},
            DetectorConfig(max_categories=2),
        )


def test_max_bins():
    nb = NumericBaseline(bin_edges=(0, 1, 2, 3), counts=(1, 1, 1, 1, 1))  # 3 internal bins
    with pytest.raises(InputLimitError):
        compute({}, {"x": nb}, DetectorConfig(max_bins=2))
    assert compute({}, {"x": nb}, DetectorConfig(max_bins=3)).features[0].name == "x"


def test_max_features():
    with pytest.raises(InputLimitError):
        compute({}, BASE, DetectorConfig(max_features=2))
