"""``python -m batch_worker <command>``

- ``worker``: run the Temporal worker (workflows and activities) and create or
  update the nightly and purge schedules; until SIGINT/SIGTERM.
- ``run-day --tenant T --version V --day YYYY-MM-DD``: start one TenantDay
  and wait for it (prints the result as JSON); exits 3 if that day is already
  running.
- ``nightly [--day YYYY-MM-DD]``: start NightlyBatch now and wait.
- ``purge``: start Purge now with the configured horizons and wait.
- ``concept-day --tenant T --day YYYY-MM-DD`` (Task 27): start one tenant's
  ConceptDay for the labels that arrived on that day and wait; exits 3 if it
  is already running.
- ``backfill-worker`` (Task 28): the backfill pool: a Temporal worker on its
  own task queue (ReprocessJob, BackfillPurge), the purge schedule, and a
  poller that claims pending reprocess jobs every BACKFILL_POLL_SECONDS and
  starts (or, after a restart, resumes) their workflows. Logins
  fddp_backfill and fddp_metrics_backfill by default.
- ``backfill-purge``: start BackfillPurge now and wait.
- ``repair-worker`` (Task 43): claims model repairs one at a time, trains and
  compares; no Temporal, login fddp_repair by default. Needs the ``repair``
  extra; until SIGINT/SIGTERM.

Exit codes: 0 done, 1 failed, 2 invalid configuration, 3 already running.
"""

from __future__ import annotations

import argparse
import asyncio
import dataclasses
import json
import logging
import os
import signal
import sys
import threading
import uuid
from concurrent.futures import ThreadPoolExecutor

from .config import Config, ConfigError, load, load_repair


def _deps(cfg: Config):
    from .activities import Activities
    from .archive import ArchiveReader, s3_filesystem
    from .concept_job import ConceptDeps
    from .db import ConceptStore, MetricsStore, OLTPStore
    from .job import Deps

    oltp, metrics = OLTPStore(cfg.pg), MetricsStore(cfg.ts)
    archive = ArchiveReader(s3_filesystem(cfg.s3_endpoint, cfg.s3_region, cfg.access_key_id,
                                          cfg.secret_access_key), cfg.bucket)
    concept = ConceptDeps(archive=archive, store=ConceptStore(metrics), queue=oltp,
                          lookback_days=cfg.label_lookback_days, min_labels=cfg.concept_min_labels)
    return Activities(Deps(oltp=oltp, metrics=metrics, archive=archive), oltp, metrics, concept)


def _backfill_deps(cfg: Config):
    from .activities import BackfillActivities
    from .archive import ArchiveReader, s3_filesystem
    from .backfill_job import BackfillDeps
    from .db import BackfillJobsStore, MetricsStore, ReprocessStore

    jobs, reprocess = BackfillJobsStore(cfg.pg), ReprocessStore(MetricsStore(cfg.ts))
    archive = ArchiveReader(s3_filesystem(cfg.s3_endpoint, cfg.s3_region, cfg.access_key_id,
                                          cfg.secret_access_key), cfg.bucket)
    return jobs, BackfillActivities(BackfillDeps(jobs=jobs, metrics=reprocess, archive=archive), jobs, reprocess)


async def _client(cfg: Config):
    from temporalio.client import Client

    return await Client.connect(cfg.temporal_address, namespace=cfg.temporal_namespace)


async def run_worker(cfg: Config) -> int:
    from temporalio.worker import Worker

    from .schedules import ensure_schedules
    from .workflows import ConceptDay, NightlyBatch, Purge, TenantDay

    acts = _deps(cfg)
    client = await _client(cfg)
    await ensure_schedules(client, cfg)
    with ThreadPoolExecutor(max_workers=cfg.max_concurrent) as pool:
        worker = Worker(
            client, task_queue=cfg.task_queue, workflows=[NightlyBatch, TenantDay, Purge, ConceptDay],
            activities=[acts.list_targets, acts.recompute_day, acts.purge, acts.list_concept_targets,
                        acts.concept_day, acts.refresh_rolling_baselines],
            activity_executor=pool, max_concurrent_activities=cfg.max_concurrent,
        )
        stop = asyncio.Event()
        loop = asyncio.get_running_loop()
        for sig in (signal.SIGINT, signal.SIGTERM):
            try:
                loop.add_signal_handler(sig, stop.set)
            except NotImplementedError:  # Windows: Ctrl-C still ends the process
                pass
        logging.getLogger("batch-worker").info("worker running on task queue %s", cfg.task_queue)
        async with worker:
            await stop.wait()
    return 0


async def _start_job(client, cfg: Config, job_id: str) -> bool:
    """Starts a job's workflow; False when it is already running."""
    from temporalio.common import WorkflowIDReusePolicy
    from temporalio.exceptions import WorkflowAlreadyStartedError

    from .model import ReprocessJobRequest, reprocess_workflow_id

    try:
        await client.start_workflow(
            "ReprocessJob", ReprocessJobRequest(job_id, cfg.purge_5m_days, cfg.backfill_result_days),
            id=reprocess_workflow_id(job_id), task_queue=cfg.backfill_task_queue,
            id_reuse_policy=WorkflowIDReusePolicy.ALLOW_DUPLICATE_FAILED_ONLY,
        )
    except WorkflowAlreadyStartedError:
        return False
    return True


async def poll_jobs(client, cfg: Config, jobs, stop: asyncio.Event) -> None:
    """Every BACKFILL_POLL_SECONDS: resume running jobs' workflows (a no-op
    when they run), then claim pending jobs up to BACKFILL_MAX_CONCURRENT
    running jobs and start theirs."""
    log = logging.getLogger("batch-worker")
    while not stop.is_set():
        try:
            running = await asyncio.to_thread(jobs.running_jobs)
            for job_id, _t, _v in running:
                if await _start_job(client, cfg, job_id):
                    log.info("backfill job resumed: job=%s", job_id)
            room = cfg.backfill_max_concurrent - len(running)
            if room > 0:
                for job_id, tenant, _v in await asyncio.to_thread(jobs.claim_jobs, room):
                    await _start_job(client, cfg, job_id)
                    log.info("backfill job started: job=%s tenant=%s", job_id, tenant)
        except Exception as e:  # noqa: BLE001 - the next poll retries; no tenant data in the message
            log.warning("backfill poll failed: %s", type(e).__name__)
        try:
            await asyncio.wait_for(stop.wait(), timeout=cfg.backfill_poll_seconds)
        except TimeoutError:
            pass


async def run_backfill_worker(cfg: Config) -> int:
    from temporalio.worker import Worker

    from .schedules import ensure_backfill_schedule
    from .workflows import BackfillPurge, ReprocessJob

    jobs, acts = _backfill_deps(cfg)
    client = await _client(cfg)
    await ensure_backfill_schedule(client, cfg)
    with ThreadPoolExecutor(max_workers=cfg.backfill_max_concurrent + 2) as pool:
        worker = Worker(
            client, task_queue=cfg.backfill_task_queue, workflows=[ReprocessJob, BackfillPurge],
            activities=[acts.backfill_plan, acts.backfill_day, acts.backfill_progress, acts.backfill_finish,
                        acts.backfill_purge],
            activity_executor=pool, max_concurrent_activities=cfg.backfill_max_concurrent + 2,
        )
        stop = asyncio.Event()
        loop = asyncio.get_running_loop()
        for sig in (signal.SIGINT, signal.SIGTERM):
            try:
                loop.add_signal_handler(sig, stop.set)
            except NotImplementedError:  # Windows: Ctrl-C still ends the process
                pass
        logging.getLogger("batch-worker").info("backfill worker running on task queue %s", cfg.backfill_task_queue)
        async with worker:
            await poll_jobs(client, cfg, jobs, stop)
    return 0


async def run_backfill_purge(cfg: Config) -> int:
    from .model import BackfillPurgeResult

    client = await _client(cfg)
    result = await client.execute_workflow("BackfillPurge", id=f"backfill-purge-manual-{uuid.uuid4()}",
                                           task_queue=cfg.backfill_task_queue, result_type=BackfillPurgeResult)
    print(json.dumps(dataclasses.asdict(result)))
    return 0


async def run_day(cfg: Config, tenant: str, version: str, day: str) -> int:
    from temporalio.exceptions import WorkflowAlreadyStartedError

    from .model import DayRequest, DayResult, workflow_id

    client = await _client(cfg)
    req = DayRequest(tenant.lower(), version.lower(), day)
    try:
        result = await client.execute_workflow("TenantDay", req, id=workflow_id(req),
                                               task_queue=cfg.task_queue, result_type=DayResult)
    except WorkflowAlreadyStartedError:
        print(json.dumps({"status": "already_running"}))
        return 3
    print(json.dumps(dataclasses.asdict(result)))
    return 0


async def run_concept_day(cfg: Config, tenant: str, day: str) -> int:
    from temporalio.exceptions import WorkflowAlreadyStartedError

    from .model import ConceptOutcome, ConceptRequest, concept_workflow_id

    client = await _client(cfg)
    req = ConceptRequest(tenant.lower(), day)
    try:
        result = await client.execute_workflow("ConceptDay", req, id=concept_workflow_id(req),
                                               task_queue=cfg.task_queue, result_type=ConceptOutcome)
    except WorkflowAlreadyStartedError:
        print(json.dumps({"status": "already_running"}))
        return 3
    print(json.dumps(dataclasses.asdict(result)))
    return 0


async def run_nightly(cfg: Config, day: str | None) -> int:
    from .model import NightlyResult

    client = await _client(cfg)
    args = [day] if day else []
    result = await client.execute_workflow("NightlyBatch", args=args, id=f"batch-nightly-manual-{uuid.uuid4()}",
                                           task_queue=cfg.task_queue, result_type=NightlyResult)
    print(json.dumps(dataclasses.asdict(result)))
    return 0 if result.failed == 0 else 1


async def run_purge(cfg: Config) -> int:
    from .model import PurgeRequest, PurgeResult

    client = await _client(cfg)
    result = await client.execute_workflow("Purge", PurgeRequest(cfg.purge_5m_days, cfg.purge_1h_days),
                                           id=f"batch-purge-manual-{uuid.uuid4()}", task_queue=cfg.task_queue,
                                           result_type=PurgeResult)
    print(json.dumps(dataclasses.asdict(result)))
    return 0


def run_repair_worker(env) -> int:
    from .archive import ArchiveReader, s3_filesystem
    from .db import RepairStore
    from .repair_job import serve

    log = logging.getLogger("batch-worker")
    cfg = load_repair(env)
    log.info("starting the repair worker (%s)", cfg.summary())
    archive = ArchiveReader(s3_filesystem(cfg.s3_endpoint, cfg.s3_region, cfg.access_key_id,
                                          cfg.secret_access_key), cfg.bucket)
    stop = threading.Event()
    for sig in (signal.SIGINT, signal.SIGTERM):
        signal.signal(sig, lambda *_: stop.set())
    serve(RepairStore(cfg.pg), archive, stop, lookback_days=cfg.label_lookback_days,
          poll_seconds=cfg.poll_seconds, stale_seconds=cfg.stale_seconds)
    return 0


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(prog="batch_worker")
    sub = ap.add_subparsers(dest="cmd", required=True)
    sub.add_parser("worker")
    d = sub.add_parser("run-day")
    d.add_argument("--tenant", required=True)
    d.add_argument("--version", required=True)
    d.add_argument("--day", required=True)
    n = sub.add_parser("nightly")
    n.add_argument("--day")
    sub.add_parser("purge")
    c = sub.add_parser("concept-day")
    c.add_argument("--tenant", required=True)
    c.add_argument("--day", required=True)
    sub.add_parser("backfill-worker")
    sub.add_parser("backfill-purge")
    sub.add_parser("repair-worker")
    args = ap.parse_args(argv)
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(name)s: %(message)s")
    log = logging.getLogger("batch-worker")
    try:
        if args.cmd == "repair-worker":
            return run_repair_worker(os.environ)
        cfg = load(os.environ, backfill=args.cmd.startswith("backfill"))
    except ConfigError as e:
        log.error("%s", e)
        return 2
    if args.cmd == "worker":
        log.info("starting (%s)", cfg.summary())
        coro = run_worker(cfg)
    elif args.cmd == "run-day":
        coro = run_day(cfg, args.tenant, args.version, args.day)
    elif args.cmd == "nightly":
        coro = run_nightly(cfg, args.day)
    elif args.cmd == "concept-day":
        coro = run_concept_day(cfg, args.tenant, args.day)
    elif args.cmd == "backfill-worker":
        log.info("starting the backfill pool (%s)", cfg.summary())
        coro = run_backfill_worker(cfg)
    elif args.cmd == "backfill-purge":
        coro = run_backfill_purge(cfg)
    else:
        coro = run_purge(cfg)
    try:
        return asyncio.run(coro)
    except Exception as e:  # noqa: BLE001 - one line, no tenant data, then exit 1
        log.error("%s failed: %s", args.cmd, type(e).__name__)
        return 1


if __name__ == "__main__":
    sys.exit(main())
