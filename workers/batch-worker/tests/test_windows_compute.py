from __future__ import annotations

import pytest
from helpers import DAY0, V2, V, baseline, row

from batch_worker.compute import InvalidData, compute_window, load_baseline
from batch_worker.windows import FeatureBuffer, group, map_feature, window_start


def test_window_start_floors_like_the_stream_worker():
    assert window_start((DAY0 + 299) * 10**9, 300) == DAY0
    assert window_start((DAY0 + 300) * 10**9, 300) == DAY0 + 300
    assert window_start(-1, 300) == -300  # before 1970: floor, not truncation
    assert window_start((DAY0 + 3599) * 10**9 + 999_999_999, 3600) == DAY0
    assert window_start((DAY0 + 86399) * 10**9, 86400) == DAY0


def test_map_feature_kinds_and_unsupported():
    assert map_feature({"kind": "numeric", "numeric": 2}) == ("numeric", 2.0)
    assert map_feature({"kind": "categorical", "categorical": "x"}) == ("categorical", "x")
    assert map_feature({"kind": "boolean", "boolean": False}) == ("boolean", False)
    assert map_feature({"kind": "embedding", "embedding": [1.0]}) is None
    assert map_feature({"kind": "unset"}) is None
    assert map_feature({"kind": "numeric", "numeric": None}) is None


def test_mixed_kinds_exclude_the_feature_from_that_window():
    fb = FeatureBuffer()
    fb.add("numeric", 1.0)
    fb.add("categorical", "a")
    fb.add("numeric", 2.0)
    assert fb.mixed and fb.values == []


def test_group_dedups_filters_version_and_buckets_every_resolution():
    rows = [
        row(1, DAY0 + 10), row(1, DAY0 + 10),            # the same (partition, offset) twice
        row(2, DAY0 + 310), row(3, DAY0 + 3700),
        row(4, DAY0 + 20, version=V2),                   # another model version
        row(5, DAY0 + 30, extra=[{"name": "emb", "kind": "embedding", "embedding": [0.1]}]),
    ]
    g = group(rows, V.upper())
    assert (g.events, g.duplicates, g.other_versions) == (4, 1, 1)
    assert sorted(g.windows["5m"]) == [DAY0, DAY0 + 300, DAY0 + 3600]
    assert sorted(g.windows["1h"]) == [DAY0, DAY0 + 3600]
    assert list(g.windows["1d"]) == [DAY0]
    assert len(g.windows["5m"][DAY0]["x"].values) == 2
    assert "emb" not in g.windows["1d"][DAY0]
    assert len(g.windows["1d"][DAY0]["x"].values) == 4


def test_compute_window_matches_the_bridge_rules():
    b = load_baseline(baseline())
    g = group([row(i, DAY0 + i, x=0.1 * i, c="abc"[i % 3], flag=i % 2 == 0,
                   extra=[{"name": "unknown", "kind": "numeric", "numeric": 1.0, "categorical": None,
                           "boolean": None}]) for i in range(40)], V)
    rows = compute_window(b, g.windows["5m"][DAY0])
    names = {(r.feature_name, r.metric_type) for r in rows}
    assert ("x", "psi") in names and ("c", "chi_squared") in names and ("flag", "js_divergence") in names
    assert all(r.feature_name != "unknown" for r in rows)           # no_baseline_feature
    assert all(r.sample_count == 40 for r in rows)
    # Same values as calling the frozen engine directly (the stream's bridge path).
    from drift_engine import BaselineStats, DetectorConfig, compute

    data = {"c": list(g.windows["5m"][DAY0]["c"].values), "flag": list(g.windows["5m"][DAY0]["flag"].values),
            "x": list(g.windows["5m"][DAY0]["x"].values)}
    report = compute(data, BaselineStats.from_dict(baseline()), DetectorConfig())
    direct = {(f.name, d.metric_type): d.value for f in report.features for d in f.detector_results
              if d.status == "ok" and d.value is not None}
    assert {(r.feature_name, r.metric_type): r.value for r in rows} == {
        k: v for k, v in direct.items() if k[1] in {"psi", "ks", "chi_squared", "js_divergence"}}


def test_type_mismatch_and_mixed_features_are_skipped():
    b = load_baseline(baseline())
    bufs = {"x": FeatureBuffer(), "c": FeatureBuffer()}
    for _i in range(30):
        bufs["x"].add("categorical", "v")      # baseline x is numeric: type_mismatch
        bufs["c"].add("categorical", "a")
    bufs["c"].add("numeric", 1.0)              # mixed: excluded
    assert compute_window(b, bufs) == []


def test_malformed_baseline_is_invalid_data():
    with pytest.raises(InvalidData):
        load_baseline({"format_version": 1, "features": {"x": {"feature_type": "numeric", "bin_edges": [1.0],
                                                               "counts": [1, 1]}}})
