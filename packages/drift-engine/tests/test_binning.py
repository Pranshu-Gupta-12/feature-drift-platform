import math

import numpy as np
import pytest

from drift_engine import InputLimitError, InvalidInputError, bin_numeric, count_categories

EDGES = [0.0, 10.0, 20.0]  # bins: (-inf,0) [0,10) [10,20) [20,+inf)


def test_normal_values():
    assert bin_numeric([1, 5, 12, 19.9], EDGES) == ((0, 2, 2, 0), 0)


def test_exact_boundaries_go_to_the_bin_starting_at_the_edge():
    assert bin_numeric([0.0], EDGES) == ((0, 1, 0, 0), 0)
    assert bin_numeric([10.0], EDGES) == ((0, 0, 1, 0), 0)
    assert bin_numeric([20.0], EDGES) == ((0, 0, 0, 1), 0)
    assert bin_numeric([math.nextafter(0.0, -1.0)], EDGES) == ((1, 0, 0, 0), 0)
    assert bin_numeric([math.nextafter(20.0, -1.0)], EDGES) == ((0, 0, 1, 0), 0)


def test_underflow_overflow_and_infinities():
    assert bin_numeric([-5, 25, float("-inf"), float("inf")], EDGES) == ((2, 0, 0, 2), 0)


def test_nan_is_excluded_and_counted():
    assert bin_numeric([float("nan"), 5, float("nan")], EDGES) == ((0, 1, 0, 0), 2)
    assert bin_numeric([float("nan")], EDGES) == ((0, 0, 0, 0), 1)


def test_negative_large_tiny_and_constant_values():
    edges = [-1e300, -1.0, 0.0, 1e-300, 1e300]
    counts, invalid = bin_numeric([-1e308, -5.0, -0.5, 5e-324, 1.0, 1e308], edges)
    assert counts == (1, 1, 1, 1, 1, 1) and invalid == 0
    assert bin_numeric([7.0] * 5, EDGES) == ((0, 1 * 5, 0, 0), 0)


def test_every_non_nan_value_lands_in_exactly_one_bin():
    rng = np.random.default_rng(1234)  # randomness only in the test inputs
    vals = np.concatenate([rng.normal(10, 15, 5000), [np.inf, -np.inf, np.nan, 0, 10, 20]])
    counts, invalid = bin_numeric(vals, EDGES)
    assert invalid == 1 and sum(counts) == vals.size - 1


def test_numpy_arrays_are_accepted():
    assert bin_numeric(np.array([1, 11, 21], dtype=np.int32), EDGES) == ((0, 1, 1, 1), 0)
    assert bin_numeric(np.array([-1.0, 5.0]), np.array(EDGES)) == ((1, 1, 0, 0), 0)


@pytest.mark.parametrize(
    "values",
    [
        ["1.5"],
        [True, 2],
        [None],
        "123",
        np.array(["a"]),
        np.array([True]),
        np.zeros((2, 2)),
        [10**400],
        42,
    ],
)
def test_bad_numeric_values_rejected(values):
    with pytest.raises(InvalidInputError):
        bin_numeric(values, EDGES)


@pytest.mark.parametrize("edges", [[1.0], [0, 0], [2, 1], [0, float("inf")], [0, float("nan")]])
def test_bad_edges_rejected(edges):
    with pytest.raises(InvalidInputError):
        bin_numeric([1.0], edges)


def test_window_size_cap():
    with pytest.raises(InputLimitError):
        bin_numeric([1.0] * 11, EDGES, max_values=10)
    assert bin_numeric([1.0] * 10, EDGES, max_values=10)[0][1] == 10


def test_count_categories_sorted_by_code_point():
    out = count_categories(["b", "a", "B", "é", "a", "Z"])
    assert list(out) == ["B", "Z", "a", "b", "é"]
    assert out == {"B": 1, "Z": 1, "a": 2, "b": 1, "é": 1}


def test_booleans_are_canonical_categories():
    assert count_categories([True, False, True]) == {"false": 1, "true": 2}
    assert count_categories(np.array([True, True])) == {"true": 2}


def test_mixed_bool_and_string_rejected():
    with pytest.raises(InvalidInputError):
        count_categories([True, "true"])


@pytest.mark.parametrize("values", [[1], [1.5], [None], "abc", np.array([1, 2])])
def test_bad_categorical_values_rejected(values):
    with pytest.raises(InvalidInputError):
        count_categories(values)


def test_category_caps():
    with pytest.raises(InputLimitError):
        count_categories(["a", "b", "c"], max_categories=2)
    with pytest.raises(InputLimitError):
        count_categories(["a"] * 3, max_values=2)
    assert count_categories([]) == {}
