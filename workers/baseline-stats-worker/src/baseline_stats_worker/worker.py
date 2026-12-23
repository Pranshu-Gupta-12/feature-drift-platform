"""The poll loop: find pending baselines, compute, record the outcome.

Outcomes per baseline:

* ready   - statistics written (``computed_stats``, ``stats_skipped``).
* failed  - a permanent problem (bad pointer, no data, unreadable file,
  invalid feature schema); ``stats_error`` says which. Not retried.
* rolling - (Task 39B) a due window: ready, or failed; a failed refresh
  keeps the statistics in use, and the next nightly batch asks again.
* pending - a transient problem (storage or database unreachable); left
  for the next poll.

Logs name baselines by id only: never tenant data, feature values or
credentials.
"""

from __future__ import annotations

import logging
import threading
from collections.abc import Iterator
from dataclasses import dataclass

from . import window
from .archive import ArchiveReader, TransientArchiveError
from .db import Pending, RollingWindow, Store, TransientDBError
from .pointer import resolve
from .stats import StatsError, compute

log = logging.getLogger("baseline-stats-worker")


@dataclass
class PassResult:
    ready: int = 0
    failed: int = 0
    retry: int = 0


class Worker:
    def __init__(self, store: Store, reader: ArchiveReader, bucket: str,
                 batch_size: int, max_rows: int):
        self.store = store
        self.reader = reader
        self.bucket = bucket
        self.batch_size = batch_size
        self.max_rows = max_rows

    def process(self, p: Pending) -> str:
        """Process one baseline; returns 'ready', 'failed', 'retry' or 'gone'."""
        try:
            try:
                schema = self.store.feature_schema(p)
                if schema is None:
                    return "gone"  # no longer pending, or not visible to its tenant
                prefix = resolve(p.reference_pointer, p.tenant_id, self.bucket)
                files = self.reader.list_files(prefix)
                if not files:
                    raise StatsError("no archive files under reference_pointer")
                result = compute(schema, self.reader.rows(files), p.tenant_id,
                                 p.model_version_id, self.max_rows)
            except StatsError as e:
                ok = self.store.mark_failed(p, str(e))
                log.warning("baseline %s: failed: %s", p.baseline_id, e)
                return "failed" if ok else "gone"
            ok = self.store.mark_ready(p, result.stats_json, result.skipped)
            log.info("baseline %s: ready (rows=%d duplicates=%d other_scope=%d skipped_features=%d)",
                     p.baseline_id, result.rows_used, result.duplicates,
                     result.rows_of_other_scope, len(result.skipped))
            return "ready" if ok else "gone"
        except (TransientArchiveError, TransientDBError) as e:
            log.warning("baseline %s: will retry: %s", p.baseline_id, e)
            return "retry"

    def process_rolling(self, w: RollingWindow) -> str:
        """Compute one due window; same results as ``process``."""
        try:
            try:
                schema = self.store.rolling_schema(w)
                if schema is None:
                    return "gone"
                days = window.scan(self.reader, self.bucket, w.tenant_id, w.model_version_id,
                                   w.first, w.last)
                if not days:
                    raise StatsError("no archived predictions of this model version in the window")
                rows = window.rows(self.reader, days, w.tenant_id, w.model_version_id, self.max_rows)
                result = compute(schema, rows, w.tenant_id, w.model_version_id, self.max_rows)
            except StatsError as e:
                reason = str(e).replace("under reference_pointer", "in the window")
                ok = self.store.rolling_failed(w, reason)
                log.warning("rolling baseline %s: window to %s failed: %s",
                            w.baseline_id, w.last, reason)
                return "failed" if ok else "gone"
            ok = self.store.rolling_done(w, len(days), result.stats_json, result.skipped)
            log.info("rolling baseline %s: window %s to %s %s (days_with_data=%d rows=%d skipped=%d)",
                     w.baseline_id, w.first, w.last, "ready" if ok else "no longer due", len(days),
                     result.rows_used, len(result.skipped))
            return "ready" if ok else "gone"
        except (TransientArchiveError, TransientDBError) as e:
            log.warning("rolling baseline %s: will retry: %s", w.baseline_id, e)
            return "retry"

    def _outcomes(self) -> Iterator[str]:
        for p in self.store.list_pending(self.batch_size):
            yield self.process(p)
        for w in self.store.list_rolling(self.batch_size):
            yield self.process_rolling(w)

    def run_once(self) -> PassResult:
        res = PassResult()
        for outcome in self._outcomes():
            if outcome == "ready":
                res.ready += 1
            elif outcome == "failed":
                res.failed += 1
            elif outcome == "retry":
                res.retry += 1
        return res

    def run(self, stop: threading.Event, poll_interval: float) -> None:
        while not stop.is_set():
            try:
                res = self.run_once()
                if res.ready or res.failed or res.retry:
                    log.info("pass: ready=%d failed=%d retry=%d", res.ready, res.failed, res.retry)
            except TransientDBError as e:
                log.warning("listing pending baselines failed, will retry: %s", e)
            stop.wait(poll_interval)
