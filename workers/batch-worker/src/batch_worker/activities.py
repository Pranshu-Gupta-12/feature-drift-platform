"""Temporal activities: the only place the batch worker does I/O.

Errors are classified for Temporal's retry policy: invalid data (a malformed
baseline, an unreadable archive file, too many events) is non-retryable;
database and object-storage outages are retried with backoff. Messages carry
no tenant data.
"""

from __future__ import annotations

import json
import logging

from temporalio import activity
from temporalio.exceptions import ApplicationError

from .archive import ArchiveDataError, TransientArchiveError
from .compute import InvalidData
from .concept_job import ConceptDeps, parse_spec, run_concept_day
from .db import MetricsStore, OLTPStore, TransientDBError
from .job import Deps, run_tenant_day
from .model import (
    BackfillDayRequest,
    BackfillFinishRequest,
    BackfillPlan,
    BackfillProgressRequest,
    BackfillPurgeResult,
    ConceptOutcome,
    ConceptRequest,
    ConceptTarget,
    DayRequest,
    DayResult,
    PurgeRequest,
    PurgeResult,
    Target,
)

log = logging.getLogger("batch-worker")

INVALID_DATA = "InvalidData"


class Activities:
    def __init__(self, deps: Deps, oltp: OLTPStore, metrics: MetricsStore, concept: ConceptDeps | None = None):
        self._deps = deps
        self._oltp = oltp
        self._metrics = metrics
        self._concept = concept

    @activity.defn(name="list_targets")
    def list_targets(self) -> list[Target]:
        try:
            return [Target(t, v) for t, v in self._oltp.list_targets()]
        except TransientDBError as e:
            raise ApplicationError(str(e), type="Transient") from None

    @activity.defn(name="recompute_day")
    def recompute_day(self, req: DayRequest) -> DayResult:
        try:
            result = run_tenant_day(self._deps, req)
        except (InvalidData, ArchiveDataError) as e:
            log.warning("day refused: tenant=%s version=%s day=%s reason=%s",
                        req.tenant_id, req.model_version_id, req.day, e)
            raise ApplicationError(str(e), type=INVALID_DATA, non_retryable=True) from None
        except (TransientDBError, TransientArchiveError) as e:
            raise ApplicationError(str(e), type="Transient") from None
        log.info("day %s: tenant=%s version=%s day=%s events=%d duplicates=%d rows_5m=%d rows_1h=%d rows_1d=%d",
                 result.status, req.tenant_id, req.model_version_id, req.day, result.events,
                 result.duplicates, result.rows_5m, result.rows_1h, result.rows_1d)
        return result

    @activity.defn(name="list_concept_targets")
    def list_concept_targets(self) -> list[ConceptTarget]:
        try:
            return [ConceptTarget(t, v, json.dumps(spec)) for t, _m, v, spec in self._oltp.list_concept_targets()]
        except TransientDBError as e:
            raise ApplicationError(str(e), type="Transient") from None

    @activity.defn(name="concept_day")
    def concept_day(self, req: ConceptRequest) -> ConceptOutcome:
        if self._concept is None:
            raise ApplicationError("concept drift is not configured", type=INVALID_DATA, non_retryable=True)
        try:
            tenant = req.tenant_id.lower()
            specs = {v.lower(): parse_spec(spec) for t, _m, v, spec in self._oltp.list_concept_targets()
                     if t.lower() == tenant}
            r = run_concept_day(self._concept, tenant, req.day, specs)
        except (InvalidData, ArchiveDataError) as e:
            log.warning("concept day refused: tenant=%s day=%s reason=%s", req.tenant_id, req.day, e)
            raise ApplicationError(str(e), type=INVALID_DATA, non_retryable=True) from None
        except (TransientDBError, TransientArchiveError) as e:
            raise ApplicationError(str(e), type="Transient") from None
        log.info("concept day %s: tenant=%s day=%s labels=%d matched=%d unmatched=%d no_spec=%d days=%d rows=%d "
                 "enqueued=%d", r.status, req.tenant_id, req.day, r.labels, r.matched, r.unmatched, r.no_spec, r.days,
                 r.rows, r.enqueued)
        return ConceptOutcome(r.status, r.labels, r.matched, r.unmatched, r.no_spec, r.days, r.rows, r.enqueued)

    @activity.defn(name="refresh_rolling_baselines")
    def refresh_rolling_baselines(self, day: str) -> int:
        """Task 39B: mark the rolling baselines due; the baseline-stats
        worker computes them (ADR-0010, ADR-0030)."""
        try:
            n = self._oltp.mark_rolling_due(day)
        except TransientDBError as e:
            raise ApplicationError(str(e), type="Transient") from None
        log.info("rolling baselines due: day=%s baselines=%d", day, n)
        return n

    @activity.defn(name="purge")
    def purge(self, req: PurgeRequest) -> PurgeResult:
        try:
            d5, d1 = self._metrics.purge(req.days_5m, req.days_1h)
        except TransientDBError as e:
            raise ApplicationError(str(e), type="Transient") from None
        log.info("purge: deleted 5-min=%d hourly=%d (horizons %dd / %dd)", d5, d1, req.days_5m, req.days_1h)
        return PurgeResult(d5, d1)


# ---- Backfill (Task 28, ADR-0018) ----


class BackfillActivities:
    """The backfill pool's activities (logins fddp_backfill and
    fddp_metrics_backfill). A refused day carries its error code as the
    ApplicationError's detail; the workflow records it on the job."""

    def __init__(self, deps, jobs, reprocess):
        self._deps = deps  # backfill_job.BackfillDeps
        self._jobs = jobs  # db.BackfillJobsStore
        self._reprocess = reprocess  # db.ReprocessStore

    @activity.defn(name="backfill_plan")
    def backfill_plan(self, job_id: str) -> BackfillPlan:
        from .backfill_job import DayRefused, day_list

        try:
            inputs = self._jobs.job_inputs(job_id)
        except TransientDBError as e:
            raise ApplicationError(str(e), type="Transient") from None
        if inputs is None:
            return BackfillPlan(status="missing", days=[])
        try:
            days = day_list(inputs.from_day, inputs.to_day)
        except DayRefused as e:
            raise ApplicationError(str(e), e.code, type=INVALID_DATA, non_retryable=True) from None
        return BackfillPlan(status=inputs.status, days=days, days_done=inputs.days_done,
                            cancel_requested=inputs.cancel_requested)

    @activity.defn(name="backfill_day")
    def backfill_day(self, req: BackfillDayRequest) -> DayResult:
        from .backfill_job import DayRefused, run_backfill_day

        try:
            result = run_backfill_day(self._deps, req.job_id, req.day, req.include_5m)
        except DayRefused as e:
            log.warning("backfill day refused: job=%s day=%s code=%s", req.job_id, req.day, e.code)
            raise ApplicationError(str(e), e.code, type=INVALID_DATA, non_retryable=True) from None
        except (InvalidData, ArchiveDataError) as e:
            log.warning("backfill day refused: job=%s day=%s reason=%s", req.job_id, req.day, e)
            raise ApplicationError(str(e), "invalid_data", type=INVALID_DATA, non_retryable=True) from None
        except (TransientDBError, TransientArchiveError) as e:
            raise ApplicationError(str(e), type="Transient") from None
        log.info("backfill day %s: job=%s day=%s events=%d rows_5m=%d rows_1h=%d rows_1d=%d", result.status,
                 req.job_id, req.day, result.events, result.rows_5m, result.rows_1h, result.rows_1d)
        return result

    @activity.defn(name="backfill_progress")
    def backfill_progress(self, req: BackfillProgressRequest) -> str:
        """``continue``, ``cancel`` (requested) or ``stop`` (the job is no longer running)."""
        try:
            cancel = self._jobs.progress(req.job_id, req.days_done)
        except TransientDBError as e:
            raise ApplicationError(str(e), type="Transient") from None
        return "stop" if cancel is None else ("cancel" if cancel else "continue")

    @activity.defn(name="backfill_finish")
    def backfill_finish(self, req: BackfillFinishRequest) -> bool:
        try:
            done = self._jobs.finish(req.job_id, req.status, req.error_code or None, req.error_day or None,
                                     req.result_days)
        except TransientDBError as e:
            raise ApplicationError(str(e), type="Transient") from None
        log.info("backfill job %s: job=%s error=%s day=%s", req.status, req.job_id, req.error_code or "-",
                 req.error_day or "-")
        return done

    @activity.defn(name="backfill_purge")
    def backfill_purge(self) -> BackfillPurgeResult:
        try:
            ids = self._jobs.expired_jobs(1000)
            rows = self._reprocess.purge(ids) if ids else 0
            if ids:
                self._jobs.mark_purged(ids)
        except TransientDBError as e:
            raise ApplicationError(str(e), type="Transient") from None
        log.info("backfill purge: expired jobs=%d rows deleted=%d", len(ids), rows)
        return BackfillPurgeResult(len(ids), rows)
