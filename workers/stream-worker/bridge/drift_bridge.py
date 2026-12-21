"""NDJSON bridge between the Go stream worker and the frozen drift engine.

The Go worker starts this script as one long-lived child process
(ADR-0003). It exchanges one JSON object per line over stdin/stdout:

Handshake (written once at start-up, after drift_engine has imported)::

    {"ready": true, "format_version": 1}

Request (one at a time)::

    {"id": "17",
     "baseline": <baselines.computed_stats, baseline format version 1>,
     "window": {"<feature>": {"kind": "numeric" | "categorical" | "boolean",
                              "values": [...]}}}

Numeric values are JSON numbers (the Go worker writes the shortest
round-trip form) or exactly one of the strings "NaN", "Infinity",
"-Infinity". Baseline integers stay integers: only numeric window values
are converted to float.

Response::

    {"id": "17", "ok": true, "report": <DriftReport.to_dict()>,
     "excluded": [{"feature": "<name>", "reason": "no_baseline_feature" | "type_mismatch"}]}
    {"id": "17", "ok": false, "error": {"type": "<type>", "message": "<message>"}}

Error types are the drift engine's error class names (deterministic for
the input: the worker SKIPS the window), "protocol_error" (malformed
request) or "internal_error" (anything else). Messages never contain
feature or category values: engine messages name fields, features and
sizes only, and internal errors report only the exception type.

The engine is always called with the default ``DetectorConfig()``.
"""

from __future__ import annotations

import json
import math
import sys
from typing import Any

PROTOCOL_FORMAT_VERSION = 1

NON_FINITE_TOKENS = {"NaN": math.nan, "Infinity": math.inf, "-Infinity": -math.inf}

KIND_TO_BASELINE_TYPE = {
    "numeric": "numeric",
    "categorical": "categorical",
    "boolean": "categorical",
}


class ProtocolError(Exception):
    """The request does not follow the bridge protocol."""


def _reject_constant(token: str) -> Any:
    # Bare NaN / Infinity / -Infinity literals are not JSON. Non-finite
    # numeric values must arrive as the string tokens instead.
    raise ProtocolError("bare non-finite JSON literal")


def _no_duplicate_keys(pairs: list[tuple[str, Any]]) -> dict[str, Any]:
    out: dict[str, Any] = {}
    for k, v in pairs:
        if k in out:
            raise ProtocolError("duplicate object key")
        out[k] = v
    return out


def decode_numeric_values(values: Any) -> list[float]:
    """Convert numeric window values to float, element by element."""
    if not isinstance(values, list):
        raise ProtocolError("values must be an array")
    out: list[float] = []
    append = out.append
    for v in values:
        t = type(v)
        if t is float:
            append(v)
        elif t is int:  # bool is not int by type identity
            append(float(v))
        elif t is str:
            try:
                append(NON_FINITE_TOKENS[v])
            except KeyError:
                raise ProtocolError(
                    "numeric values may only contain the strings NaN, Infinity, -Infinity"
                ) from None
        else:
            raise ProtocolError("numeric values must be numbers")
    return out


def _decode_strings(values: Any) -> list[str]:
    if not isinstance(values, list) or not all(type(v) is str for v in values):
        raise ProtocolError("categorical values must be an array of strings")
    return values


def _decode_bools(values: Any) -> list[bool]:
    if not isinstance(values, list) or not all(type(v) is bool for v in values):
        raise ProtocolError("boolean values must be an array of booleans")
    return values


DECODERS = {
    "numeric": decode_numeric_values,
    "categorical": _decode_strings,
    "boolean": _decode_bools,
}


def load_json(line: bytes) -> Any:
    try:
        text = line.decode("utf-8")
    except UnicodeDecodeError:
        raise ProtocolError("request is not UTF-8") from None
    try:
        return json.loads(
            text, parse_constant=_reject_constant, object_pairs_hook=_no_duplicate_keys
        )
    except ProtocolError:
        raise
    except (ValueError, RecursionError):
        raise ProtocolError("request is not valid JSON") from None


def parse_request(req: Any) -> dict[str, Any]:
    """Validate a decoded request and convert its window values."""
    if not isinstance(req, dict) or set(req) != {"id", "baseline", "window"}:
        raise ProtocolError("request must have exactly the keys id, baseline, window")
    if type(req["id"]) is not str or not req["id"]:
        raise ProtocolError("id must be a non-empty string")
    window = req["window"]
    if not isinstance(window, dict):
        raise ProtocolError("window must be an object")
    decoded: dict[str, tuple[str, list[Any]]] = {}
    for name, feat in window.items():
        if not name:
            raise ProtocolError("feature names must be non-empty")
        if not isinstance(feat, dict) or set(feat) != {"kind", "values"}:
            raise ProtocolError("each window feature must have exactly kind and values")
        kind = feat["kind"]
        if kind not in DECODERS:
            raise ProtocolError("unknown feature kind")
        decoded[name] = (kind, DECODERS[kind](feat["values"]))
    req["window"] = decoded
    return req


def handle(req: dict[str, Any]) -> dict[str, Any]:
    """Run one validated request through the frozen engine."""
    from drift_engine import BaselineStats, DetectorConfig, compute
    from drift_engine.errors import InvalidBaselineError

    try:
        baseline = BaselineStats.from_dict(req["baseline"])
    except InvalidBaselineError:
        raise
    except (OverflowError, ValueError, TypeError) as e:
        # e.g. an out-of-range number inside the stored baseline.
        raise InvalidBaselineError(
            f"baseline statistics are malformed ({type(e).__name__})"
        ) from None
    types = {name: b.feature_type for name, b in baseline.features}

    window_data: dict[str, list[Any]] = {}
    excluded: list[dict[str, str]] = []
    for name in sorted(req["window"]):
        kind, values = req["window"][name]
        if name not in types:
            excluded.append({"feature": name, "reason": "no_baseline_feature"})
        elif KIND_TO_BASELINE_TYPE[kind] != types[name]:
            excluded.append({"feature": name, "reason": "type_mismatch"})
        else:
            window_data[name] = values

    report = compute(window_data, baseline, DetectorConfig())
    return {"id": req["id"], "ok": True, "report": report.to_dict(), "excluded": excluded}


def respond(line: bytes) -> dict[str, Any]:
    from drift_engine.errors import DriftEngineError

    req_id = ""
    try:
        raw = load_json(line)
        if isinstance(raw, dict) and type(raw.get("id")) is str:
            req_id = raw["id"]
        return handle(parse_request(raw))
    except ProtocolError as e:
        return _error(req_id, "protocol_error", str(e))
    except DriftEngineError as e:
        return _error(req_id, type(e).__name__, str(e))
    except Exception as e:  # noqa: BLE001 — never let one request kill the bridge silently
        return _error(req_id, "internal_error", type(e).__name__)


def _error(req_id: str, kind: str, message: str) -> dict[str, Any]:
    return {"id": req_id, "ok": False, "error": {"type": kind, "message": message}}


def _encode(obj: dict[str, Any]) -> bytes:
    try:
        text = json.dumps(obj, allow_nan=False, ensure_ascii=True, separators=(",", ":"))
    except (ValueError, TypeError) as e:
        text = json.dumps(_error(str(obj.get("id", "")), "internal_error", type(e).__name__))
    return text.encode("ascii") + b"\n"


def main() -> int:
    out = sys.stdout.buffer
    # Anything else that writes to stdout (a stray print, a library warning
    # routed there) must not corrupt the protocol stream.
    sys.stdout = sys.stderr

    import drift_engine  # noqa: F401 — fail before the handshake if unavailable

    out.write(_encode({"ready": True, "format_version": PROTOCOL_FORMAT_VERSION}))
    out.flush()

    inp = sys.stdin.buffer
    while True:
        line = inp.readline()  # unbounded: no fixed buffer
        if not line:
            return 0
        if line.strip() == b"":
            continue
        out.write(_encode(respond(line)))
        out.flush()


if __name__ == "__main__":
    sys.exit(main())
