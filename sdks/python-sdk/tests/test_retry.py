import socket
import sys
import threading

import pytest
from conftest import MODEL, RECEIPT, VERSION, Site

from fddp import Client, FddpError, Unavailable

DATA = {"features": {"a": 1}, "prediction": {"y": 1}}
BUSY = (503, {"error": "event could not be durably accepted; retry later"})


def test_a_busy_site_is_asked_again_when_it_says(site, client, clock):
    site.answers = [(429, {"error": "rate limit exceeded"}, {"Retry-After": "2"})]
    assert client.send(**DATA) == RECEIPT
    assert (clock.waits, len(site.requests)) == ([2.0], 2)


@pytest.mark.parametrize("answer", [BUSY, (502, b""), (504, b"upstream timeout"), "hang up"])
def test_a_brief_failure_is_tried_again_after_growing_waits(site, client, clock, answer):
    site.answers = [answer] * 4
    assert client.send(**DATA) == RECEIPT
    assert len(site.requests) == 5
    for waited, most in zip(clock.waits, [0.5, 1, 2, 4], strict=True):
        assert most / 2 <= waited <= most


def test_it_gives_up_after_the_chosen_time(site, clock):
    site.usual = BUSY
    client = Client(url=site.url, model_id=MODEL, version_id=VERSION, retry_for=20)
    with pytest.raises(Unavailable, match="busy or unavailable"):
        client.send(**DATA)
    assert 10 < clock.t <= 20


def test_a_wait_that_is_too_long_is_not_begun(site, client, clock):
    site.answers = [(429, {"error": "rate limit exceeded"}, {"Retry-After": "3600"})]
    with pytest.raises(Unavailable):
        client.send(**DATA)
    assert clock.waits == []


def test_an_unreachable_site_is_named_as_such(site, client, clock):
    gone = Site()
    gone.server.shutdown()
    gone.server.server_close()
    with pytest.raises(Unavailable, match="could not be reached") as e:
        Client(url=gone.url, model_id=MODEL, version_id=VERSION, retry_for=1).send(**DATA)
    assert isinstance(e.value, FddpError)
    assert clock.waits != []


def test_a_connection_the_site_has_closed_is_replaced_before_sending(site, client, clock):
    site.closes = True
    client.send(**DATA)
    assert site.closed.wait(5)
    client.send(**DATA)
    assert (clock.waits, len(site.requests), site.connections) == ([], 2, 2)


@pytest.mark.skipif(sys.platform == "win32", reason="Windows numbers its sockets differently")
def test_a_process_with_very_many_open_files_can_send(site, client):
    resource = pytest.importorskip("resource")
    hard = resource.getrlimit(resource.RLIMIT_NOFILE)[1]
    resource.setrlimit(resource.RLIMIT_NOFILE, (min(4096, hard), hard))
    others = [socket.socket() for _ in range(1100)]  # select() cannot watch file 1024 and above
    client.send(**DATA)
    assert client.send(**DATA) == RECEIPT
    for s in others:
        s.close()


def test_one_client_serves_many_threads(site, client):
    receipts = []

    def work():
        for _ in range(20):
            receipts.append(client.send(**DATA))

    threads = [threading.Thread(target=work) for _ in range(8)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    assert receipts == [RECEIPT] * 160
    assert (len(site.requests), site.connections <= 8) == (160, True)
