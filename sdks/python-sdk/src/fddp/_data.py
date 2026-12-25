"""What is sent, and the platform's answers in plain words. Nothing here uses the network."""

import json
import math
import re
import uuid
from collections.abc import Mapping
from dataclasses import dataclass
from pathlib import Path
from typing import Any

from ._errors import FddpError, InvalidData, NotAllowed, NotFound

Values = Mapping[str, Any]

TYPES = {
    "number": "a number",
    "string": "text",
    "boolean": "true or false",
    "number-array": "a list of numbers",
}
WHOLE = ("model_version_id", "body", "file")  # problems of the whole, not of one value
TOO_LARGE = "The prediction is too large: more than 1 MB."
KINDS = {"features": "input", "prediction": "output", "ground_truth": "output"}


def _plain(value: Any) -> Any:
    """The value as JSON knows it, or a ValueError saying why it has none."""
    if hasattr(value, "tolist"):  # NumPy, pandas, PyTorch
        value = value.tolist()
    if value is None:
        raise ValueError("must not be empty")
    if isinstance(value, float) and not math.isfinite(value):
        raise ValueError("must be a finite number")
    if isinstance(value, bool | int | float | str):
        return value
    if isinstance(value, list | tuple):
        if not value:
            raise ValueError("must contain at least one number")
        if any(isinstance(v, float) and not math.isfinite(v) for v in value):
            raise ValueError("must contain finite numbers only")
        if all(isinstance(v, int | float) for v in value):
            return list(value)
        raise ValueError("must be a list of numbers")
    kind = type(value).__name__
    raise ValueError(f"cannot be sent ({kind}); use a number, text, true or false, or a list")


def _values(*groups: Values) -> list[dict[str, Any]]:
    """Copies of the groups with plain values; every problem in them is told at once."""
    copies: list[dict[str, Any]] = []
    problems: list[str] = []
    for group in groups:
        if not hasattr(group, "items"):
            raise InvalidData('Give values by name, for example {"amount": 120.0}.')
        copy = {}
        for name, value in group.items():
            try:
                copy[name] = _plain(value)
            except ValueError as e:
                problems.append(f"{name} {e}")
        copies.append(copy)
    if problems:
        raise InvalidData(*problems)
    return copies


def is_id(value: Any) -> bool:
    try:
        return str(uuid.UUID(value)) == value.lower()
    except (ValueError, AttributeError, TypeError):
        return False


def prediction(
    ids: dict[str, str], features: Values, prediction: Values, outcome: Values | None
) -> bytes:
    event = dict(zip(("features", "prediction"), _values(features, prediction), strict=True))
    if outcome is not None:
        event["ground_truth"] = _values(outcome)[0]
    return json.dumps({**ids, "events": [event]}).encode()


def late_outcome(ids: dict[str, str], receipt: str, outcome: Values) -> bytes:
    if not is_id(receipt):
        raise InvalidData("The receipt is not valid; use the one that send() returned.")
    return json.dumps({**ids, "event_id": receipt, "labels": _values(outcome)[0]}).encode()


@dataclass(frozen=True)
class Upload:
    """A processed file. `problems` explains the first rejected rows, at most 20."""

    accepted: int
    rejected: int
    problems: list[str]


def file_format(path: Path, size: int) -> str:
    ending = path.suffix.lower().removeprefix(".")
    if ending not in ("csv", "parquet"):
        raise InvalidData("The file name must end in .csv or .parquet.")
    if size == 0:
        raise InvalidData("The file is empty.")
    return ending


def upload_result(job: dict[str, Any]) -> Upload | None:
    """The result of a finished job, None while it is being processed."""
    if job["status"] not in ("completed", "failed"):
        return None
    problems = []
    for e in job["errors"]:
        text = _problem(e["field"], e["message"])
        problems.append(f"Row {e['row']}: {text}" if e["row"] else text)
    if job["status"] == "completed":
        return Upload(job["rows_accepted"], job["rows_rejected"], problems)
    lost = not problems or job["error_code"] in ("worker_lost", "file_missing", "file_changed")
    if lost:
        problems.insert(0, "The site could not finish the file")
    if job["rows_accepted"]:
        problems.append(f"{job['rows_accepted']:,} rows had already been accepted")
    raise FddpError("; ".join(problems)) if lost else InvalidData(*problems)


def _problem(field: str, message: str) -> str:
    """'events[0].features.amount', 'expected number, got string' in plain words."""
    if m := re.fullmatch(r"size_bytes must be from 1 to (\d+)", message):
        return f"The file is too large: at most {int(m[1]) // 2**20} MB"
    if message.startswith("column is required"):
        return f"The column {field} is missing"
    if message.startswith("request body exceeds"):
        return TOO_LARGE
    m = re.fullmatch(r"(?:events\[0\]\.)?(features|prediction|ground_truth|labels)\.(.+)", field)
    if not m:
        if field in WHOLE:
            return message[:1].upper() + message[1:]
        between = " " if message.startswith("must ") else ": "
        return field.removeprefix("events[0].") + between + message
    kind, name = KINDS.get(m[1], "output"), m[2]
    if t := re.fullmatch(r"expected ([a-z-]+)(?:, got ([a-z-]+))?", message):
        got = f", not {TYPES.get(t[2], t[2])}" if t[2] else ""
        return f"{name} must be {TYPES.get(t[1], t[1])}{got}"
    if message.startswith("is not declared"):
        return f"{name} is not an {kind} of this version"
    if message.startswith("is required"):
        return f"{name} is missing"
    return f"{name}: {message}"


def refusal(status: int, body: bytes) -> FddpError:
    """The error for an answer other than the expected one."""
    try:
        content = json.loads(body)
    except ValueError:
        content = None
    if status == 400 and isinstance(content, dict) and content.get("errors"):
        return InvalidData(
            *(_problem(str(e.get("field")), str(e.get("message"))) for e in content["errors"])
        )
    if status == 401:
        return NotAllowed(
            "The API key was not accepted. It may have been revoked, or it belongs to another site."
        )
    if status == 403:
        return NotAllowed(
            'The API key may not send data. Create one with the permission "Send data" '
            "on the Settings page."
        )
    if status == 404 and isinstance(content, dict):
        return NotFound(
            "This workspace has no such model version. Check model_id and version_id."
        )
    if status == 413:
        return InvalidData(TOO_LARGE)
    if status == 503:
        return FddpError("This site does not accept files.")
    if status >= 500:
        return FddpError(f"The site could not process the request (HTTP {status}).")
    return FddpError(f"This does not look like an FDDP site (HTTP {status}). Check the address.")
