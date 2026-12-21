"""The two Temporal schedules, created or updated when the worker starts."""

from __future__ import annotations

from temporalio.client import (
    Client,
    Schedule,
    ScheduleActionStartWorkflow,
    ScheduleAlreadyRunningError,
    ScheduleSpec,
    ScheduleUpdate,
)

from .config import Config
from .model import PurgeRequest

NIGHTLY_ID = "fddp-batch-nightly"
PURGE_ID = "fddp-batch-purge"


def schedules(cfg: Config) -> dict[str, Schedule]:
    return {
        NIGHTLY_ID: Schedule(
            action=ScheduleActionStartWorkflow("NightlyBatch", id=f"{NIGHTLY_ID}-run", task_queue=cfg.task_queue),
            spec=ScheduleSpec(cron_expressions=[cfg.schedule_cron]),
        ),
        PURGE_ID: Schedule(
            action=ScheduleActionStartWorkflow(
                "Purge", PurgeRequest(cfg.purge_5m_days, cfg.purge_1h_days),
                id=f"{PURGE_ID}-run", task_queue=cfg.task_queue,
            ),
            spec=ScheduleSpec(cron_expressions=[cfg.purge_cron]),
        ),
    }


async def ensure_schedules(client: Client, cfg: Config) -> None:
    for sid, schedule in schedules(cfg).items():
        try:
            await client.create_schedule(sid, schedule)
        except ScheduleAlreadyRunningError:
            await client.get_schedule_handle(sid).update(lambda _input, s=schedule: ScheduleUpdate(schedule=s))


BACKFILL_PURGE_ID = "fddp-backfill-purge"


async def ensure_backfill_schedule(client: Client, cfg: Config) -> None:
    """Task 28: the daily deletion of expired reprocess results, on the
    backfill pool's queue."""
    schedule = Schedule(
        action=ScheduleActionStartWorkflow("BackfillPurge", id=f"{BACKFILL_PURGE_ID}-run",
                                           task_queue=cfg.backfill_task_queue),
        spec=ScheduleSpec(cron_expressions=[cfg.backfill_purge_cron]),
    )
    try:
        await client.create_schedule(BACKFILL_PURGE_ID, schedule)
    except ScheduleAlreadyRunningError:
        await client.get_schedule_handle(BACKFILL_PURGE_ID).update(lambda _input: ScheduleUpdate(schedule=schedule))
