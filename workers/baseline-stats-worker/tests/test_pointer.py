"""reference_pointer → archive prefix: tenant isolation rules."""

import pytest
from helpers import BUCKET, OTHER_TENANT, TENANT

from baseline_stats_worker.pointer import resolve
from baseline_stats_worker.stats import StatsError


def test_tenant_folder():
    p = resolve(f"s3://{BUCKET}/tenant_id={TENANT}/", TENANT, BUCKET)
    assert (p.bucket, p.key) == (BUCKET, f"tenant_id={TENANT}/")


def test_tenant_segment_without_slash_is_a_folder():
    assert resolve(f"s3://{BUCKET}/tenant_id={TENANT}", TENANT, BUCKET).key == f"tenant_id={TENANT}/"


def test_date_folder_gets_a_trailing_slash():
    p = resolve(f"s3://{BUCKET}/tenant_id={TENANT}/date=2026-12-01", TENANT, BUCKET)
    assert p.key == f"tenant_id={TENANT}/date=2026-12-01/"


def test_single_object():
    key = f"tenant_id={TENANT}/date=2026-12-01/predictions.raw-p00000-1-2.parquet"
    assert resolve(f"s3://{BUCKET}/{key}", TENANT, BUCKET).key == key


def test_upper_case_tenant_is_canonicalised():
    p = resolve(f"s3://{BUCKET}/tenant_id={TENANT.upper()}/", TENANT.upper(), BUCKET)
    assert p.key == f"tenant_id={TENANT}/"


@pytest.mark.parametrize("pointer", [
    f"s3://{BUCKET}/tenant_id={OTHER_TENANT}/",            # another tenant
    f"s3://{BUCKET}/",                                      # the whole bucket
    f"s3://{BUCKET}/date=2026-12-01/",                      # no tenant segment
    f"s3://{BUCKET}/x/tenant_id={TENANT}/",                 # tenant segment not first
    f"s3://{BUCKET}/tenant_id={TENANT}/../tenant_id={OTHER_TENANT}/",
    f"s3://{BUCKET}/tenant_id={TENANT}//date=2026-12-01/",
    f"s3://{BUCKET}/tenant_id={TENANT}/%2e%2e/",
    f"s3://{BUCKET}/tenant_id={TENANT}x/",
    f"s3://other-bucket/tenant_id={TENANT}/",               # not the archive bucket
    f"gs://{BUCKET}/tenant_id={TENANT}/",
    "",
    None,
])
def test_rejected(pointer):
    with pytest.raises(StatsError):
        resolve(pointer, TENANT, BUCKET)


def test_non_uuid_tenant_is_rejected():
    with pytest.raises(StatsError):
        resolve(f"s3://{BUCKET}/tenant_id=abc/", "abc", BUCKET)
