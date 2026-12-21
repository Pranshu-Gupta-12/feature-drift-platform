"""Statistics: format, decile bins, determinism and the one-million-row cap."""

import json
import math
import random

import numpy as np
import pytest
from drift_engine import BaselineStats
from drift_engine import compute as engine_compute
from helpers import FEATURE_SCHEMA, OTHER_TENANT, OTHER_VERSION, TENANT, VERSION, row, sample_rows

from baseline_stats_worker.stats import (
    MAX_ROWS,
    SKIP_NO_FINITE,
    SKIP_NO_VALUES,
    SKIP_TOO_MANY_CATEGORIES,
    StatsError,
    compute,
    decile_edges,
)


def run(rows, schema=None, max_rows=MAX_ROWS):
    return compute(schema or FEATURE_SCHEMA, rows, TENANT, VERSION, max_rows)


def features(result):
    return json.loads(result.stats_json)["features"]


# ---- format ----

def test_output_is_drift_engine_format_version_1():
    r = run(sample_rows(500))
    doc = json.loads(r.stats_json)
    assert doc["format_version"] == 1
    assert sorted(doc["features"]) == ["active", "age", "country", "income"]
    BaselineStats.from_dict(doc)  # the stream worker's bridge parses it this way
    assert doc["features"]["age"]["feature_type"] == "numeric"
    assert doc["features"]["country"]["feature_type"] == "categorical"
    assert set(doc["features"]["active"]["counts"]) <= {"true", "false"}


def test_output_is_usable_by_the_drift_engine():
    stats = BaselineStats.from_dict(json.loads(run(sample_rows(2000)).stats_json))
    window = {"age": [30.0, 41.0, 55.0], "country": ["de", "us"], "active": [True, False]}
    report = engine_compute(window, stats)
    assert {f.name for f in report.features} == {"active", "age", "country", "income"}


def test_number_array_is_skipped_with_a_reason():
    r = run(sample_rows(50))
    assert r.skipped == {"embedding": "unsupported type: number-array"}
    assert "embedding" not in features(r)


def test_canonical_json_text():
    r = run(sample_rows(100))
    doc = json.loads(r.stats_json)
    assert r.stats_json == json.dumps(doc, sort_keys=True, separators=(",", ":"), allow_nan=False,
                                      ensure_ascii=False)


# ---- decile bins ----

def test_deciles_of_1_to_1000_give_ten_equal_bins():
    rows = [row(i, {"x": float(i + 1)}) for i in range(1000)]
    f = features(run(rows, {"x": "number"}))["x"]
    assert len(f["bin_edges"]) == 11
    assert f["bin_edges"][0] == 1.0
    assert f["bin_edges"][-1] == math.nextafter(1000.0, math.inf)
    assert f["counts"] == [0] + [100] * 10 + [0]


def test_every_finite_value_lands_in_an_internal_bin():
    r = run(sample_rows(3000))
    for name in ("age", "income"):
        f = features(r)[name]
        assert f["counts"][0] == 0 and f["counts"][-1] == 0
        assert sum(f["counts"]) == 3000


def test_skewed_data_merges_equal_deciles():
    rows = [row(i, {"x": 0.0 if i < 900 else float(i)}) for i in range(1000)]
    f = features(run(rows, {"x": "number"}))["x"]
    edges = f["bin_edges"]
    assert edges == sorted(set(edges))  # strictly increasing
    assert len(edges) < 11
    assert sum(f["counts"]) == 1000


def test_constant_feature():
    f = features(run([row(i, {"x": 5.0}) for i in range(10)], {"x": "number"}))["x"]
    assert f["bin_edges"] == [5.0, math.nextafter(5.0, math.inf)]
    assert f["counts"] == [0, 10, 0]


def test_nan_is_excluded_and_infinities_go_to_the_outer_bins():
    rows = [row(i, {"x": float(i)}) for i in range(10)]
    rows += [row(10, {"x": math.nan}), row(11, {"x": math.inf}), row(12, {"x": -math.inf})]
    f = features(run(rows, {"x": "number"}))["x"]
    assert f["counts"][0] == 1 and f["counts"][-1] == 1
    assert sum(f["counts"]) == 12
    assert all(math.isfinite(e) for e in f["bin_edges"])


def test_only_non_finite_values_skip_the_feature():
    rows = [row(0, {"x": math.inf, "c": "a"}), row(1, {"x": math.nan, "c": "b"})]
    r = run(rows, {"x": "number", "c": "string"})
    assert r.skipped == {"x": SKIP_NO_FINITE}


def test_decile_edges_rejects_empty():
    with pytest.raises(ValueError):
        decile_edges(np.empty(0))


def test_largest_float_still_gives_valid_edges():
    big = float(np.finfo(np.float64).max)
    edges = decile_edges(np.array([big, big]))
    assert len(edges) == 2 and edges[0] < edges[1] and all(math.isfinite(e) for e in edges)


# ---- categorical / boolean ----

def test_categorical_and_boolean_counts():
    rows = [row(0, {"c": "b", "flag": True}), row(1, {"c": "a", "flag": True}),
            row(2, {"c": "b", "flag": False})]
    f = features(run(rows, {"c": "string", "flag": "boolean"}))
    assert f["c"] == {"feature_type": "categorical", "counts": {"a": 1, "b": 2}}
    assert f["flag"] == {"feature_type": "categorical", "counts": {"false": 1, "true": 2}}


def test_too_many_categories_skips_the_feature():
    rows = [row(i, {"c": f"v{i}", "x": 1.0}) for i in range(10_001)]
    r = run(rows, {"c": "string", "x": "number"})
    assert r.skipped == {"c": SKIP_TOO_MANY_CATEGORIES}


def test_value_of_the_wrong_kind_is_ignored():
    rows = [row(0, {"x": "oops"}), row(1, {"x": 2.0})]
    f = features(run(rows, {"x": "number"}))["x"]
    assert sum(f["counts"]) == 1


def test_feature_without_values_is_skipped():
    r = run([row(0, {"x": 1.0})], {"x": "number", "y": "string"})
    assert r.skipped == {"y": SKIP_NO_VALUES}


# ---- scope, duplicates, failures ----

def test_rows_of_another_tenant_or_version_are_never_used():
    rows = [row(0, {"x": 1.0}), row(1, {"x": 1e9}, tenant=OTHER_TENANT),
            row(2, {"x": -1e9}, version=OTHER_VERSION)]
    r = run(rows, {"x": "number"})
    assert r.rows_used == 1 and r.rows_of_other_scope == 2
    assert features(r)["x"]["bin_edges"][0] == 1.0


def test_tenant_and_version_match_case_insensitively():
    r = compute({"x": "number"}, [row(0, {"x": 1.0})], TENANT.upper(), VERSION.upper())
    assert r.rows_used == 1


def test_duplicates_keep_the_first_copy():
    rows = [row(0, {"x": 1.0}), row(0, {"x": 99.0}), row(1, {"x": 2.0})]
    r = run(rows, {"x": "number"})
    assert r.rows_used == 2 and r.duplicates == 1
    assert features(r)["x"]["bin_edges"][-1] == math.nextafter(2.0, math.inf)


def test_no_rows_of_this_version_fails():
    with pytest.raises(StatsError, match="no archived rows"):
        run([row(0, {"x": 1.0}, version=OTHER_VERSION)], {"x": "number"})


def test_no_usable_feature_fails():
    with pytest.raises(StatsError, match="no feature has usable values"):
        run([row(0, {"e": [1.0]})], {"e": "number-array"})


@pytest.mark.parametrize("schema", [{}, [], {"x": "decimal"}, {"": "number"}, None])
def test_invalid_feature_schema_fails(schema):
    with pytest.raises(StatsError):
        compute(schema, [row(0, {"x": 1.0})], TENANT, VERSION)


# ---- determinism ----

GOLDEN_ROWS = [row(i, {"x": float(v), "c": c}) for i, (v, c) in
               enumerate([(3, "b"), (1, "a"), (2, "b"), (10, "a"), (7, "c")])]
GOLDEN = ('{"features":{"c":{"counts":{"a":2,"b":2,"c":1},"feature_type":"categorical"},'
          '"x":{"bin_edges":[1.0,1.4,1.8,2.2,2.6,3.0,4.600000000000001,6.200000000000001,'
          '7.6000000000000005,8.8,10.000000000000002],'
          '"counts":[0,1,0,1,0,0,1,0,1,0,1,0],"feature_type":"numeric"}},"format_version":1}')


def test_golden_output():
    assert run(GOLDEN_ROWS, {"x": "number", "c": "string"}).stats_json == GOLDEN


def test_same_input_gives_byte_identical_output():
    rows = sample_rows(5000)
    assert len({run(rows).stats_json for _ in range(3)}) == 1


def test_row_order_does_not_change_statistics_below_the_cap():
    rows = sample_rows(4000)
    shuffled = rows[:]
    random.Random(1).shuffle(shuffled)
    assert run(rows).stats_json == run(shuffled).stats_json


# ---- the one-million-row cap ----

def test_default_cap_is_one_million():
    assert MAX_ROWS == 1_000_000


@pytest.mark.parametrize("bad", [0, 1_000_001])
def test_cap_outside_range_is_rejected(bad):
    with pytest.raises(ValueError):
        run(sample_rows(5), max_rows=bad)


def test_cap_takes_exactly_the_first_rows_in_order():
    rows = [row(i, {"x": float(i)}) for i in range(10)]
    r = run(rows, {"x": "number"}, max_rows=4)
    assert r.rows_used == 4
    f = features(r)["x"]
    assert f["bin_edges"][-1] == math.nextafter(3.0, math.inf)
    # Same first four rows, different tail: identical statistics.
    tail = [row(i, {"x": -float(i)}) for i in range(10, 20)]
    assert run(rows[:4] + tail, {"x": "number"}, max_rows=4).stats_json == r.stats_json


def test_duplicates_do_not_count_toward_the_cap():
    rows = [row(0, {"x": 1.0}), row(0, {"x": 1.0}), row(1, {"x": 2.0}), row(2, {"x": 3.0})]
    r = run(rows, {"x": "number"}, max_rows=2)
    assert r.rows_used == 2 and r.duplicates == 1
    assert features(r)["x"]["bin_edges"][-1] == math.nextafter(2.0, math.inf)


def test_one_million_and_one_rows_use_exactly_one_million():
    def rows():
        for i in range(MAX_ROWS):
            yield {"tenant_id": TENANT, "model_version_id": VERSION, "kafka_partition": 0, "kafka_offset": i,
                   "features": [{"name": "x", "kind": "numeric", "numeric": float(i % 1000)}]}
        # Row 1,000,001 is an outlier: if it were read, the top edge would move.
        yield {"tenant_id": TENANT, "model_version_id": VERSION, "kafka_partition": 0,
               "kafka_offset": MAX_ROWS, "features": [{"name": "x", "kind": "numeric", "numeric": 1e12}]}

    first = compute({"x": "number"}, rows(), TENANT, VERSION)
    assert first.rows_used == MAX_ROWS
    f = features(first)["x"]
    assert sum(f["counts"]) == MAX_ROWS
    assert f["bin_edges"][-1] == math.nextafter(999.0, math.inf)
    assert compute({"x": "number"}, rows(), TENANT, VERSION).stats_json == first.stats_json
