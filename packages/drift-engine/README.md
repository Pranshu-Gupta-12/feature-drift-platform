# packages/drift-engine

**Status:** Implemented (Task 15, the first Phase 2 component per EDD
§33) — the pure drift-computation library. Not a service.

**Purpose (EDD §18, §20, §26):** one shared, deterministic implementation
of the drift detectors, called identically by the future stream worker
(5-minute windows) and batch/backfill workers (daily windows), so the two
paths can never silently diverge.

```text
compute(window_data, baseline_stats, detector_config) -> DriftReport
```

**Language:** Python ≥ 3.12 (EDD §26, ADR-0001). Distribution
`fddp-drift-engine`, import `drift_engine`. Runtime dependencies: NumPy
(≥ 1.26) and SciPy (≥ 1.11.2, the first SciPy with Python 3.12 wheels). Test
dependency: pytest (`pip install ".[test]"`).

## Architecture

The library is pure and stateless: no HTTP/RPC, database, Kafka, Redis or
object-storage client; no authentication, tenants or persistence; no
network calls, clock, randomness, logging or global mutable state; and no
dependency on `apps/*` (EDD §25).

```text
src/drift_engine/
  models.py     baseline statistics format, DetectorConfig, result types
  binning.py    raw window values -> counts (against the baseline's edges)
  detectors.py  psi, ks_binned, chi_squared_homogeneity, js_divergence + registry
  engine.py     compute()
  errors.py     typed errors
```

## Supported detectors and feature types

| `metric_type` | Feature type | Value | `p_value` | `approximate` |
|---|---|---|---|---|
| `psi` | numeric | Population Stability Index | `None` | `false` |
| `ks` | numeric | binned two-sample KS statistic D | `None` | `true` |
| `chi_squared` | categorical | Pearson χ² statistic (2×k homogeneity) | yes | `false` |
| `js_divergence` | categorical | Jensen-Shannon divergence, base 2 | `None` | `false` |

Results are always emitted in this canonical order. The names are the
`metric_type` strings stored in `drift_metrics` (EDD §15.3), so they are
stable.

* **Numeric** features: real numbers (int/float or a 1-D NumPy numeric
  array).
* **Categorical** features: strings. **Booleans are categorical** with the
  canonical labels `"true"` / `"false"`; one feature must not mix booleans
  and strings.
* **Embeddings** and other types raise `UnsupportedFeatureTypeError`.
* Prediction outputs are just named distributions: pass them like any
  feature.

## Baseline statistics format (version 1)

The library defines and validates this JSON-serializable format
(`BaselineStats.to_dict()` / `BaselineStats.from_dict()`, strict and
round-trip exact). It does **not** persist it anywhere.

```json
{
  "format_version": 1,
  "features": {
    "age":     {"feature_type": "numeric", "bin_edges": [0, 18, 65], "counts": [1, 40, 52, 7]},
    "country": {"feature_type": "categorical", "counts": {"IN": 60, "US": 40}}
  }
}
```

**Numeric:** `bin_edges` `e0 < e1 < … < eb` are finite and strictly
increasing (at least 2 edges, so `b ≥ 1` internal bins). `counts` has `b + 2`
entries:

```text
(-inf, e0)   [e0, e1)  …  [e(b-1), eb)   [eb, +inf)
 underflow        internal bins            overflow
```

**Categorical:** at least one category; string keys.

**Both:** counts are non-negative integers (not booleans or floats), at
most 2**53 (exact in float64); total ≥ 1. Unknown keys, wrong types,
`format_version` other than the integer `1`, and duplicate or empty
names are rejected with `InvalidBaselineError`. Serialization is
canonical: features and categories sorted by Unicode code point.

**The engine never chooses bin edges** — numeric windows are always counted
against the baseline's own edges. Choosing edges belongs to whatever
produces baselines (a future baseline-recompute job, EDD §19).

## Numerical semantics

* **Binning:** a value equal to an edge falls in the bin starting at that
  edge. `-inf` → underflow, `+inf` → overflow, **NaN is excluded and counted
  in `invalid_count`**. Vectorized with NumPy (`searchsorted` + `bincount`),
  float64.
* **PSI** = Σ (p − q)·ln(p / q), p = baseline proportions, q = window
  proportions, natural log. Zero proportions are floored at
  `psi_epsilon` (default `1e-4`) and each distribution is then
  renormalized to sum to 1. Always finite and ≥ 0; identical distributions
  give 0. *The floor matters even when internal bins are full: empty
  underflow/overflow bins are floored on both sides.*
* **KS (approximate):** D = max |F_baseline − F_window| over the bin
  boundaries, from cumulative histogram counts. With histograms only, the
  CDFs are known at the edges, not between them: D equals the exact KS
  statistic when all values lie on bin edges and is otherwise a lower bound
  on it. Hence `approximate = true` and **no p-value** (an exact KS p-value
  cannot be derived from binned data).
* **Chi-squared:** Pearson test of homogeneity on the 2×k table (baseline
  row, window row) over the union of categories; a category missing on one
  side counts 0 there; categories that are zero on both sides are dropped;
  no continuity correction. If fewer than 2 categories remain the result is
  statistic 0, p-value 1. Computed with SciPy (`chi2_contingency`).
* **Jensen-Shannon:** the *divergence* ½KL(P‖M) + ½KL(Q‖M), M = (P+Q)/2,
  log base 2, in [0, 1] (identical → 0, disjoint → 1). Not SciPy's
  `jensenshannon`, which returns the *distance* (its square root).
* **No thresholds:** the engine measures only. There is no drift/no-drift
  decision and no PSI cut-off — thresholds belong to the Alert Engine
  (EDD §21).
* Detector results are never NaN or ±Inf.

## Public API

```python
from drift_engine import (
    compute,  # main entry point
    psi,
    ks_binned,
    chi_squared_homogeneity,
    js_divergence,
    bin_numeric,
    count_categories,  # lower-level pure functions
    BaselineStats,
    NumericBaseline,
    CategoricalBaseline,
    baseline_from_dict,
    DetectorConfig,
    DriftReport,
    FeatureResult,
    DetectorResult,
)
```

* `compute(window_data, baseline_stats, detector_config=None)` —
  `window_data` is `{name: sequence}`; `baseline_stats` is a
  `BaselineStats` or `{name: NumericBaseline | CategoricalBaseline}`.
* `DriftReport.features` — one `FeatureResult` per baseline feature, sorted
  by name: `name`, `feature_type`, `window_count` (usable values; maps to
  `drift_metrics.sample_count`), `baseline_count`, `invalid_count`,
  `detector_results`.
* `DetectorResult` — `metric_type`, `value`, `p_value`, `status`
  (`ok` | `insufficient_data`), `approximate`.
* Every model is a frozen dataclass with a deterministic `to_dict()`.

`DetectorConfig` (all optional):

| Field | Default |
|---|---|
| `numeric_detectors` | `("psi", "ks")` |
| `categorical_detectors` | `("chi_squared", "js_divergence")` |
| `psi_epsilon` | `1e-4` (must be in (0, 1)) |
| `min_window_count` | `1` |
| `max_window_values` | `1_000_000` |
| `max_categories` | `10_000` (baseline, window, and their union) |
| `max_bins` | `1_024` internal bins |
| `max_features` | `1_000` |

The `max_*` values are **safety limits against pathological input, not
performance targets**. Detectors are looked up in a fixed internal
registry; there is no dynamic plugin loading.

## Missing data and errors

| Situation | Result |
|---|---|
| Baseline feature with no window data | `insufficient_data`, `value = None` |
| Window with fewer than `min_window_count` usable values (incl. empty or all-NaN) | `insufficient_data`, `value = None` — the rest of the report is still computed |
| Window feature with no baseline | `InvalidInputError` |
| Wrong value kind for the feature (e.g. strings for numeric, booleans mixed with strings) | `InvalidInputError` |
| Malformed baseline | `InvalidBaselineError` |
| Unknown detector name | `UnsupportedDetectorError` |
| Detector configured for the wrong feature type, duplicates, bad tunables | `InvalidConfigError` |
| Unsupported feature type (e.g. embedding) | `UnsupportedFeatureTypeError` |
| Safety cap exceeded | `InputLimitError` |

All errors subclass `DriftEngineError`. Messages name fields, features and
sizes but never include feature or category values.

## Determinism

Features are sorted by name, categories by Unicode code point, detectors
in canonical order; sums run over those fixed orders in float64. Results do
not depend on input order, dictionary order or the per-process string-hash
seed (tested with several `PYTHONHASHSEED` values). There is no randomness
and no time dependence. Results are bit-identical for the same input on
the same platform and library versions.

## Example

```python
from drift_engine import BaselineStats, DetectorConfig, compute

baseline = BaselineStats.from_dict(
    {
        "format_version": 1,
        "features": {
            "age": {"feature_type": "numeric", "bin_edges": [0, 10, 20], "counts": [0, 5, 5, 0]},
            "member": {"feature_type": "categorical", "counts": {"true": 5, "false": 5}},
        },
    }
)
report = compute({"age": [1, 2, 15, 15, 25], "member": [True, False, True]}, baseline)
for f in report.features:
    for d in f.detector_results:
        print(f.name, d.metric_type, d.value, d.p_value, d.status)
```

## Not this library's responsibility

Windowing, Kafka consumption, writing to the TSDB (stream worker); batch,
backfill and baseline recomputation (choosing edges, filling
`baselines.computed_stats`); persistence; thresholds, alerts and
notifications; the Query Service and dashboard; authentication, RBAC and
tenancy; cross-feature score aggregation; concept drift (accuracy/AUC,
change-point detection) and ground truth.

## Future extension points

New detectors (e.g. Wasserstein, KL, MMD/embeddings for the advanced
tier) are added as new entries in the fixed registry in `detectors.py`,
with their `metric_type` appended to the canonical order. Baseline-format
changes bump `format_version`.

## Tests

```bash
cd packages/drift-engine
pip install ".[test]"
ruff check .
pytest -v
```

Pure unit tests only (no database, Kafka, Redis, object storage or HTTP).
Expected values are calculated independently from closed-form formulas,
not from the SciPy functions under test.
