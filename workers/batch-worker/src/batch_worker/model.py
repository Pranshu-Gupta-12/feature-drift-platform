"""Workflow and activity payloads (plain dataclasses, no I/O).

Temporal serialises these as JSON; the workflow sandbox imports this module,
so it must stay free of side effects and non-deterministic imports.
"""

from __future__ import annotations

from dataclasses import dataclass


@dataclass(frozen=True)
class DayRequest:
    """One unit of nightly work: a tenant's model version on one UTC day."""

    tenant_id: str
    model_version_id: str
    day: str  # YYYY-MM-DD (UTC)


@dataclass(frozen=True)
class DayResult:
    status: str  # done | no_data | no_baseline
    events: int = 0
    duplicates: int = 0
    rows_5m: int = 0
    rows_1h: int = 0
    rows_1d: int = 0


@dataclass(frozen=True)
class Target:
    tenant_id: str
    model_version_id: str


@dataclass(frozen=True)
class NightlyResult:
    day: str
    targets: int
    failed: int
    concept_tenants: int = 0  # Task 27: tenants whose ConceptDay ran
    rolling_due: int = 0  # Task 39B: rolling baselines whose window moves to end with this day


@dataclass(frozen=True)
class ConceptTarget:
    """A model version with a performance_spec (0028, Task 27)."""

    tenant_id: str
    model_version_id: str
    spec_json: str  # the stored, registry-normalized performance_spec


@dataclass(frozen=True)
class ConceptRequest:
    """One tenant's concept-drift night: labels that arrived on ``day``."""

    tenant_id: str
    day: str  # YYYY-MM-DD (UTC)


@dataclass(frozen=True)
class ConceptOutcome:
    status: str  # done | no_spec | no_labels
    labels: int = 0
    matched: int = 0
    unmatched: int = 0
    no_spec: int = 0
    days: int = 0
    rows: int = 0
    enqueued: int = 0  # Task 29: target-days queued for alert evaluation


@dataclass(frozen=True)
class PurgeRequest:
    days_5m: int
    days_1h: int


@dataclass(frozen=True)
class PurgeResult:
    deleted_5m: int
    deleted_1h: int


# ---- Backfill (Task 28, ADR-0018) ----


@dataclass(frozen=True)
class ReprocessJobRequest:
    """Starts the ReprocessJob workflow of one claimed job."""

    job_id: str
    purge_5m_days: int  # 5-minute windows only for days inside this horizon
    result_days: int  # the job's results expire this many days after it finishes


@dataclass(frozen=True)
class BackfillPlan:
    status: str  # the job's status, or "missing"
    days: list[str]
    days_done: int = 0
    cancel_requested: bool = False


@dataclass(frozen=True)
class BackfillDayRequest:
    job_id: str
    day: str  # YYYY-MM-DD (UTC)
    include_5m: bool


@dataclass(frozen=True)
class BackfillProgressRequest:
    job_id: str
    days_done: int


@dataclass(frozen=True)
class BackfillFinishRequest:
    job_id: str
    status: str  # completed | failed | cancelled
    error_code: str = ""
    error_day: str = ""
    result_days: int = 90


@dataclass(frozen=True)
class ReprocessJobResult:
    status: str  # completed | failed | cancelled | not_running
    days_done: int = 0
    error_code: str = ""


@dataclass(frozen=True)
class BackfillPurgeResult:
    jobs: int
    rows: int


def reprocess_workflow_id(job_id: str) -> str:
    """The workflow ID of one reprocess job: a job never runs twice at once."""
    return f"reprocess/{job_id.lower()}"


def workflow_id(req: DayRequest) -> str:
    """The workflow ID of one day's job: a day never runs twice at once."""
    return f"batch/{req.tenant_id}/{req.model_version_id}/{req.day}"


def concept_workflow_id(req: ConceptRequest) -> str:
    """The workflow ID of one tenant's concept night."""
    return f"concept/{req.tenant_id}/{req.day}"
