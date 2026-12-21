"""``python -m baseline_stats_worker [--once]``

Without ``--once`` the worker polls until SIGINT/SIGTERM. With ``--once`` it
runs a single pass and exits 0 when no baseline was left for retry, 3 when
some were (used by tests and the end-to-end check). Invalid configuration
exits 2.
"""

from __future__ import annotations

import argparse
import logging
import os
import signal
import sys
import threading

from .archive import ArchiveReader, s3_filesystem
from .config import ConfigError, load
from .db import PgStore, TransientDBError
from .worker import Worker


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(prog="baseline_stats_worker")
    ap.add_argument("--once", action="store_true", help="run one pass and exit")
    args = ap.parse_args(argv)
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(name)s: %(message)s")
    log = logging.getLogger("baseline-stats-worker")
    try:
        cfg = load(os.environ)
    except ConfigError as e:
        log.error("%s", e)
        return 2
    log.info("starting (%s)", cfg.summary())
    store = PgStore(cfg.conninfo())
    reader = ArchiveReader(s3_filesystem(cfg.s3_endpoint, cfg.s3_region,
                                         cfg.access_key_id, cfg.secret_access_key))
    worker = Worker(store, reader, cfg.bucket, cfg.batch_size, cfg.max_rows)
    try:
        if args.once:
            try:
                res = worker.run_once()
            except TransientDBError as e:
                log.error("listing pending baselines failed: %s", e)
                return 3
            log.info("pass: ready=%d failed=%d retry=%d", res.ready, res.failed, res.retry)
            return 3 if res.retry else 0
        stop = threading.Event()
        for sig in (signal.SIGINT, signal.SIGTERM):
            signal.signal(sig, lambda *_: stop.set())
        worker.run(stop, cfg.poll_interval)
        log.info("stopped cleanly")
        return 0
    finally:
        store.close()


if __name__ == "__main__":
    sys.exit(main())
