"""Detector formulas against independently hand-calculated fixtures.

Expected values come from closed forms written out here with the ``math``
module (e.g. the chi-squared survival function for 1 and 2 degrees of
freedom), not from the SciPy functions the detectors use.
"""

import math

import numpy as np
import pytest
from scipy.spatial.distance import jensenshannon
from scipy.stats import ks_2samp

from drift_engine import (
    InvalidInputError,
    chi_squared_homogeneity,
    js_divergence,
    ks_binned,
    psi,
)

REL = 1e-12


# ---------------------------------------------------------------- PSI


def test_psi_hand_fixture():
    # p = (.5, .3, .2), q = (.4, .4, .2); no zero bins, epsilon irrelevant.
    expected = (0.5 - 0.4) * math.log(0.5 / 0.4) + (0.3 - 0.4) * math.log(0.3 / 0.4)
    assert expected == pytest.approx(0.0510825623765991, rel=1e-12)
    assert psi([50, 30, 20], [40, 40, 20]) == pytest.approx(expected, rel=REL)


def test_psi_identical_distributions_is_zero():
    assert psi([5, 0, 7, 3], [5, 0, 7, 3]) == 0.0
    assert psi([1, 2, 3], [10, 20, 30]) == pytest.approx(0.0, abs=1e-15)


def test_psi_zero_bins_epsilon_floor_and_renormalization():
    # p = (1, 0) -> floor (1, .25) -> renormalize (.8, .2); q symmetric (.2, .8)
    expected = (0.8 - 0.2) * math.log(0.8 / 0.2) + (0.2 - 0.8) * math.log(0.2 / 0.8)
    assert psi([1, 0], [0, 1], epsilon=0.25) == pytest.approx(expected, rel=REL)
    assert expected == pytest.approx(1.2 * math.log(4), rel=REL)


def test_psi_renormalizes_both_sides():
    # p = (.75, .25, 0) -> (.75, .25, .1) / 1.1 ; q = (1/3, 1/3, 1/3) unchanged
    p = [0.75 / 1.1, 0.25 / 1.1, 0.1 / 1.1]
    q = [1 / 3] * 3
    expected = sum((a - b) * math.log(a / b) for a, b in zip(p, q, strict=True))
    assert psi([3, 1, 0], [1, 1, 1], epsilon=0.1) == pytest.approx(expected, rel=REL)


def test_psi_regression_default_epsilon_is_1e_4_and_result_finite():
    # Disjoint supports: without the floor this would be infinite.
    p = [1 / (1 + 1e-4), 1e-4 / (1 + 1e-4)]
    expected = 2 * (p[0] - p[1]) * math.log(p[0] / p[1])
    value = psi([10, 0], [0, 10])
    assert math.isfinite(value)
    assert value == pytest.approx(expected, rel=REL)


@pytest.mark.parametrize("eps", [0, -1e-4, 1, 2, float("nan"), float("inf"), True])
def test_psi_rejects_bad_epsilon(eps):
    with pytest.raises(InvalidInputError):
        psi([1, 1], [1, 1], epsilon=eps)


# ---------------------------------------------------------------- KS


def test_ks_hand_fixture():
    # Baseline CDF at edges: 0, .5, 1, 1 ; window: 0, .4, .8, 1 -> D = .2
    assert ks_binned([0, 5, 5, 0], [0, 2, 2, 1]) == pytest.approx(0.2, rel=REL)


def test_ks_identical_distributions_is_zero():
    assert ks_binned([3, 1, 4, 1, 5], [3, 1, 4, 1, 5]) == 0.0
    assert ks_binned([1, 2, 3], [2, 4, 6]) == 0.0


def test_ks_disjoint_is_one_and_bounded():
    assert ks_binned([10, 0, 0], [0, 0, 7]) == 1.0
    assert 0.0 <= ks_binned([1, 0, 5, 9], [4, 4, 0, 1]) <= 1.0


def test_ks_regression_equals_exact_ks_when_values_lie_on_bin_edges():
    # Every value sits exactly on an edge, so the binned CDFs are exact.
    edges = [0.0, 1.0, 2.0, 3.0]
    base = [0.0] * 4 + [1.0] * 3 + [2.0] * 2 + [3.0] * 1
    win = [0.0] * 1 + [1.0] * 1 + [2.0] * 3 + [3.0] * 5
    bc = np.bincount(np.searchsorted(edges, base, side="right"), minlength=5)
    wc = np.bincount(np.searchsorted(edges, win, side="right"), minlength=5)
    assert ks_binned(bc, wc) == pytest.approx(ks_2samp(base, win).statistic, rel=REL)


# ---------------------------------------------------------------- Chi-squared


def test_chi_squared_textbook_2x3():
    # Rows (10,20,30) and (20,20,20); expected 15/20/25 per row.
    stat_expected = 2 * (25 / 15) + 2 * (25 / 25)  # = 5.333...
    p_expected = math.exp(-stat_expected / 2)  # chi2 sf for 2 dof
    stat, p = chi_squared_homogeneity({"a": 10, "b": 20, "c": 30}, {"a": 20, "b": 20, "c": 20})
    assert stat == pytest.approx(stat_expected, rel=REL)
    assert p == pytest.approx(p_expected, rel=1e-10)


def test_chi_squared_category_only_in_window():
    # Table [[10, 0], [5, 5]]: expected 7.5 / 2.5 per row, 1 dof.
    stat_expected = 2 * (2.5**2 / 7.5) + 2 * (2.5**2 / 2.5)
    p_expected = math.erfc(math.sqrt(stat_expected / 2))  # chi2 sf for 1 dof
    stat, p = chi_squared_homogeneity({"a": 10}, {"a": 5, "b": 5})
    assert stat == pytest.approx(stat_expected, rel=REL)
    assert p == pytest.approx(p_expected, rel=1e-10)


def test_chi_squared_category_only_in_baseline_is_symmetric():
    assert chi_squared_homogeneity({"a": 5, "b": 5}, {"a": 10}) == pytest.approx(
        chi_squared_homogeneity({"a": 10}, {"a": 5, "b": 5}), rel=REL
    )


def test_chi_squared_identical_distributions():
    stat, p = chi_squared_homogeneity({"x": 3, "y": 6}, {"x": 3, "y": 6})
    assert stat == pytest.approx(0.0, abs=1e-12)
    assert p == pytest.approx(1.0, rel=1e-12)


def test_chi_squared_drops_all_zero_columns_and_single_category_case():
    # b is zero on both sides, c only appears as a zero: one useful column.
    assert chi_squared_homogeneity({"a": 5, "b": 0}, {"a": 3, "c": 0}) == (0.0, 1.0)
    assert chi_squared_homogeneity({"only": 7}, {"only": 2}) == (0.0, 1.0)
    # The zero column must not change the statistic.
    assert chi_squared_homogeneity({"a": 10, "z": 0}, {"a": 5, "b": 5}) == pytest.approx(
        chi_squared_homogeneity({"a": 10}, {"a": 5, "b": 5}), rel=REL
    )


# ---------------------------------------------------------------- Jensen-Shannon


def test_js_identical_is_zero_and_disjoint_is_one():
    assert js_divergence({"a": 2, "b": 5}, {"a": 4, "b": 10}) == 0.0
    assert js_divergence({"a": 3}, {"b": 9}) == 1.0


def test_js_known_fixture():
    # P = (1/2, 1/2), Q = (1, 0), M = (3/4, 1/4)
    kl_pm = 0.5 * math.log2(0.5 / 0.75) + 0.5 * math.log2(0.5 / 0.25)
    kl_qm = 1.0 * math.log2(1.0 / 0.75)
    expected = 0.5 * kl_pm + 0.5 * kl_qm
    assert js_divergence({"a": 1, "b": 1}, {"a": 4}) == pytest.approx(expected, rel=REL)


def test_js_regression_is_divergence_not_scipy_distance():
    p, q = {"a": 1, "b": 1}, {"a": 4}
    distance = jensenshannon([0.5, 0.5], [1.0, 0.0], base=2)
    value = js_divergence(p, q)
    assert value == pytest.approx(distance**2, rel=1e-12)
    assert value != pytest.approx(distance, rel=1e-3)


def test_js_is_bounded():
    for b, w in [({"a": 1, "b": 99}, {"a": 99, "b": 1}), ({"a": 1e-300, "b": 1}, {"a": 1})]:
        assert 0.0 <= js_divergence(b, w) <= 1.0


# ---------------------------------------------------------------- input validation


@pytest.mark.parametrize(
    ("b", "w"),
    [
        ([1, 2], [1]),
        ([], []),
        ([0, 0], [1, 1]),
        ([1, -1], [1, 1]),
        ([1, float("nan")], [1, 1]),
        ([1, float("inf")], [1, 1]),
        ("ab", "ab"),
        ([True, 1], [1, 1]),
    ],
)
def test_numeric_detectors_reject_bad_counts(b, w):
    with pytest.raises(InvalidInputError):
        psi(b, w)
    with pytest.raises(InvalidInputError):
        ks_binned(b, w)


@pytest.mark.parametrize(
    ("b", "w"),
    [
        ({}, {"a": 1}),
        ({"a": 0}, {"a": 1}),
        ({"a": -1}, {"a": 1}),
        ({1: 1}, {"a": 1}),
        ([1, 2], {"a": 1}),
        ({"a": float("nan")}, {"a": 1}),
    ],
)
def test_categorical_detectors_reject_bad_counts(b, w):
    with pytest.raises(InvalidInputError):
        chi_squared_homogeneity(b, w)
    with pytest.raises(InvalidInputError):
        js_divergence(b, w)


def test_detectors_never_return_nan_or_inf_on_extreme_inputs():
    big = 2**53
    cases = [([big, 1, 0], [0, 1, big]), ([1, 0, 0, 0], [0, 0, 0, 1]), ([1e-300, 1], [1, 1e-300])]
    for b, w in cases:
        assert math.isfinite(psi(b, w))
        assert math.isfinite(ks_binned(b, w))
    cat = [({"a": big, "b": 1}, {"a": 1, "b": big}), ({"a": 1e-300, "b": 1.0}, {"b": 1.0})]
    for b, w in cat:
        s, p = chi_squared_homogeneity(b, w)
        assert math.isfinite(s) and 0.0 <= p <= 1.0
        assert math.isfinite(js_divergence(b, w))


def test_category_union_is_code_point_sorted_with_zero_fill():
    from drift_engine.detectors import align_categories

    cats, b, w = align_categories({"b": 2, "Z": 1, "é": 4}, {"a": 3, "b": 1})
    assert cats == ("Z", "a", "b", "é")
    assert b.tolist() == [1.0, 0.0, 2.0, 4.0]
    assert w.tolist() == [0.0, 3.0, 1.0, 0.0]
