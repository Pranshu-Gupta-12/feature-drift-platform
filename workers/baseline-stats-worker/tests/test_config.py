import pytest

from baseline_stats_worker.config import ConfigError, load

BASE = {
    "POSTGRES_PASSWORD": "pw-secret",
    "ARCHIVE_S3_ACCESS_KEY_ID": "AKIA-secret",
    "ARCHIVE_S3_SECRET_ACCESS_KEY": "sk-secret",
}


def test_defaults():
    c = load(BASE)
    assert (c.pg_user, c.pg_db, c.bucket, c.max_rows, c.batch_size, c.poll_interval) == (
        "fddp_baseline_stats", "fddp", "fddp-raw-predictions", 1_000_000, 20, 30.0)


def test_summary_never_contains_credentials():
    s = load({**BASE, "ARCHIVE_S3_ENDPOINT": "http://localhost:9000"}).summary()
    assert "secret" not in s and "localhost:9000" in s


@pytest.mark.parametrize("env,msg", [
    ({"STATS_MAX_ROWS": "1000001"}, "STATS_MAX_ROWS"),
    ({"STATS_MAX_ROWS": "0"}, "STATS_MAX_ROWS"),
    ({"STATS_BATCH_SIZE": "x"}, "STATS_BATCH_SIZE"),
    ({"STATS_POLL_INTERVAL": "10"}, "STATS_POLL_INTERVAL"),
    ({"ARCHIVE_S3_ENDPOINT": "http://user:pw@minio:9000"}, "user info"),
    ({"ARCHIVE_S3_ENDPOINT": "ftp://minio"}, "scheme"),
    ({"ARCHIVE_BUCKET": "Bad_Bucket"}, "ARCHIVE_BUCKET"),
    ({"POSTGRES_SSLMODE": "maybe"}, "POSTGRES_SSLMODE"),
])
def test_invalid(env, msg):
    with pytest.raises(ConfigError, match=msg) as e:
        load({**BASE, **env})
    assert "secret" not in str(e.value)


def test_missing_secrets_all_reported():
    with pytest.raises(ConfigError) as e:
        load({})
    for k in ("POSTGRES_PASSWORD", "ARCHIVE_S3_ACCESS_KEY_ID", "ARCHIVE_S3_SECRET_ACCESS_KEY"):
        assert k in str(e.value)
