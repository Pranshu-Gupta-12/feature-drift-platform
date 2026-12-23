"""PgStore against a real PostgreSQL with every migration applied (0001-0022).

Skipped unless TEST_POSTGRES_OWNER_DSN names the migration-owner (superuser)
connection, as for the Go suites. The store connects as the real
fddp_baseline_stats role (via SET ROLE at connection start), so grants, RLS
and the SECURITY DEFINER function are exercised for real.
"""

import json
import os
import uuid
from datetime import timedelta

import pytest

psycopg = pytest.importorskip("psycopg")

from helpers import BUCKET, FEATURE_SCHEMA, sample_rows, write_archive  # noqa: E402
from pyarrow import fs as pafs  # noqa: E402

from baseline_stats_worker.archive import ArchiveReader  # noqa: E402
from baseline_stats_worker.db import PgStore, RollingWindow, TransientDBError  # noqa: E402
from baseline_stats_worker.worker import Worker  # noqa: E402

DSN = os.environ.get("TEST_POSTGRES_OWNER_DSN")
pytestmark = pytest.mark.skipif(not DSN, reason="TEST_POSTGRES_OWNER_DSN not set")


@pytest.fixture
def db():
    conn = psycopg.connect(DSN, autocommit=True)
    made = []

    def tenant(status="active"):
        t = str(uuid.uuid4())
        conn.execute("INSERT INTO tenants (id, name, tier, region, status) VALUES (%s, %s, 'free', 'eu', %s)",
                     (t, "stats-" + t[:8], status))
        made.append(t)
        m, v = str(uuid.uuid4()), str(uuid.uuid4())
        conn.execute("INSERT INTO models (id, tenant_id, name) VALUES (%s, %s, 'm')", (m, t))
        conn.execute("INSERT INTO model_versions"
                     " (id, model_id, tenant_id, version_label, feature_schema, status)"
                     " VALUES (%s, %s, %s, 'v1', %s, 'active')", (v, m, t, json.dumps(FEATURE_SCHEMA)))
        return t, v

    def baseline(t, v, pointer, stats=None):
        b = str(uuid.uuid4())
        conn.execute("INSERT INTO baselines"
                     " (id, model_version_id, tenant_id, type, reference_pointer, computed_stats)"
                     " VALUES (%s, %s, %s, 'static', %s, %s)", (b, v, t, pointer, stats))
        return b

    def status(b):
        return conn.execute("SELECT stats_status, stats_error, stats_skipped, computed_stats IS NOT NULL"
                            " FROM baselines WHERE id = %s", (b,)).fetchone()

    yield conn, tenant, baseline, status
    for t in made:
        conn.execute("DELETE FROM baselines WHERE tenant_id = %s", (t,))
        conn.execute("DELETE FROM model_versions WHERE tenant_id = %s", (t,))
        conn.execute("DELETE FROM models WHERE tenant_id = %s", (t,))
        conn.execute("DELETE FROM tenants WHERE id = %s", (t,))
    conn.close()


def make_store():
    return PgStore({"conninfo": DSN, "options": "-c role=fddp_baseline_stats"})


def test_role_is_least_privilege(db):
    conn = db[0]
    def q(sql):
        return conn.execute(sql).fetchone()[0]

    role = "'fddp_baseline_stats'"
    assert q(f"SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname={role}") is False
    assert q(f"SELECT has_table_privilege({role},'baselines','INSERT')") is False
    assert q(f"SELECT has_table_privilege({role},'baselines','DELETE')") is False
    assert q(f"SELECT has_column_privilege({role},'baselines','reference_pointer','UPDATE')") is False
    assert q(f"SELECT has_table_privilege({role},'tenants','SELECT')") is False
    # Task 30 (0031): no table or column privilege at all, only the functions.
    assert q(f"SELECT has_any_column_privilege({role},'baselines','SELECT, UPDATE')") is False
    assert q(f"SELECT has_any_column_privilege({role},'model_versions','SELECT')") is False
    for f in ("baseline_stats_schema(uuid, uuid)", "baseline_stats_done(uuid, uuid, jsonb, jsonb)",
              "baseline_stats_failed(uuid, uuid, text)", "rolling_baselines_pending(integer)",
              "rolling_baseline_schema(uuid, uuid)",
              "rolling_baseline_done(uuid, uuid, date, integer, jsonb, jsonb)",
              "rolling_baseline_failed(uuid, uuid, date, text)"):
        assert q(f"SELECT has_function_privilege({role},'{f}','EXECUTE')") is True
    fn = "'list_baselines_pending_stats(integer)'"
    assert q(f"SELECT has_function_privilege('fddp_app',{fn},'EXECUTE')") is False
    assert q(f"SELECT has_function_privilege({role},'list_retention_policies()','EXECUTE')") is False


def test_pending_listing_and_ready_write(db, tmp_path):
    conn, tenant, baseline, status = db
    t, v = tenant()
    write_archive(str(tmp_path), f"tenant_id={t}/date=2026-12-01/a.parquet",
                  [dict(r, tenant_id=t, model_version_id=v) for r in sample_rows(200)])
    b = baseline(t, v, f"s3://{BUCKET}/tenant_id={t}/")
    s = make_store()
    try:
        assert b in {p.baseline_id for p in s.list_pending(100)}
        reader = ArchiveReader(pafs.SubTreeFileSystem(str(tmp_path), pafs.LocalFileSystem()))
        w = Worker(s, reader, BUCKET, batch_size=100, max_rows=1_000_000)
        p = next(p for p in s.list_pending(100) if p.baseline_id == b)
        assert w.process(p) == "ready"
        st, err, skipped, has_stats = status(b)
        assert (st, err, has_stats) == ("ready", None, True)
        assert skipped == {"embedding": "unsupported type: number-array"}
        assert b not in {p.baseline_id for p in s.list_pending(100)}
        assert w.process(p) == "gone"  # never recomputed
    finally:
        s.close()


def test_suspended_tenants_and_ready_rows_are_not_listed(db):
    conn, tenant, baseline, status = db
    t, v = tenant(status="suspended")
    b1 = baseline(t, v, "s3://x/y")
    t2, v2 = tenant()
    b2 = baseline(t2, v2, "s3://x/y", stats=json.dumps({"format_version": 1, "features": {}}))
    assert status(b2)[0] == "ready"  # trigger: writing computed_stats marks it ready
    s = make_store()
    try:
        ids = {p.baseline_id for p in s.list_pending(100)}
        assert b1 not in ids and b2 not in ids
    finally:
        s.close()


def test_rolling_lifecycle(db, tmp_path):
    """Task 39B (0040): first window, refresh in place, forward only, failures."""
    conn, tenant, _, status = db
    t, v = tenant()
    today = conn.execute("SELECT (now() AT TIME ZONE 'UTC')::date").fetchone()[0]
    ago = [today - timedelta(days=k) for k in range(12)]
    for k in range(1, 12):
        write_archive(str(tmp_path), f"tenant_id={t}/date={ago[k]}/a.parquet",
                      [dict(r, tenant_id=t, model_version_id=v, kafka_offset=r["kafka_offset"] + 1000 * k)
                       for r in sample_rows(50, seed=k)])
    b = str(uuid.uuid4())
    conn.execute("INSERT INTO baselines (id, model_version_id, tenant_id, type, rolling_days)"
                 " VALUES (%s, %s, %s, 'rolling', 7)", (b, v, t))

    def cols():
        return conn.execute("SELECT stats_status, window_from, window_to, window_data_days, refresh_day,"
                            " refresh_error, md5(computed_stats::text)"
                            " FROM baselines WHERE id = %s", (b,)).fetchone()

    def due_for(day):
        conn.execute("SELECT rolling_baselines_due(%s)", (day,))
        return next((w for w in s.list_rolling(100) if w.baseline_id == b), None)

    s = make_store()
    try:
        assert b not in {p.baseline_id for p in s.list_pending(100)}
        w = next(w for w in s.list_rolling(100) if w.baseline_id == b)
        assert (w.first, w.last) == (ago[7], ago[1])
        # refresh in place: store an earlier window first, as an earlier night would have
        assert conn.execute("SELECT rolling_baseline_done(%s, %s, %s, 7, '{\"old\": {}}', NULL)",
                            (t, b, ago[3])).fetchone()[0]
        assert cols()[:5] == ("ready", ago[9], ago[3], 7, None)
        old = cols()[6]
        assert due_for(ago[3]) is None and due_for(today) is None  # nothing older, never today
        w = due_for(ago[2])
        assert (w.first, w.last) == (ago[8], ago[2]) and cols()[6] == old  # still in use while due
        reader = ArchiveReader(pafs.SubTreeFileSystem(str(tmp_path), pafs.LocalFileSystem()))
        worker = Worker(s, reader, BUCKET, batch_size=100, max_rows=1_000_000)
        newer = due_for(ago[1])
        assert worker.process_rolling(w) == "gone" and cols()[6] == old  # the older window lost its turn
        assert worker.process_rolling(newer) == "ready"
        assert cols()[:6] == ("ready", ago[7], ago[1], 7, None, None) and cols()[6] != old
        # a failed refresh keeps the statistics
        conn.execute("UPDATE baselines SET window_from = %s, window_to = %s WHERE id = %s",
                     (ago[8], ago[2], b))
        kept = cols()[6]
        w = due_for(ago[1])
        assert s.rolling_failed(w, "no data") is True
        assert cols()[0] == "ready" and cols()[4:] == (None, "no data", kept)
        # another tenant's id reaches nothing
        other, _ = tenant()
        forged = RollingWindow(other, b, v, w.first, w.last)
        assert s.rolling_schema(forged) is None and s.rolling_failed(forged, "x") is False
    finally:
        s.close()


def test_rolling_first_window_failure_is_tried_again(db):
    conn, tenant, _, status = db
    t, v = tenant()
    yesterday = conn.execute("SELECT (now() AT TIME ZONE 'UTC')::date - 1").fetchone()[0]
    b = str(uuid.uuid4())
    conn.execute("INSERT INTO baselines (id, model_version_id, tenant_id, type, rolling_days)"
                 " VALUES (%s, %s, %s, 'rolling', 30)", (b, v, t))
    s = make_store()
    try:
        w = next(w for w in s.list_rolling(100) if w.baseline_id == b)
        assert s.rolling_failed(w, "no data yet") is True
        assert status(b)[:2] == ("failed", "no data yet")
        assert b not in {w.baseline_id for w in s.list_rolling(100)}
        conn.execute("SELECT rolling_baselines_due(%s)", (yesterday,))
        assert status(b)[:2] == ("pending", None)
        assert b in {w.baseline_id for w in s.list_rolling(100)}
    finally:
        s.close()


def test_rls_blocks_writes_to_another_tenants_baseline(db):
    conn, tenant, baseline, status = db
    t1, v1 = tenant()
    t2, _ = tenant()
    b = baseline(t1, v1, "s3://x/y")
    s = make_store()
    try:
        forged = type("P", (), {"tenant_id": t2, "baseline_id": b, "model_version_id": v1,
                                "reference_pointer": None})()
        assert s.mark_failed(forged, "x") is False
        assert s.feature_schema(forged) is None
        assert status(b)[0] == "pending"
    finally:
        s.close()


def test_failed_needs_an_error_and_ready_needs_stats(db):
    conn, tenant, baseline, status = db
    t, v = tenant()
    b = baseline(t, v, "s3://x/y")
    with pytest.raises(psycopg.errors.CheckViolation):
        conn.execute("UPDATE baselines SET stats_status='failed' WHERE id=%s", (b,))
    with pytest.raises(psycopg.errors.CheckViolation):
        conn.execute("UPDATE baselines SET stats_status='ready' WHERE id=%s", (b,))
    with pytest.raises(psycopg.errors.CheckViolation):
        conn.execute("UPDATE baselines SET stats_status='done' WHERE id=%s", (b,))


def test_unreachable_database_is_transient():
    s = PgStore({"host": "127.0.0.1", "port": 1, "user": "x", "password": "x", "dbname": "x",
                 "connect_timeout": 2})
    with pytest.raises(TransientDBError):
        s.list_pending(1)
