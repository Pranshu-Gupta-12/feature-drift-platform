import json
import os
import subprocess
import sys
import textwrap

import pytest

from drift_engine import CategoricalBaseline, NumericBaseline, compute

NUM = NumericBaseline(bin_edges=(0.0, 1.0, 2.0, 3.0), counts=(2, 7, 11, 5, 1))
CAT = CategoricalBaseline(counts={"zeta": 3, "alpha": 9, "Émile": 2, "beta": 0})
NUM_VALUES = [0.5, 2.5, 1.5, -1.0, 3.5, 1.0, 2.0, 0.0, 2.9, 1.1]
CAT_VALUES = ["beta", "alpha", "zeta", "gamma", "alpha", "Émile", "beta"]


def report_json(window, baselines):
    return json.dumps(compute(window, baselines).to_dict())


def test_input_permutation_does_not_change_results():
    a = report_json({"n": NUM_VALUES, "c": CAT_VALUES}, {"n": NUM, "c": CAT})
    b = report_json({"n": NUM_VALUES[::-1], "c": sorted(CAT_VALUES)}, {"n": NUM, "c": CAT})
    assert a == b


def test_dictionary_order_does_not_change_results():
    a = report_json({"n": NUM_VALUES, "c": CAT_VALUES}, {"n": NUM, "c": CAT})
    b = report_json({"c": CAT_VALUES, "n": NUM_VALUES}, {"c": CAT, "n": NUM})
    assert a == b


def test_category_order_does_not_change_baseline_or_results():
    reordered = CategoricalBaseline(counts={"beta": 0, "Émile": 2, "alpha": 9, "zeta": 3})
    assert reordered == CAT
    assert [c for c, _ in CAT.counts] == ["alpha", "beta", "zeta", "Émile"]  # code-point order
    assert report_json({"c": CAT_VALUES}, {"c": reordered}) == report_json(
        {"c": CAT_VALUES}, {"c": CAT}
    )


def test_feature_and_detector_ordering():
    r = compute({"zz": NUM_VALUES, "aa": CAT_VALUES, "mm": []}, {"zz": NUM, "aa": CAT, "mm": NUM})
    assert [f.name for f in r.features] == ["aa", "mm", "zz"]
    assert [d.metric_type for d in r.features[0].detector_results] == [
        "chi_squared",
        "js_divergence",
    ]
    assert [d.metric_type for d in r.features[2].detector_results] == ["psi", "ks"]


def test_repeated_calls_are_identical():
    outs = {report_json({"n": NUM_VALUES, "c": CAT_VALUES}, {"n": NUM, "c": CAT}) for _ in range(5)}
    assert len(outs) == 1


@pytest.mark.parametrize("seeds", [("0", "1", "12345")])
def test_stable_serialization_across_hash_seeds(seeds):
    """String hashing is randomized per process; output must not depend on it."""
    script = textwrap.dedent(
        """
        import json
        from drift_engine import CategoricalBaseline, NumericBaseline, compute
        cat = CategoricalBaseline(counts={c: i + 1 for i, c in enumerate("qwertyuiopasdfgh")})
        num = NumericBaseline(bin_edges=(0.0, 1.0, 2.0), counts=(1, 2, 3, 4))
        win = {"c": list("hgfdsapoiuytrewq") * 3 + ["new"], "n": [0.5, 1.5, 2.5, -1.0]}
        print(json.dumps(compute(win, {"c": cat, "n": num}).to_dict()))
        """
    )
    outputs = set()
    for seed in seeds:
        env = {**os.environ, "PYTHONHASHSEED": seed}
        res = subprocess.run(
            [sys.executable, "-c", script],
            env=env,
            capture_output=True,
            text=True,
            check=True,
            timeout=120,
        )
        outputs.add(res.stdout)
    assert len(outputs) == 1
