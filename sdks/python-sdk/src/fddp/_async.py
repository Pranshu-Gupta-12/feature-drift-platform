import asyncio
import os
import time
from collections.abc import Callable
from concurrent.futures import Future, ThreadPoolExecutor
from pathlib import Path
from typing import Any

from . import _client
from ._client import Client
from ._data import Upload, Values


class AsyncClient:
    """Client for async code. Requests run in threads of their own; the event loop never waits."""

    def __init__(
        self,
        url: str,
        *,
        model_id: str,
        version_id: str,
        timeout: float = 35.0,
        retry_for: float = 30.0,
    ):
        self._client = Client(
            url, model_id=model_id, version_id=version_id, timeout=timeout, retry_for=retry_for
        )
        self._threads = ThreadPoolExecutor(16, thread_name_prefix="fddp-async")

    async def _run(self, call: Callable[..., Any], *args: Any) -> Any:
        return await asyncio.get_running_loop().run_in_executor(self._threads, call, *args)

    async def send(
        self, features: Values, prediction: Values, outcome: Values | None = None
    ) -> str:
        return await self._run(self._client.send, features, prediction, outcome)

    def send_in_background(
        self, features: Values, prediction: Values, outcome: Values | None = None
    ) -> "Future[str]":
        return self._client.send_in_background(features, prediction, outcome)

    async def send_outcome(self, receipt: str, outcome: Values) -> None:
        await self._run(self._client.send_outcome, receipt, outcome)

    async def upload_file(self, path: str | os.PathLike[str], wait_for: float = 3600.0) -> Upload:
        job = await self._run(self._client._begin_upload, Path(path))
        end = time.monotonic() + wait_for
        while not (done := await self._run(self._client._upload_result, job, end)):
            await asyncio.sleep(_client.POLL)
        return done

    async def close(self) -> None:
        await self._run(self._client.close)
        self._threads.shutdown(wait=False)

    async def __aenter__(self) -> "AsyncClient":
        return self

    async def __aexit__(self, *_: object) -> None:
        await self.close()
