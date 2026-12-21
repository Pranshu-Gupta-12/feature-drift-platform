"""Grouping archived events into windows, exactly as the stream worker does.

The stream worker (workers/stream-worker, event.go and window.go) maps every
feature value to a kind and buffers it per (model version, 5-min UTC window):

- numeric -> numeric (float), categorical -> categorical (str),
  boolean -> boolean (bool; the engine treats it as categorical);
- embeddings and unset values are unsupported and never buffered;
- a feature seen with more than one kind in a window is excluded from that
  window ("mixed_kinds");
- windows are aligned by flooring ``occurred_at`` (UTC) to the window
  length.

The archive keeps each value with its kind (archival worker, "Parquet
representation"), and each event once per (Kafka partition, offset); an
event archived twice is counted once, as the baseline-stats worker does.
Hourly and daily windows use the same rules over longer windows.
"""

from __future__ import annotations

from collections.abc import Iterable, Mapping
from dataclasses import dataclass, field
from typing import Any

RESOLUTIONS: dict[str, int] = {"5m": 300, "1h": 3600, "1d": 86400}
NANOS = 1_000_000_000


@dataclass
class FeatureBuffer:
    kind: str | None = None
    values: list[Any] = field(default_factory=list)
    mixed: bool = False

    def add(self, kind: str, value: Any) -> None:
        if self.mixed:
            return
        if self.kind is None:
            self.kind = kind
        elif self.kind != kind:
            self.mixed = True
            self.values.clear()
            return
        self.values.append(value)


def window_start(occurred_at_ns: int, seconds: int) -> int:
    """Window start (Unix seconds) of an event: floor division, so times
    before 1970 also floor correctly, as the stream worker's windowStartFor."""
    sec = occurred_at_ns // NANOS
    return sec - (sec % seconds)


def map_feature(fv: Mapping[str, Any]) -> tuple[str, Any] | None:
    """(kind, value) of one archived feature value, or None if unsupported."""
    kind = fv.get("kind")
    if kind == "numeric" and fv.get("numeric") is not None:
        return "numeric", float(fv["numeric"])
    if kind == "categorical" and fv.get("categorical") is not None:
        return "categorical", str(fv["categorical"])
    if kind == "boolean" and fv.get("boolean") is not None:
        return "boolean", bool(fv["boolean"])
    return None


@dataclass
class Grouped:
    windows: dict[str, dict[int, dict[str, FeatureBuffer]]]  # resolution -> start -> feature -> buffer
    events: int
    duplicates: int
    other_versions: int


def group(rows: Iterable[Mapping[str, Any]], model_version_id: str,
          resolutions: Iterable[str] = ("5m", "1h", "1d")) -> Grouped:
    """Buffers per resolution and window for one model version.

    Each row has ``model_version_id``, ``occurred_at_ns`` (int, UTC),
    ``kafka_partition``, ``kafka_offset`` and ``features`` (a list of
    ``{name, kind, numeric, categorical, boolean}``)."""
    res = {r: RESOLUTIONS[r] for r in resolutions}
    out: dict[str, dict[int, dict[str, FeatureBuffer]]] = {r: {} for r in res}
    version = model_version_id.lower()
    seen: set[tuple[int, int]] = set()
    events = duplicates = other = 0
    for row in rows:
        if str(row.get("model_version_id", "")).lower() != version:
            other += 1
            continue
        key = (int(row["kafka_partition"]), int(row["kafka_offset"]))
        if key in seen:
            duplicates += 1
            continue
        seen.add(key)
        events += 1
        ts = int(row["occurred_at_ns"])
        mapped = []
        for fv in row.get("features") or ():
            m = map_feature(fv)
            if m is not None:
                mapped.append((str(fv.get("name")), m[0], m[1]))
        for r, seconds in res.items():
            buffers = out[r].setdefault(window_start(ts, seconds), {})
            for name, kind, value in mapped:
                buffers.setdefault(name, FeatureBuffer()).add(kind, value)
    return Grouped(windows=out, events=events, duplicates=duplicates, other_versions=other)
