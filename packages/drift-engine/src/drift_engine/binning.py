"""Turning raw window values into counts.

* Numeric values are counted against **caller-supplied** bin edges (the
  baseline's). The engine never chooses bin edges.
* Categorical values are counted per category. Booleans are categorical
  with the canonical labels ``"true"`` and ``"false"``.

Both functions are pure and deterministic.
"""

from __future__ import annotations

from collections import Counter
from collections.abc import Iterable, Sequence
from typing import Any

import numpy as np

from .errors import InputLimitError, InvalidInputError
from .models import _is_real

BOOL_TRUE = "true"
BOOL_FALSE = "false"


def _check_container(values: Any, what: str) -> None:
    if isinstance(values, (str, bytes)) or not isinstance(values, (Sequence, np.ndarray)):
        raise InvalidInputError(f"{what} must be a list/sequence or a 1-D NumPy array")
    if isinstance(values, np.ndarray) and values.ndim != 1:
        raise InvalidInputError(f"{what} must be one-dimensional")


def _check_size(values: Any, max_values: int | None) -> None:
    if max_values is not None and len(values) > max_values:
        raise InputLimitError(f"window has {len(values)} values, above the limit of {max_values}")


def to_float_array(values: Any, max_values: int | None = None) -> np.ndarray:
    """Validate numeric window values and return them as float64.

    Accepts a sequence of real numbers (``bool`` is rejected — booleans are
    categorical) or a 1-D integer/float NumPy array. NaN and ±Inf are
    allowed here; :func:`bin_numeric` decides what happens to them.
    """
    _check_container(values, "numeric window values")
    _check_size(values, max_values)
    if isinstance(values, np.ndarray):
        if values.dtype.kind not in "iuf":
            raise InvalidInputError("numeric window values must be integers or floats")
        return values.astype(np.float64, copy=False)
    out = np.empty(len(values), dtype=np.float64)
    for i, v in enumerate(values):
        if not _is_real(v):
            raise InvalidInputError("numeric window values must be integers or floats")
        try:
            out[i] = float(v)
        except OverflowError:
            raise InvalidInputError("numeric window value is outside the float64 range") from None
    return out


def _validate_edges(bin_edges: Iterable[float]) -> np.ndarray:
    if isinstance(bin_edges, (str, bytes)):
        raise InvalidInputError("bin_edges must be numbers")
    try:
        edges = np.asarray(list(bin_edges), dtype=np.float64)
    except (TypeError, ValueError):
        raise InvalidInputError("bin_edges must be numbers") from None
    if edges.ndim != 1 or edges.size < 2:
        raise InvalidInputError("bin_edges must contain at least 2 edges")
    if not np.all(np.isfinite(edges)) or not np.all(np.diff(edges) > 0):
        raise InvalidInputError("bin_edges must be finite and strictly increasing")
    return edges


def bin_numeric(
    values: Any, bin_edges: Iterable[float], max_values: int | None = None
) -> tuple[tuple[int, ...], int]:
    """Count values into the ``len(bin_edges) + 1`` baseline bins.

    Bins are ``(-inf, e0)``, ``[e0, e1)``, …, ``[e(b-1), eb)``,
    ``[eb, +inf)``: a value equal to an edge falls in the bin that starts at
    that edge. ``-inf`` lands in the underflow bin and ``+inf`` in the
    overflow bin. NaN cannot be ordered, so it is excluded.

    Returns ``(counts, invalid_count)`` where ``invalid_count`` is the
    number of NaN values excluded.
    """
    edges = _validate_edges(bin_edges)
    arr = to_float_array(values, max_values)
    nan = np.isnan(arr)
    valid = arr[~nan]
    # side="right": index = number of edges <= v, i.e. 0 for v < e0 and
    # len(edges) for v >= eb — exactly the bin numbering above.
    idx = np.searchsorted(edges, valid, side="right")
    counts = np.bincount(idx, minlength=edges.size + 1)
    return tuple(int(c) for c in counts), int(nan.sum())


def _canonical_category(v: Any) -> tuple[str, bool]:
    """Return (category, is_bool) or raise for unsupported values."""
    if isinstance(v, (bool, np.bool_)):
        return (BOOL_TRUE if v else BOOL_FALSE), True
    if isinstance(v, str):
        return v, False
    raise InvalidInputError("categorical window values must be strings or booleans")


def count_categories(
    values: Any, max_values: int | None = None, max_categories: int | None = None
) -> dict[str, int]:
    """Count categorical window values.

    Values must be all strings or all booleans within one call (mixing the
    two would give one category two representations). Booleans become
    ``"true"`` / ``"false"``. The result is ordered by Unicode code point.
    """
    _check_container(values, "categorical window values")
    _check_size(values, max_values)
    seq = values.tolist() if isinstance(values, np.ndarray) else values
    counter: Counter[str] = Counter()
    kind: bool | None = None
    for v in seq:
        cat, is_bool = _canonical_category(v)
        if kind is None:
            kind = is_bool
        elif kind != is_bool:
            raise InvalidInputError(
                "categorical window values must not mix booleans and strings within one feature"
            )
        counter[cat] += 1
    if max_categories is not None and len(counter) > max_categories:
        raise InputLimitError(
            f"window has {len(counter)} distinct categories, above the limit of {max_categories}"
        )
    return {k: counter[k] for k in sorted(counter)}


__all__ = ["bin_numeric", "count_categories", "to_float_array", "BOOL_TRUE", "BOOL_FALSE"]
