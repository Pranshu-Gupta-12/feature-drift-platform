"""Test helpers: archive rows and Parquet files shaped like the archival
worker's output (workers/archival-worker/parquet_writer.go)."""

from __future__ import annotations

import os
import random

import pyarrow as pa
import pyarrow.parquet as pq

TENANT = "11111111-1111-4111-8111-111111111111"
OTHER_TENANT = "22222222-2222-4222-8222-222222222222"
VERSION = "33333333-3333-4333-8333-333333333333"
OTHER_VERSION = "44444444-4444-4444-8444-444444444444"
BUCKET = "fddp-raw-predictions"

NAMED_VALUE = pa.struct([
    ("name", pa.string()),
    ("kind", pa.string()),
    ("numeric", pa.float64()),
    ("categorical", pa.string()),
    ("boolean", pa.bool_()),
    ("embedding", pa.list_(pa.float64())),
])
SCHEMA = pa.schema([
    ("event_id", pa.string()),
    ("tenant_id", pa.string()),
    ("trace_id", pa.string()),
    ("model_id", pa.string()),
    ("model_version_id", pa.string()),
    ("features", pa.list_(NAMED_VALUE)),
    ("kafka_topic", pa.string()),
    ("kafka_partition", pa.int32()),
    ("kafka_offset", pa.int64()),
])


def fv(name, value):
    """One namedValue element for a Python value (kind inferred)."""
    base = {"name": name, "numeric": None, "categorical": None, "boolean": None, "embedding": []}
    if isinstance(value, bool):
        return {**base, "kind": "boolean", "boolean": value}
    if isinstance(value, (int, float)):
        return {**base, "kind": "numeric", "numeric": float(value)}
    if isinstance(value, str):
        return {**base, "kind": "categorical", "categorical": value}
    if isinstance(value, list):
        return {**base, "kind": "embedding", "embedding": [float(x) for x in value]}
    raise TypeError(value)


def row(offset, features, tenant=TENANT, version=VERSION, partition=0):
    return {
        "event_id": f"e-{partition}-{offset}",
        "tenant_id": tenant,
        "trace_id": "t",
        "model_id": "m",
        "model_version_id": version,
        "features": [fv(k, v) for k, v in sorted(features.items())],
        "kafka_topic": "predictions.raw",
        "kafka_partition": partition,
        "kafka_offset": offset,
    }


def sample_rows(n, seed=7):
    rnd = random.Random(seed)
    return [
        row(i, {
            "age": rnd.gauss(40, 12),
            "income": rnd.lognormvariate(10, 1),
            "country": rnd.choice(["de", "fr", "in", "us"]),
            "active": rnd.random() < 0.3,
            "embedding": [rnd.random(), rnd.random()],
        })
        for i in range(n)
    ]


FEATURE_SCHEMA = {
    "age": "number",
    "income": "number",
    "country": "string",
    "active": "boolean",
    "embedding": "number-array",
}


def write_archive(root, key, rows):
    """Write rows as one Parquet file at <root>/<BUCKET>/<key>."""
    path = os.path.join(root, BUCKET, *key.split("/"))
    os.makedirs(os.path.dirname(path), exist_ok=True)
    pq.write_table(pa.Table.from_pylist(rows, schema=SCHEMA), path, compression="snappy")
    return path
