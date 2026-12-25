"""Sends from threads of its own, so that the caller never waits."""

import logging
import threading
from collections import deque
from collections.abc import Callable
from concurrent.futures import Future

from ._errors import FddpError, Unavailable

LIMIT, LIMIT_BYTES = 10_000, 100_000_000  # what may wait: predictions, and their size together
THREADS = 4

log = logging.getLogger("fddp")


def failed(error: Exception, future: "Future[str] | None" = None) -> "Future[str]":
    future = future or Future()
    future.set_exception(error)
    log.warning("A prediction was not sent: %s", error)
    return future


class Background:
    def __init__(self, send: Callable[[bytes], str]):
        self._send = send
        self._waiting: deque[tuple[Future[str], bytes]] = deque()
        self._size = 0
        self._changed = threading.Condition()
        self._closing = False
        self._threads = [
            threading.Thread(target=self._run, name="fddp", daemon=True) for _ in range(THREADS)
        ]
        for t in self._threads:
            t.start()

    def add(self, body: bytes) -> "Future[str]":
        future: Future[str] = Future()
        with self._changed:
            if len(self._waiting) < LIMIT and self._size + len(body) <= LIMIT_BYTES:
                self._waiting.append((future, body))
                self._size += len(body)
                self._changed.notify()
                return future
        return failed(Unavailable("Too many predictions are already waiting."), future)

    def _next(self) -> "tuple[Future[str], bytes] | None":
        with self._changed:
            while not self._waiting and not self._closing:
                self._changed.wait()
            if not self._waiting:
                return None
            item = self._waiting.popleft()
            self._size -= len(item[1])
            return item

    def _run(self) -> None:
        while item := self._next():
            future, body = item
            if not future.set_running_or_notify_cancel():
                continue
            try:
                receipt = self._send(body)
            except Exception as e:
                failed(e, future)
                if self._closing and isinstance(e, Unavailable):
                    self._give_up(e)
            else:
                future.set_result(receipt)

    def _give_up(self, error: FddpError) -> None:
        with self._changed:
            rest = list(self._waiting)
            self._waiting.clear()
            self._size = 0
        for future, _ in rest:
            if future.set_running_or_notify_cancel():
                future.set_exception(error)
        if rest:
            log.warning("%d more predictions were not sent.", len(rest))

    def close(self) -> None:
        """Sends what waits. Stops early if the site stays away, so that a program can end."""
        with self._changed:
            self._closing = True
            self._changed.notify_all()
        for t in self._threads:
            t.join()
