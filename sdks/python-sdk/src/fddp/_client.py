import atexit
import json
import os
import threading
import time
import weakref
from concurrent.futures import Future
from pathlib import Path
from typing import Any

from . import _data
from ._background import Background, failed
from ._data import Upload, Values
from ._errors import FddpError, Unavailable
from ._transport import Transport

BATCH = "/predictions/batch-upload"
POLL = 2.0  # seconds between two looks at a file's progress


class Client:
    """Sends the predictions of one model version to an FDDP site.

    The API key is read from the environment variable FDDP_API_KEY; it needs the permission
    "Send data". Create one client per model version and keep it: it may be used from several
    threads at once.

    A request is tried again for `retry_for` seconds when the site is busy or briefly away.
    `timeout` is how long one answer may take; the site itself needs at most 30 seconds, and with
    less a slow prediction may be sent, and counted, twice.
    """

    def __init__(
        self,
        url: str,
        *,
        model_id: str,
        version_id: str,
        timeout: float = 35.0,
        retry_for: float = 30.0,
    ):
        for name, value in (("model_id", model_id), ("version_id", version_id)):
            if not _data.is_id(value):
                raise FddpError(f"{name} is not valid. Copy it from the site.")
        key = os.environ.get("FDDP_API_KEY", "").strip()
        if not key or not key.isascii() or not key.isprintable():
            raise FddpError(
                "Set the environment variable FDDP_API_KEY to an API key with the permission "
                '"Send data" (Settings page).'
            )
        self._ids = {"model_id": model_id, "model_version_id": version_id}
        self._connect = lambda: Transport(url, key, timeout, retry_for)
        self._start()
        _clients.add(self)

    def _start(self) -> None:
        self._transport = self._connect()
        self._background: Background | None = None
        self._lock = threading.Lock()

    def _call(self, method: str, path: str, want: int, body: bytes | None = None) -> Any:
        answer = self._transport.request(method, path, body)
        if answer.status == want:
            return json.loads(answer.body)
        raise _data.refusal(answer.status, answer.body)

    def _send(self, body: bytes) -> str:
        return self._call("POST", "/predictions", 202, body)["event_id"]

    def send(self, features: Values, prediction: Values, outcome: Values | None = None) -> str:
        """Sends one prediction and returns its receipt, once the site has stored it.

        `outcome` is the correct answer, if it is already known; send_outcome() sends it later.
        """
        return self._send(_data.prediction(self._ids, features, prediction, outcome))

    def send_in_background(
        self, features: Values, prediction: Values, outcome: Values | None = None
    ) -> "Future[str]":
        """Like send(), but returns at once and never raises: a problem is logged ("fddp").

        The result of the returned future is the receipt. Everything still waiting is sent when
        the client is closed or the program ends.
        """
        try:
            body = _data.prediction(self._ids, features, prediction, outcome)
        except Exception as e:
            return failed(e)
        with self._lock:
            if not self._background:
                self._background = Background(self._send)
                atexit.register(self.close)
            return self._background.add(body)

    def send_outcome(self, receipt: str, outcome: Values) -> None:
        """Sends the correct answer to the prediction with this receipt."""
        body = _data.late_outcome(self._ids, receipt, outcome)
        self._call("POST", "/ground-truth", 202, body)

    def upload_file(self, path: str | os.PathLike[str], wait_for: float = 3600.0) -> Upload:
        """Sends a CSV or Parquet file of predictions and returns how many rows were accepted.

        The columns are named features.<name>, prediction.<name> and, for the correct answers,
        ground_truth.<name>. It waits until the site has processed the file, at most `wait_for`
        seconds.
        """
        job = self._begin_upload(Path(path))
        end = time.monotonic() + wait_for
        while not (done := self._upload_result(job, end)):
            time.sleep(POLL)
        return done

    def _begin_upload(self, path: Path) -> str:
        with path.open("rb") as file:
            size = os.fstat(file.fileno()).st_size
            ask = {"format": _data.file_format(path, size), "size_bytes": size}
            link = self._call("POST", f"{BATCH}/files", 201, json.dumps(ask).encode())
            stored = self._transport.put(link["upload_url"], file, size)
        if stored.status != 200:
            raise FddpError(f"The file could not be stored (HTTP {stored.status}).")
        register = json.dumps({**self._ids, "pointer": link["pointer"]}).encode()
        return self._call("POST", BATCH, 202, register)["batch_job_id"]

    def _upload_result(self, job: str, end: float) -> Upload | None:
        try:
            done = _data.upload_result(self._call("GET", f"{BATCH}/{job}", 200))
        except Unavailable:  # the file is safe with the site; it goes on without us
            done = None
        if not done and time.monotonic() > end:
            raise Unavailable("The site has received the file but has not finished it yet.")
        return done

    def close(self) -> None:
        """Sends what still waits in the background, then closes the connections."""
        with self._lock:
            background, self._background = self._background, None
        if background:
            atexit.unregister(self.close)
            background.close()
        self._transport.close()

    def __enter__(self) -> "Client":
        return self

    def __exit__(self, *_: object) -> None:
        self.close()


# A forked process has neither its parent's threads nor may it use its connections.
_clients: "weakref.WeakSet[Client]" = weakref.WeakSet()
if hasattr(os, "register_at_fork"):
    os.register_at_fork(after_in_child=lambda: [c._start() for c in _clients])
