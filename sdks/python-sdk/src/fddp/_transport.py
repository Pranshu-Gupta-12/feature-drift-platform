"""Requests to the site, tried again when it is busy or briefly away."""

import http.client
import random
import selectors
import ssl
import time
from collections.abc import Callable
from dataclasses import dataclass
from typing import BinaryIO
from urllib.parse import urlsplit

from ._errors import FddpError, Unavailable

LOCAL = ("localhost", "127.0.0.1", "::1")
BUSY = (429, 502, 503, 504)
SWITCHED_OFF = b"not enabled"  # a 503 that waiting does not change


@dataclass
class Answer:
    status: int
    headers: http.client.HTTPMessage
    body: bytes


def _exchange(
    connection: http.client.HTTPConnection, method: str, path: str, body, headers: dict[str, str]
) -> Answer:
    try:
        connection.request(method, path, body, headers)
        r = connection.getresponse()
        return Answer(r.status, r.headers, r.read())
    except BaseException:
        connection.close()
        raise


def _closed(connection: http.client.HTTPConnection) -> bool:
    """Whether the site has closed this idle connection: it has something to read, the end."""
    if connection.sock is None:
        return False
    with selectors.DefaultSelector() as s:  # select() alone fails beyond 1,024 open files
        s.register(connection.sock, selectors.EVENT_READ)
        return bool(s.select(0))


def _wait(answer: Answer | None, attempt: int) -> float:
    asked = answer.headers.get("Retry-After", "") if answer else ""
    if asked.isdecimal():
        return float(asked)
    return min(8.0, 0.5 * 2**attempt) * random.uniform(0.5, 1)


def _connector(url: str, timeout: float) -> Callable[[], http.client.HTTPConnection] | None:
    """What opens a connection to this address; None if it would not be encrypted."""
    parts = urlsplit(url)
    if parts.scheme == "https" and parts.hostname:
        return lambda: http.client.HTTPSConnection(parts.netloc, timeout=timeout)
    if parts.scheme == "http" and parts.hostname in LOCAL:
        return lambda: http.client.HTTPConnection(parts.netloc, timeout=timeout)
    return None


class Transport:
    def __init__(self, url: str, key: str, timeout: float, retry_for: float):
        connect = _connector(url, timeout)
        if not connect:
            raise FddpError(
                "url must begin with https:// (http:// is for this computer only), "
                "or the API key could be read on the way."
            )
        self._new = connect
        self._timeout = timeout
        self._base = urlsplit(url).path.rstrip("/").removesuffix("/v1")
        self._headers = {"X-Api-Key": key, "User-Agent": "fddp-python"}
        self._retry_for = retry_for
        self._idle: list[http.client.HTTPConnection] = []

    def request(self, method: str, path: str, body: bytes | None = None) -> Answer:
        headers = self._headers | ({"Content-Type": "application/json"} if body else {})

        def once() -> Answer:
            connection = self._connection()
            answer = _exchange(connection, method, f"{self._base}/v1{path}", body, headers)
            self._idle.append(connection)
            return answer

        return self._retried(once)

    def put(self, url: str, file: BinaryIO, size: int) -> Answer:
        """Stores a file at a link the site gave. The link is the permission; no key is sent."""
        connect = _connector(url, self._timeout)
        if not connect:
            raise FddpError("The site's address for files is not encrypted (https://).")
        path = url.split("/", 3)[3]

        def once() -> Answer:
            file.seek(0)
            connection = connect()
            answer = _exchange(connection, "PUT", f"/{path}", file, {"Content-Length": str(size)})
            connection.close()
            return answer

        return self._retried(once)

    def _connection(self) -> http.client.HTTPConnection:
        while True:
            try:
                connection = self._idle.pop()
            except IndexError:
                return self._new()
            if not _closed(connection):
                return connection
            connection.close()

    def _retried(self, once: Callable[[], Answer]) -> Answer:
        end = time.monotonic() + self._retry_for
        attempt = 0
        while True:
            answer, failure = None, None
            try:
                answer = once()
            except ssl.SSLCertVerificationError as e:
                raise FddpError(f"The site's certificate is not valid: {e.verify_message}.") from e
            except (OSError, http.client.HTTPException) as e:
                failure = e
            if answer and (answer.status not in BUSY or SWITCHED_OFF in answer.body):
                return answer
            wait = _wait(answer, attempt)
            if time.monotonic() + wait > end:
                if answer:
                    raise Unavailable(f"The site is busy or unavailable (HTTP {answer.status}).")
                raise Unavailable(
                    f"The site could not be reached ({type(failure).__name__})."
                ) from failure
            time.sleep(wait)
            attempt += 1

    def close(self) -> None:
        while self._idle:
            self._idle.pop().close()
