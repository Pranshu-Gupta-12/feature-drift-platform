import asyncio
import threading

import pytest
from conftest import MODEL, RECEIPT, VERSION

from fddp import AsyncClient, InvalidData

DATA = {"features": {"a": 1}, "prediction": {"y": 1}}


def make(site):
    return AsyncClient(url=site.url, model_id=MODEL, version_id=VERSION)


def test_predictions_and_answers_are_sent(site):
    async def main():
        async with make(site) as client:
            receipt = await client.send(**DATA, outcome={"y": 0})
            await client.send_outcome(receipt, {"y": 1})
            return receipt

    assert asyncio.run(main()) == RECEIPT
    assert [r.path for r in site.requests] == ["/v1/predictions", "/v1/ground-truth"]


def test_other_work_goes_on_meanwhile(site):
    site.gate = threading.Event()

    async def main():
        async with make(site) as client:
            sending = [asyncio.create_task(client.send(**DATA)) for _ in range(5)]
            while len(site.requests) < 5:  # all five are on their way at the same time
                await asyncio.sleep(0.01)
            site.gate.set()
            return await asyncio.gather(*sending)

    assert asyncio.run(asyncio.wait_for(main(), 10)) == [RECEIPT] * 5


def test_errors_are_the_same(site):
    async def main():
        async with make(site) as client:
            await client.send({"a": None}, {"y": 1})

    with pytest.raises(InvalidData, match="a must not be empty"):
        asyncio.run(main())


def test_the_background_works_too(site):
    async def main():
        async with make(site) as client:
            return await asyncio.wrap_future(client.send_in_background(**DATA))

    assert asyncio.run(main()) == RECEIPT
