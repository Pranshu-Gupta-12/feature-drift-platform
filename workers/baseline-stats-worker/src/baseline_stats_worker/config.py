"""Environment configuration. Every variable is documented in README.md.

All problems are reported together; values of the two secrets
(``POSTGRES_PASSWORD``, ``ARCHIVE_S3_SECRET_ACCESS_KEY``) and the access key
id never appear in errors or in :meth:`Config.summary`.
"""

from __future__ import annotations

import re
from collections.abc import Callable, Mapping
from dataclasses import dataclass
from urllib.parse import urlsplit

from .stats import MAX_ROWS

_BUCKET = re.compile(r"^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$")
_IPV4 = re.compile(r"^\d+\.\d+\.\d+\.\d+$")
_SSLMODES = {"disable", "allow", "prefer", "require", "verify-ca", "verify-full"}


class ConfigError(Exception):
    pass


@dataclass(frozen=True)
class Config:
    pg_host: str
    pg_port: int
    pg_user: str
    pg_password: str
    pg_db: str
    pg_sslmode: str
    s3_endpoint: str
    s3_region: str
    bucket: str
    access_key_id: str
    secret_access_key: str
    poll_interval: float
    batch_size: int
    max_rows: int

    def conninfo(self) -> dict[str, object]:
        return {
            "host": self.pg_host,
            "port": self.pg_port,
            "user": self.pg_user,
            "password": self.pg_password,
            "dbname": self.pg_db,
            "sslmode": self.pg_sslmode,
            "connect_timeout": 10,
            "application_name": "baseline-stats-worker",
        }

    def summary(self) -> str:
        return (
            f"postgres={self.pg_host}:{self.pg_port}/{self.pg_db} user={self.pg_user} "
            f"sslmode={self.pg_sslmode} bucket={self.bucket} region={self.s3_region} "
            f"endpoint={self.s3_endpoint or '(aws default)'} poll_interval={self.poll_interval:g}s "
            f"batch_size={self.batch_size} max_rows={self.max_rows}"
        )


def load(env: Mapping[str, str] | Callable[[str], str | None]) -> Config:
    get_raw = env.get if isinstance(env, Mapping) else env
    errs: list[str] = []

    def get(key: str, default: str = "") -> str:
        v = (get_raw(key) or "").strip()
        return v if v else default

    def integer(key: str, default: int, lo: int, hi: int) -> int:
        raw = get(key)
        if not raw:
            return default
        try:
            n = int(raw)
        except ValueError:
            errs.append(f"{key}: {raw!r} is not an integer")
            return default
        if not lo <= n <= hi:
            errs.append(f"{key}: {n} is out of range [{lo}, {hi}]")
        return n

    def seconds(key: str, default: float, lo: float, hi: float) -> float:
        raw = get(key)
        if not raw:
            return default
        m = re.fullmatch(r"(\d+(?:\.\d+)?)(ms|s|m)", raw)
        if not m:
            errs.append(f"{key}: {raw!r} is not a duration (e.g. 500ms, 30s, 5m)")
            return default
        v = float(m.group(1)) * {"ms": 0.001, "s": 1.0, "m": 60.0}[m.group(2)]
        if not lo <= v <= hi:
            errs.append(f"{key}: {raw} is out of range [{lo:g}s, {hi:g}s]")
        return v

    sslmode = get("POSTGRES_SSLMODE", "prefer")
    if sslmode not in _SSLMODES:
        errs.append(f"POSTGRES_SSLMODE: {sslmode!r} is not a libpq sslmode")

    endpoint = get("ARCHIVE_S3_ENDPOINT")
    if endpoint:
        u = urlsplit(endpoint)
        if u.scheme not in ("http", "https"):
            errs.append("ARCHIVE_S3_ENDPOINT: scheme must be http or https")
        elif u.username or u.password:
            errs.append("ARCHIVE_S3_ENDPOINT: must not contain user info")
        elif not u.hostname:
            errs.append("ARCHIVE_S3_ENDPOINT: missing host")
        elif u.path not in ("", "/") or u.query or u.fragment:
            errs.append("ARCHIVE_S3_ENDPOINT: must not contain a path, query or fragment")
        else:
            endpoint = f"{u.scheme}://{u.netloc}"

    bucket = get("ARCHIVE_BUCKET", "fddp-raw-predictions")
    if not _BUCKET.match(bucket) or ".." in bucket or _IPV4.match(bucket):
        errs.append(f"ARCHIVE_BUCKET: {bucket!r} is not a valid S3 bucket name")

    cfg = Config(
        pg_host=get("POSTGRES_HOST", "localhost"),
        pg_port=integer("POSTGRES_PORT", 5432, 1, 65535),
        pg_user=get("POSTGRES_USER", "fddp_baseline_stats"),
        pg_password=get_raw("POSTGRES_PASSWORD") or "",
        pg_db=get("POSTGRES_DB", "fddp"),
        pg_sslmode=sslmode,
        s3_endpoint=endpoint,
        s3_region=get("ARCHIVE_S3_REGION", "us-east-1"),
        bucket=bucket,
        access_key_id=get("ARCHIVE_S3_ACCESS_KEY_ID"),
        secret_access_key=get("ARCHIVE_S3_SECRET_ACCESS_KEY"),
        poll_interval=seconds("STATS_POLL_INTERVAL", 30.0, 1.0, 3600.0),
        batch_size=integer("STATS_BATCH_SIZE", 20, 1, 100),
        max_rows=integer("STATS_MAX_ROWS", MAX_ROWS, 1, MAX_ROWS),
    )
    if not cfg.pg_password:
        errs.append("POSTGRES_PASSWORD: required")
    if not cfg.access_key_id:
        errs.append("ARCHIVE_S3_ACCESS_KEY_ID: required")
    if not cfg.secret_access_key:
        errs.append("ARCHIVE_S3_SECRET_ACCESS_KEY: required")
    if errs:
        raise ConfigError("invalid configuration: " + "; ".join(errs))
    return cfg
