"""A small web server that stands in for the platform: it records what the library sends and gives
the answers a test lists, in the services' own formats."""

import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from types import SimpleNamespace

import pytest

MODEL = "0fdd9de0-0000-4000-8000-000000000003"
VERSION = "0fdd9de0-0000-4000-8000-000000000004"
RECEIPT = "7c1f0a52-3a68-4c53-9a59-8f1f0c1d2e3f"
KEY = "made-up-key-for-tests"


class Site:
    """`answers` are given in order, then `usual` for ever. An answer is (status, body[, headers])
    or "hang up": read the request, then close the connection without an answer. With `closes`, the
    site closes a connection after its answer without saying so, as after a long pause."""

    def __init__(self):
        self.requests, self.answers, self.usual = [], [], (202, {"event_id": RECEIPT})
        self.lock, self.connections, self.gate = threading.Lock(), 0, None
        self.closes, self.closed = False, threading.Event()
        site = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def setup(self):
                super().setup()
                with site.lock:
                    site.connections += 1

            def handle_any(self):
                body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
                with site.lock:
                    site.requests.append(
                        SimpleNamespace(
                            method=self.command, path=self.path, headers=self.headers, body=body
                        )
                    )
                    answer = site.answers.pop(0) if site.answers else site.usual
                if site.gate:
                    site.gate.wait(10)
                if answer == "hang up":
                    self.close_connection = True
                    return
                status, content, *more = answer
                data = content if isinstance(content, bytes) else json.dumps(content).encode()
                self.send_response(status)
                for name, value in (more[0] if more else {}).items():
                    self.send_header(name, value)
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)
                self.close_connection = self.close_connection or site.closes

            do_GET = do_POST = do_PUT = handle_any

            def log_message(self, *args):
                pass

        class Server(ThreadingHTTPServer):
            daemon_threads = True

            def shutdown_request(self, request):
                super().shutdown_request(request)
                site.closed.set()

            def handle_error(self, request, client_address):
                pass

        self.server = Server(("127.0.0.1", 0), Handler)
        self.url = f"http://127.0.0.1:{self.server.server_port}"
        threading.Thread(target=self.server.serve_forever, args=(0.01,), daemon=True).start()

    def json(self, i=-1):
        return json.loads(self.requests[i].body)


@pytest.fixture
def site(monkeypatch):
    monkeypatch.setenv("FDDP_API_KEY", KEY)
    s = Site()
    yield s
    s.server.shutdown()
    s.server.server_close()


@pytest.fixture
def clock(monkeypatch):
    """Waiting takes no time; `clock.waits` holds how long the library wanted to wait."""
    from fddp import _client, _transport

    now = SimpleNamespace(t=0.0, waits=[])

    def sleep(seconds):
        now.waits.append(seconds)
        now.t += seconds

    for module in (_client, _transport):
        monkeypatch.setattr(
            module, "time", SimpleNamespace(monotonic=lambda: now.t, sleep=sleep)
        )
    return now


@pytest.fixture
def client(site):
    from fddp import Client

    with Client(url=site.url, model_id=MODEL, version_id=VERSION) as c:
        yield c
