"""Shared test helpers: baselines and archive rows like the real ones."""

from __future__ import annotations

from typing import Any

T = "11111111-1111-4111-8111-111111111111"
V = "22222222-2222-4222-8222-222222222222"
V2 = "33333333-3333-4333-8333-333333333333"
NS = 1_000_000_000
DAY0 = 1_765_756_800  # 2025-12-15T00:00:00Z


def baseline() -> dict[str, Any]:
    return {
        "format_version": 1,
        "features": {
            "x": {"feature_type": "numeric", "bin_edges": [-1.0, 0.0, 1.0], "counts": [5, 40, 40, 15]},
            "c": {"feature_type": "categorical", "counts": {"a": 50, "b": 30, "c": 20}},
            "flag": {"feature_type": "categorical", "counts": {"true": 30, "false": 70}},
        },
    }


def row(offset: int, t_sec: int, x: float | None = 0.5, c: str | None = "a", flag: bool | None = True,
        version: str = V, partition: int = 0, extra: list[dict[str, Any]] | None = None) -> dict[str, Any]:
    feats: list[dict[str, Any]] = []
    if x is not None:
        feats.append({"name": "x", "kind": "numeric", "numeric": x, "categorical": None, "boolean": None})
    if c is not None:
        feats.append({"name": "c", "kind": "categorical", "numeric": None, "categorical": c, "boolean": None})
    if flag is not None:
        feats.append({"name": "flag", "kind": "boolean", "numeric": None, "categorical": None, "boolean": flag})
    feats += extra or []
    return {"tenant_id": T, "model_version_id": version, "occurred_at_ns": t_sec * NS,
            "kafka_partition": partition, "kafka_offset": offset, "features": feats}
