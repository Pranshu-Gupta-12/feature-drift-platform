"""Configuration from the environment.

Secrets (``POSTGRES_PASSWORD``, ``TIMESCALE_PASSWORD``,
``ARCHIVE_S3_SECRET_ACCESS_KEY``) are passed to the drivers only and never
appear in ``summary()`` or an error message.
"""

from __future__ import annotations

from collections.abc import Mapping
from dataclasses import dataclass
from typing import Any


class ConfigError(Exception):
    pass


@dataclass(frozen=True)
class Config:
    pg: dict[str, Any]
    ts: dict[str, Any]
    s3_endpoint: str
    s3_region: str
    access_key_id: str
    secret_access_key: str
    bucket: str
    temporal_address: str
    temporal_namespace: str
    task_queue: str
    schedule_cron: str
    purge_cron: str
    purge_5m_days: int
    purge_1h_days: int
    max_concurrent: int
    # Task 27 (owner decisions C2, C4)
    label_lookback_days: int = 30
    concept_min_labels: int = 30
    # Task 28 (owner decisions F4, F5): the backfill pool
    backfill_task_queue: str = "fddp-backfill"
    backfill_max_concurrent: int = 2
    backfill_poll_seconds: int = 10
    backfill_result_days: int = 90
    backfill_purge_cron: str = "45 3 * * *"

    def summary(self) -> str:
        return (f"oltp={self.pg['host']}:{self.pg['port']}/{self.pg['dbname']} as {self.pg['user']} "
                f"metrics={self.ts['host']}:{self.ts['port']}/{self.ts['dbname']} as {self.ts['user']} "
                f"archive={self.s3_endpoint or '(aws default)'}/{self.bucket} temporal={self.temporal_address} "
                f"queue={self.task_queue} schedule='{self.schedule_cron}' purge='{self.purge_cron}' "
                f"({self.purge_5m_days}d 5-min, {self.purge_1h_days}d hourly) "
                f"labels: lookback {self.label_lookback_days}d, minimum {self.concept_min_labels} per day; "
                f"backfill queue={self.backfill_task_queue} jobs={self.backfill_max_concurrent} "
                f"poll={self.backfill_poll_seconds}s results={self.backfill_result_days}d "
                f"purge='{self.backfill_purge_cron}'")


@dataclass(frozen=True)
class RepairConfig:
    """The repair worker (Task 43): no Temporal and no metrics database."""

    pg: dict[str, Any]
    s3_endpoint: str
    s3_region: str
    access_key_id: str
    secret_access_key: str
    bucket: str
    label_lookback_days: int
    poll_seconds: int
    stale_seconds: int

    def summary(self) -> str:
        return (f"oltp={self.pg['host']}:{self.pg['port']}/{self.pg['dbname']} as {self.pg['user']} "
                f"archive={self.s3_endpoint or '(aws default)'}/{self.bucket} "
                f"labels: lookback {self.label_lookback_days}d; poll={self.poll_seconds}s stale={self.stale_seconds}s")


def _int(env: Mapping[str, str], key: str, default: int, lo: int, hi: int) -> int:
    raw = env.get(key, "")
    if raw == "":
        return default
    try:
        v = int(raw)
    except ValueError:
        raise ConfigError(f"{key} must be an integer") from None
    if not lo <= v <= hi:
        raise ConfigError(f"{key} must be in [{lo}, {hi}]")
    return v


def load(env: Mapping[str, str], backfill: bool = False) -> Config:
    """``backfill``: the backfill pool's defaults (logins fddp_backfill and
    fddp_metrics_backfill, Task 28) instead of the batch worker's."""
    def get(key: str, default: str = "") -> str:
        return env.get(key, "") or default

    for key in ("POSTGRES_PASSWORD", "TIMESCALE_PASSWORD", "ARCHIVE_S3_ACCESS_KEY_ID", "ARCHIVE_S3_SECRET_ACCESS_KEY"):
        if not get(key):
            raise ConfigError(f"{key} is required")
    purge_5m = _int(env, "BATCH_PURGE_5M_DAYS", 14, 7, 36500)
    purge_1h = _int(env, "BATCH_PURGE_1H_DAYS", 90, 30, 36500)
    if purge_1h < purge_5m:
        raise ConfigError("BATCH_PURGE_1H_DAYS must not be less than BATCH_PURGE_5M_DAYS")
    pg_user, ts_user = ("fddp_backfill", "fddp_metrics_backfill") if backfill else ("fddp_batch", "fddp_metrics_batch")
    return Config(
        pg={"host": get("POSTGRES_HOST", "localhost"), "port": int(get("POSTGRES_PORT", "5432")),
            "dbname": get("POSTGRES_DB", "fddp"), "user": get("POSTGRES_USER", pg_user),
            "password": get("POSTGRES_PASSWORD"), "sslmode": get("POSTGRES_SSLMODE", "prefer"),
            "connect_timeout": 10},
        ts={"host": get("TIMESCALE_HOST", "localhost"), "port": int(get("TIMESCALE_PORT", "5433")),
            "dbname": get("TIMESCALE_DB", "fddp_metrics"), "user": get("TIMESCALE_USER", ts_user),
            "password": get("TIMESCALE_PASSWORD"), "sslmode": get("TIMESCALE_SSLMODE", "prefer"),
            "connect_timeout": 10},
        s3_endpoint=get("ARCHIVE_S3_ENDPOINT"),
        s3_region=get("ARCHIVE_S3_REGION", "us-east-1"),
        access_key_id=get("ARCHIVE_S3_ACCESS_KEY_ID"),
        secret_access_key=get("ARCHIVE_S3_SECRET_ACCESS_KEY"),
        bucket=get("ARCHIVE_BUCKET", "fddp-raw-predictions"),
        temporal_address=get("TEMPORAL_ADDRESS", "localhost:7233"),
        temporal_namespace=get("TEMPORAL_NAMESPACE", "default"),
        task_queue=get("BATCH_TASK_QUEUE", "fddp-batch"),
        schedule_cron=get("BATCH_SCHEDULE_CRON", "0 2 * * *"),
        purge_cron=get("BATCH_PURGE_CRON", "30 3 * * *"),
        purge_5m_days=purge_5m,
        purge_1h_days=purge_1h,
        max_concurrent=_int(env, "BATCH_MAX_CONCURRENT", 4, 1, 64),
        label_lookback_days=_int(env, "BATCH_LABEL_LOOKBACK_DAYS", 30, 7, 90),
        concept_min_labels=_int(env, "BATCH_CONCEPT_MIN_LABELS", 30, 1, 1_000_000),
        backfill_task_queue=get("BACKFILL_TASK_QUEUE", "fddp-backfill"),
        backfill_max_concurrent=_int(env, "BACKFILL_MAX_CONCURRENT", 2, 1, 64),
        backfill_poll_seconds=_int(env, "BACKFILL_POLL_SECONDS", 10, 1, 3600),
        backfill_result_days=_int(env, "BACKFILL_RESULT_DAYS", 90, 1, 3660),
        backfill_purge_cron=get("BACKFILL_PURGE_CRON", "45 3 * * *"),
    )


def load_repair(env: Mapping[str, str]) -> RepairConfig:
    """The repair worker's settings (login fddp_repair by default, Task 43)."""
    def get(key: str, default: str = "") -> str:
        return env.get(key, "") or default

    for key in ("POSTGRES_PASSWORD", "ARCHIVE_S3_ACCESS_KEY_ID", "ARCHIVE_S3_SECRET_ACCESS_KEY"):
        if not get(key):
            raise ConfigError(f"{key} is required")
    return RepairConfig(
        pg={"host": get("POSTGRES_HOST", "localhost"), "port": int(get("POSTGRES_PORT", "5432")),
            "dbname": get("POSTGRES_DB", "fddp"), "user": get("POSTGRES_USER", "fddp_repair"),
            "password": get("POSTGRES_PASSWORD"), "sslmode": get("POSTGRES_SSLMODE", "prefer"),
            "connect_timeout": 10},
        s3_endpoint=get("ARCHIVE_S3_ENDPOINT"),
        s3_region=get("ARCHIVE_S3_REGION", "us-east-1"),
        access_key_id=get("ARCHIVE_S3_ACCESS_KEY_ID"),
        secret_access_key=get("ARCHIVE_S3_SECRET_ACCESS_KEY"),
        bucket=get("ARCHIVE_BUCKET", "fddp-raw-predictions"),
        label_lookback_days=_int(env, "BATCH_LABEL_LOOKBACK_DAYS", 30, 7, 90),
        poll_seconds=_int(env, "REPAIR_POLL_SECONDS", 10, 1, 3600),
        stale_seconds=_int(env, "REPAIR_STALE_SECONDS", 900, 120, 86400),
    )
