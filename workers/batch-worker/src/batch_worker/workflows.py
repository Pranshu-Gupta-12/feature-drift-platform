"""Temporal workflows (deterministic: no I/O, no wall clock but workflow.now()).

- ``NightlyBatch``: started daily by the schedule (02:00 UTC by default).
  Recomputes yesterday (or a given day): lists the targets, then runs one
  ``TenantDay`` child per (tenant, model version). A tenant's children run one
  after the other, so at most one job per tenant runs at a time; different
  tenants run side by side (bounded by the worker's activity slots).
- ``TenantDay``: one tenant-day (workflow ID ``batch/<tenant>/<version>/<day>``,
  so the same day never runs twice at once).
- ``Purge``: the daily downsampling purge (timeseries/0006).
- ``ConceptDay`` (Task 27): one tenant's concept-drift night for the labels
  that arrived on a day (workflow ID ``concept/<tenant>/<day>``). NightlyBatch
  runs it for every tenant with a performance_spec, after that tenant's
  TenantDay children.
- ``ReprocessJob`` (Task 28): one reprocess job (workflow ID
  ``reprocess/<job>``) on the backfill pool's task queue: its days one at a
  time from where it stopped, progress after each day, cancellation between
  days, a refused day fails the job with its code and day.
- ``BackfillPurge`` (Task 28): deletes the results of expired jobs.
"""

from __future__ import annotations

import asyncio
from datetime import date, timedelta

from temporalio import workflow
from temporalio.common import RetryPolicy
from temporalio.exceptions import ActivityError, ApplicationError

with workflow.unsafe.imports_passed_through():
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
        NightlyResult,
        PurgeRequest,
        PurgeResult,
        ReprocessJobRequest,
        ReprocessJobResult,
        Target,
        concept_workflow_id,
        workflow_id,
    )

RETRY = RetryPolicy(
    initial_interval=timedelta(seconds=10),
    backoff_coefficient=2.0,
    maximum_interval=timedelta(minutes=10),
    maximum_attempts=6,
    non_retryable_error_types=["InvalidData"],
)


@workflow.defn(name="TenantDay")
class TenantDay:
    @workflow.run
    async def run(self, req: DayRequest) -> DayResult:
        return await workflow.execute_activity(
            "recompute_day", req, result_type=DayResult,
            start_to_close_timeout=timedelta(hours=2), retry_policy=RETRY,
        )


@workflow.defn(name="ConceptDay")
class ConceptDay:
    @workflow.run
    async def run(self, req: ConceptRequest) -> ConceptOutcome:
        return await workflow.execute_activity(
            "concept_day", req, result_type=ConceptOutcome,
            start_to_close_timeout=timedelta(hours=2), retry_policy=RETRY,
        )


@workflow.defn(name="NightlyBatch")
class NightlyBatch:
    @workflow.run
    async def run(self, day: str | None = None) -> NightlyResult:
        if not day:
            day = (workflow.now() - timedelta(days=1)).date().isoformat()
        targets = await workflow.execute_activity(
            "list_targets", result_type=list[Target],
            start_to_close_timeout=timedelta(minutes=5), retry_policy=RETRY,
        )
        concept_targets = await workflow.execute_activity(
            "list_concept_targets", result_type=list[ConceptTarget],
            start_to_close_timeout=timedelta(minutes=5), retry_policy=RETRY,
        )
        by_tenant: dict[str, list[Target]] = {}
        for t in targets:
            by_tenant.setdefault(t.tenant_id, []).append(t)
        concept_tenants = sorted({c.tenant_id for c in concept_targets})
        for c in concept_tenants:
            by_tenant.setdefault(c, [])

        async def one_tenant(tenant: str, ts: list[Target]) -> int:
            failed = 0
            for t in ts:
                req = DayRequest(t.tenant_id, t.model_version_id, day)
                try:
                    await workflow.execute_child_workflow(
                        TenantDay.run, req, id=workflow_id(req), task_queue=workflow.info().task_queue,
                    )
                except Exception:  # noqa: BLE001 - one failed day must not stop the tenant's other days
                    failed += 1
            if tenant in concept_tenants:
                creq = ConceptRequest(tenant, day)
                try:
                    await workflow.execute_child_workflow(
                        ConceptDay.run, creq, id=concept_workflow_id(creq), task_queue=workflow.info().task_queue,
                    )
                except Exception:  # noqa: BLE001 - counted, like a failed day
                    failed += 1
            return failed

        failures = await asyncio.gather(*(one_tenant(k, ts) for k, ts in sorted(by_tenant.items())))
        # Task 39B: last, so that `day` was compared with the days before it.
        failed, due = sum(failures), 0
        try:
            due = await workflow.execute_activity(
                "refresh_rolling_baselines", day, result_type=int,
                start_to_close_timeout=timedelta(minutes=5), retry_policy=RETRY,
            )
        except Exception:  # noqa: BLE001 - the windows in use stay; the next night asks again
            failed += 1
        return NightlyResult(day=day, targets=len(targets), failed=failed, concept_tenants=len(concept_tenants),
                             rolling_due=due)


@workflow.defn(name="Purge")
class Purge:
    @workflow.run
    async def run(self, req: PurgeRequest) -> PurgeResult:
        return await workflow.execute_activity(
            "purge", req, result_type=PurgeResult,
            start_to_close_timeout=timedelta(hours=1), retry_policy=RETRY,
        )


def _error_code(e: ActivityError) -> str:
    """The refused day's code (backfill_job.DayRefused), else day_failed."""
    cause = e.cause
    if isinstance(cause, ApplicationError) and cause.type == "InvalidData":
        details = list(cause.details or ())
        if details and isinstance(details[0], str):
            return details[0]
        return "invalid_data"
    return "day_failed"


@workflow.defn(name="ReprocessJob")
class ReprocessJob:
    @workflow.run
    async def run(self, req: ReprocessJobRequest) -> ReprocessJobResult:
        plan = await workflow.execute_activity(
            "backfill_plan", req.job_id, result_type=BackfillPlan,
            start_to_close_timeout=timedelta(minutes=5), retry_policy=RETRY,
        )
        if plan.status != "running":
            return ReprocessJobResult(status="not_running", days_done=plan.days_done)

        async def finish(status: str, code: str = "", day: str = "") -> None:
            await workflow.execute_activity(
                "backfill_finish", BackfillFinishRequest(req.job_id, status, code, day, req.result_days),
                result_type=bool, start_to_close_timeout=timedelta(minutes=5), retry_policy=RETRY,
            )

        today = workflow.now().date()
        done, state = plan.days_done, "cancel" if plan.cancel_requested else "continue"
        for i in range(done, len(plan.days)):
            if state == "cancel":
                await finish("cancelled")
                return ReprocessJobResult(status="cancelled", days_done=done)
            if state == "stop":
                return ReprocessJobResult(status="not_running", days_done=done)
            day = plan.days[i]
            include_5m = (today - date.fromisoformat(day)).days < req.purge_5m_days
            try:
                await workflow.execute_activity(
                    "backfill_day", BackfillDayRequest(req.job_id, day, include_5m), result_type=DayResult,
                    start_to_close_timeout=timedelta(hours=2), retry_policy=RETRY,
                )
            except ActivityError as e:
                code = _error_code(e)
                await finish("failed", code, day)
                return ReprocessJobResult(status="failed", days_done=done, error_code=code)
            done = i + 1
            state = await workflow.execute_activity(
                "backfill_progress", BackfillProgressRequest(req.job_id, done), result_type=str,
                start_to_close_timeout=timedelta(minutes=5), retry_policy=RETRY,
            )
        if state == "stop":
            return ReprocessJobResult(status="not_running", days_done=done)
        await finish("completed")
        return ReprocessJobResult(status="completed", days_done=done)


@workflow.defn(name="BackfillPurge")
class BackfillPurge:
    @workflow.run
    async def run(self) -> BackfillPurgeResult:
        return await workflow.execute_activity(
            "backfill_purge", result_type=BackfillPurgeResult,
            start_to_close_timeout=timedelta(hours=1), retry_policy=RETRY,
        )
