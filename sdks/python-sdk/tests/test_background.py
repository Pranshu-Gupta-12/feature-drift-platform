import logging
import os
import subprocess
import sys
import threading
import time

import pytest
from conftest import KEY, MODEL, RECEIPT, VERSION

from fddp import Client, InvalidData, Unavailable, _background

DATA = {"features": {"a": 1}, "prediction": {"y": 1}}
GONE = (503, {"error": "event could not be durably accepted; retry later"})


@pytest.fixture
def held(site):
    """A site that does not answer yet."""
    site.gate = threading.Event()
    yield site.gate
    site.gate.set()


def test_the_caller_does_not_wait_and_gets_the_receipt_later(site, client, held):
    pending = client.send_in_background(**DATA)
    assert not pending.done()
    held.set()
    receipt = pending.result(timeout=5)
    assert receipt == RECEIPT
    client.send_outcome(receipt, {"y": 0})


def test_what_is_sent_is_what_was_given(site, client, held):
    values = {"a": 1}
    pending = client.send_in_background(values, {"y": 1}, {"y": 0})
    values["a"] = 2
    held.set()
    pending.result(timeout=5)
    assert site.json()["events"] == [
        {"features": {"a": 1}, "prediction": {"y": 1}, "ground_truth": {"y": 0}}
    ]


def test_a_problem_never_reaches_the_caller_but_the_log(site, client, caplog):
    unusable = client.send_in_background({"a": None}, {"y": 1})
    assert isinstance(unusable.exception(timeout=5), InvalidData)
    site.answers = [(401, {"error": f"unauthorized {KEY}"})]
    refused = client.send_in_background(**DATA)
    assert refused.exception(timeout=5)
    client.close()
    assert [r.levelno for r in caplog.records] == [logging.WARNING] * 2
    assert "a must not be empty" in caplog.text
    assert "The API key was not accepted" in caplog.text
    assert KEY not in caplog.text


def test_not_even_a_broken_value_reaches_the_caller(site, client, caplog):
    class Broken:
        def tolist(self):
            raise RuntimeError("the tensor is on another device")

    pending = client.send_in_background({"a": Broken()}, {"y": 1})
    assert isinstance(pending.exception(timeout=5), RuntimeError)
    assert "another device" in caplog.text


def test_a_full_queue_refuses_instead_of_growing(site, client, held, monkeypatch, caplog):
    monkeypatch.setattr(_background, "LIMIT", 3)
    pending = [client.send_in_background(**DATA) for _ in range(20)]
    refused = [p for p in pending if p.done()]
    assert 13 <= len(refused) <= 17  # three wait, and up to four are on their way
    assert isinstance(refused[0].exception(), Unavailable)
    assert "already waiting" in caplog.text
    held.set()
    client.close()
    assert len(site.requests) == 20 - len(refused)


def test_large_predictions_cannot_fill_the_memory(site, client, held, monkeypatch):
    monkeypatch.setattr(_background, "LIMIT_BYTES", 1_000)
    large = {"features": {"a": "x" * 400}, "prediction": {"y": 1}}
    pending = [client.send_in_background(**large) for _ in range(20)]
    refused = sum(p.done() for p in pending)
    assert 15 <= refused <= 19  # one waits, and up to four are on their way
    held.set()
    assert client.send_in_background(**DATA).result(timeout=5) == RECEIPT


def test_closing_sends_everything_that_waits(site):
    with Client(url=site.url, model_id=MODEL, version_id=VERSION) as client:
        pending = [client.send_in_background(**DATA) for _ in range(300)]
    assert [p.result(timeout=0) for p in pending] == [RECEIPT] * 300
    assert not [t for t in threading.enumerate() if t.name == "fddp" and t.is_alive()]


def test_closing_gives_up_when_the_site_stays_away(site, caplog):
    site.usual = GONE
    client = Client(url=site.url, model_id=MODEL, version_id=VERSION, retry_for=0.2)
    pending = [client.send_in_background(**DATA) for _ in range(2000)]
    begun = time.monotonic()
    client.close()
    assert time.monotonic() - begun < 10
    assert all(isinstance(p.exception(timeout=0), Unavailable) for p in pending)
    assert "more predictions were not sent" in caplog.text


def test_a_closed_client_can_be_used_again(site, client):
    client.send_in_background(**DATA)
    client.close()
    assert client.send_in_background(**DATA).result(timeout=5) == RECEIPT


def run(site, program):
    here = os.path.dirname(os.path.dirname(__file__))
    env = os.environ | {"FDDP_API_KEY": KEY, "PYTHONPATH": os.path.join(here, "src")}
    start = (
        "import os, sys\nfrom fddp import Client\n"
        f"c = Client(url={site.url!r}, model_id={MODEL!r}, version_id={VERSION!r}, retry_for=1)\n"
        f"data = {DATA!r}\n"
    )
    return subprocess.run(
        [sys.executable, "-c", start + program], env=env, capture_output=True, text=True, timeout=60
    )


def test_a_program_that_ends_sends_everything_first(site):
    done = run(site, "for _ in range(200): c.send_in_background(**data)")
    assert (done.returncode, done.stderr, len(site.requests)) == (0, "", 200)


def test_a_program_can_end_while_the_site_is_away(site):
    site.usual = GONE
    done = run(site, "for _ in range(200): c.send_in_background(**data)")
    assert done.returncode == 0
    assert "not sent" in done.stderr


@pytest.mark.skipif(not hasattr(os, "fork"), reason="needs os.fork (not on Windows)")
def test_a_forked_process_sends_on_its_own_connection(site):
    done = run(
        site,
        "c.send(**data); c.send_in_background(**data).result()\n"
        "child = os.fork()\n"
        "c.send(**data); c.send_in_background(**data)\n"
        "c.close()\n"
        "if child: sys.exit(os.waitstatus_to_exitcode(os.waitpid(child, 0)[1]))\n",
    )
    assert (done.returncode, len(site.requests)) == (0, 6), done.stderr
