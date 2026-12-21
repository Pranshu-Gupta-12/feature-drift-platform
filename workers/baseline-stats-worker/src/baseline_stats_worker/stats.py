"""Pure, deterministic baseline statistics.

Turns archived prediction rows into the drift engine's baseline format
version 1 (``drift_engine.BaselineStats``), the exact JSON the stream worker
reads from ``baselines.computed_stats``.

Determinism contract (tested):

* Rows are consumed in the order given (the caller lists archive files in
  key order and reads each file in row order). Duplicates by
  ``(kafka_partition, kafka_offset)`` are dropped, keeping the first.
* At most ``max_rows`` distinct rows of the baseline's tenant and model
  version are used: exactly the first ``max_rows`` in that order.
* Numeric bin edges are deciles of the finite baseline values
  (``numpy.quantile``, linear method), which depend only on the multiset of
  values, never on their order. Equal deciles are merged. The last edge is
  the next float above the maximum, so every finite baseline value falls in
  an internal bin.
* The JSON text is canonical: keys sorted, no whitespace, shortest
  round-trip floats.
"""

from __future__ import annotations

import json
import math
from array import array
from collections import Counter
from collections.abc import Iterable, Mapping
from dataclasses import dataclass, field
from typing import Any

import numpy as np
from drift_engine import BaselineStats, CategoricalBaseline, NumericBaseline, bin_numeric

#: Decision Q8 (2026-12-09): ten equal-frequency bins.
NUMERIC_BINS = 10
#: Decision Q16: at most one million rows per baseline.
MAX_ROWS = 1_000_000
#: Same limit as the drift engine's DetectorConfig.max_categories: a baseline
#: with more categories would make every window fail in the engine.
MAX_CATEGORIES = 10_000

SCHEMA_TYPES = {"number": "numeric", "string": "categorical", "boolean": "boolean"}
UNSUPPORTED_TYPES = {"number-array": "unsupported type: number-array"}

SKIP_NO_VALUES = "no values in baseline data"
SKIP_NO_FINITE = "no finite numeric values in baseline data"
SKIP_TOO_MANY_CATEGORIES = f"more than {MAX_CATEGORIES} categories"


class StatsError(Exception):
    """Statistics cannot be computed for this baseline (permanent)."""


@dataclass
class _Feature:
    kind: str  # numeric | categorical | boolean
    numbers: array = field(default_factory=lambda: array("d"))
    counts: Counter = field(default_factory=Counter)
    mismatched: int = 0


@dataclass(frozen=True)
class Result:
    stats_json: str
    skipped: dict[str, str]
    rows_used: int
    duplicates: int
    rows_of_other_scope: int


def parse_feature_schema(schema: Any) -> dict[str, str]:
    """Validate a model version's feature_schema ({name: type})."""
    if not isinstance(schema, Mapping) or not schema:
        raise StatsError("model version feature_schema is not a non-empty object")
    out: dict[str, str] = {}
    for name, typ in schema.items():
        if not isinstance(name, str) or not name:
            raise StatsError("model version feature_schema has an empty feature name")
        if typ not in SCHEMA_TYPES and typ not in UNSUPPORTED_TYPES:
            raise StatsError("model version feature_schema has an unknown feature type")
        out[name] = typ
    return out


def decile_edges(finite: np.ndarray, bins: int = NUMERIC_BINS) -> tuple[float, ...]:
    """Bin edges for finite values: merged deciles plus an edge above the max."""
    if finite.size == 0:
        raise ValueError("no finite values")
    lower = np.quantile(finite, np.linspace(0.0, 1.0, bins + 1)[:-1], method="linear")
    edges = sorted({float(q) for q in lower})
    with np.errstate(over="ignore"):  # the largest float has no finite successor
        top = float(np.nextafter(finite.max(), np.inf))
    if math.isfinite(top):
        edges.append(top)
    if len(edges) < 2:
        # Only possible when every value is the largest finite float.
        edges.insert(0, float(np.nextafter(edges[0], -np.inf)))
    return tuple(edges)


def _numeric_baseline(numbers: array) -> NumericBaseline | None:
    values = np.frombuffer(numbers, dtype=np.float64) if len(numbers) else np.empty(0)
    finite = values[np.isfinite(values)]
    if finite.size == 0:
        return None
    edges = decile_edges(finite)
    counts, _nan = bin_numeric(values, edges)
    if sum(counts) == 0:
        return None
    return NumericBaseline(bin_edges=edges, counts=counts)


def compute(
    feature_schema: Any,
    rows: Iterable[Mapping[str, Any]],
    tenant_id: str,
    model_version_id: str,
    max_rows: int = MAX_ROWS,
) -> Result:
    """Build the baseline statistics from archive rows.

    Each row is a mapping with ``tenant_id``, ``model_version_id``,
    ``kafka_partition``, ``kafka_offset`` and ``features`` (a list of
    ``{name, kind, numeric, categorical, boolean}`` as the archival worker
    writes them). Rows of another tenant or model version are ignored and
    counted. Raises :class:`StatsError` when no feature has usable values.
    """
    if not 1 <= max_rows <= MAX_ROWS:
        raise ValueError(f"max_rows must be in [1, {MAX_ROWS}]")
    schema = parse_feature_schema(feature_schema)
    tenant = tenant_id.lower()
    version = model_version_id.lower()

    skipped: dict[str, str] = {}
    feats: dict[str, _Feature] = {}
    for name, typ in schema.items():
        if typ in UNSUPPORTED_TYPES:
            skipped[name] = UNSUPPORTED_TYPES[typ]
        else:
            feats[name] = _Feature(kind=SCHEMA_TYPES[typ])

    seen: set[tuple[int, int]] = set()
    used = duplicates = other = 0
    for row in rows:
        if used >= max_rows:
            break
        if (str(row.get("tenant_id", "")).lower() != tenant
                or str(row.get("model_version_id", "")).lower() != version):
            other += 1
            continue
        key = (int(row["kafka_partition"]), int(row["kafka_offset"]))
        if key in seen:
            duplicates += 1
            continue
        seen.add(key)
        used += 1
        for fv in row.get("features") or ():
            f = feats.get(fv.get("name"))
            if f is None:
                continue
            kind = fv.get("kind")
            if f.kind == "numeric" and kind == "numeric" and fv.get("numeric") is not None:
                f.numbers.append(float(fv["numeric"]))
            elif f.kind == "categorical" and kind == "categorical" and fv.get("categorical") is not None:
                f.counts[fv["categorical"]] += 1
            elif f.kind == "boolean" and kind == "boolean" and fv.get("boolean") is not None:
                f.counts["true" if fv["boolean"] else "false"] += 1
            else:
                f.mismatched += 1

    if used == 0:
        raise StatsError("no archived rows of this model version under reference_pointer")

    baselines: dict[str, NumericBaseline | CategoricalBaseline] = {}
    for name in sorted(feats):
        f = feats[name]
        if f.kind == "numeric":
            if not len(f.numbers):
                skipped[name] = SKIP_NO_VALUES
                continue
            b = _numeric_baseline(f.numbers)
            if b is None:
                skipped[name] = SKIP_NO_FINITE
                continue
            baselines[name] = b
        else:
            if not f.counts:
                skipped[name] = SKIP_NO_VALUES
                continue
            if len(f.counts) > MAX_CATEGORIES:
                skipped[name] = SKIP_TOO_MANY_CATEGORIES
                continue
            baselines[name] = CategoricalBaseline(counts=dict(f.counts))

    if not baselines:
        raise StatsError("no feature has usable values under reference_pointer")

    stats = BaselineStats(features=baselines)
    text = canonical_json(stats.to_dict())
    # Round-trip through the engine's own parser: what we store is exactly
    # what the stream worker's bridge accepts.
    BaselineStats.from_dict(json.loads(text))
    return Result(
        stats_json=text,
        skipped=dict(sorted(skipped.items())),
        rows_used=used,
        duplicates=duplicates,
        rows_of_other_scope=other,
    )


def canonical_json(obj: Any) -> str:
    return json.dumps(obj, sort_keys=True, separators=(",", ":"), allow_nan=False, ensure_ascii=False)
