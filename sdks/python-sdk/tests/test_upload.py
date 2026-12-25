import asyncio

import pytest
from conftest import KEY, MODEL, VERSION

from fddp import AsyncClient, FddpError, InvalidData, Unavailable

JOB = "2b6f0cc9-04d1-4c33-8f0e-1b2c3d4e5f60"
POINTER = "s3://fddp-batch-uploads/uploads/tenant/file.csv"
ROWS = b"features.amount,prediction.is_fraud\n120.5,false\nmany,true\n"


def state(status, accepted=0, rejected=0, errors=(), code=None):
    return 200, {
        "batch_job_id": JOB,
        "status": status,
        "rows_accepted": accepted,
        "rows_rejected": rejected,
        "errors": list(errors),
        "error_code": code,
    }


@pytest.fixture
def rows(tmp_path):
    path = tmp_path / "rows.csv"
    path.write_bytes(ROWS)
    return path


def answers(site, *states):
    link = f"{site.url}/bucket/uploads/file.csv?X-Amz-Signature=abc"
    return [
        (201, {"pointer": POINTER, "upload_url": link, "expires_at": "2026-12-25T10:00:00Z"}),
        (200, b""),
        (202, {"batch_job_id": JOB}),
        *states,
    ]


WRONG_ROW = {"row": 2, "field": "features.amount", "message": "expected number"}
DONE = state("completed", 1, 1, [WRONG_ROW])


def test_a_file_is_stored_registered_and_awaited(site, client, rows, clock):
    site.answers = answers(site, state("pending"), state("running"), DONE)
    done = client.upload_file(rows)

    assert (done.accepted, done.rejected) == (1, 1)
    assert done.problems == ["Row 2: amount must be a number"]
    ask, put, register, *polls = site.requests
    assert (ask.path, site.json(0)) == (
        "/v1/predictions/batch-upload/files",
        {"format": "csv", "size_bytes": len(ROWS)},
    )
    assert (put.method, put.path) == ("PUT", "/bucket/uploads/file.csv?X-Amz-Signature=abc")
    assert put.body == ROWS
    assert (register.path, site.json(2)) == (
        "/v1/predictions/batch-upload",
        {"model_id": MODEL, "model_version_id": VERSION, "pointer": POINTER},
    )
    assert [(p.method, p.path) for p in polls] == [
        ("GET", f"/v1/predictions/batch-upload/{JOB}")
    ] * 3
    assert len(clock.waits) == 2


def test_the_key_goes_to_the_site_only(site, client, rows, clock):
    site.answers = answers(site, DONE)
    client.upload_file(str(rows))
    assert [r.headers["X-Api-Key"] for r in site.requests] == [KEY, None, KEY, KEY]


def test_a_broken_off_transfer_starts_from_the_beginning(site, client, rows, clock):
    link, put, *rest = answers(site, DONE)
    site.answers = [link, "hang up", (503, b"SlowDown"), put, *rest]
    client.upload_file(rows)
    assert [r.body for r in site.requests if r.method == "PUT"] == [ROWS] * 3


def test_an_unusable_file_is_explained(site, client, rows, clock):
    problems = [
        {
            "row": None,
            "field": "features.country",
            "message": "column is required by the model version's schema",
        },
        {
            "row": None,
            "field": "features.colour",
            "message": "is not declared in the model version's schema",
        },
    ]
    site.answers = answers(site, state("failed", 0, 0, problems, "invalid_columns"))
    with pytest.raises(InvalidData) as e:
        client.upload_file(rows)
    assert e.value.problems == [
        "The column features.country is missing",
        "colour is not an input of this version",
    ]


def test_rows_accepted_before_a_failure_are_told(site, client, rows, clock):
    damaged = {"row": None, "field": "file", "message": "the file is damaged"}
    site.answers = answers(site, state("failed", 500, 0, [damaged], "unreadable_file"))
    with pytest.raises(InvalidData) as e:
        client.upload_file(rows)
    assert e.value.problems == ["The file is damaged", "500 rows had already been accepted"]

    site.answers = answers(site, state("failed", 0, 0, [], "worker_lost"))
    with pytest.raises(FddpError, match="could not finish the file"):
        client.upload_file(rows)


def test_a_file_that_cannot_work_is_not_sent(site, client, tmp_path):
    (tmp_path / "rows.xlsx").write_bytes(b"x")
    (tmp_path / "empty.csv").write_bytes(b"")
    with pytest.raises(InvalidData, match=r"\.csv or \.parquet"):
        client.upload_file(tmp_path / "rows.xlsx")
    with pytest.raises(InvalidData, match="empty"):
        client.upload_file(tmp_path / "empty.csv")
    with pytest.raises(FileNotFoundError):
        client.upload_file(tmp_path / "missing.csv")
    assert site.requests == []


def test_limits_of_the_site_are_explained(site, client, rows, clock):
    too_large = {"field": "size_bytes", "message": "size_bytes must be from 1 to 104857600"}
    site.answers = [(400, {"errors": [too_large]})]
    with pytest.raises(InvalidData, match="The file is too large: at most 100 MB"):
        client.upload_file(rows)
    site.answers = [(503, {"error": "batch upload is not enabled"})]
    with pytest.raises(FddpError, match="does not accept files"):
        client.upload_file(rows)
    assert (len(site.requests), clock.waits) == (2, [])


def test_a_refused_transfer_is_an_error(site, client, rows, clock):
    link, *_ = answers(site)
    site.answers = [link, (403, b"<Error><Code>AccessDenied</Code></Error>")]
    with pytest.raises(FddpError, match=r"could not be stored \(HTTP 403\)"):
        client.upload_file(rows)


def test_waiting_survives_an_outage_and_ends_at_the_chosen_time(site, client, rows, clock):
    away = [(503, {"error": "batch upload is unavailable; retry later"})] * 12
    site.answers = answers(site, *away, DONE)
    assert client.upload_file(rows).accepted == 1

    site.answers, site.usual = answers(site), state("pending")
    with pytest.raises(Unavailable, match="received the file but has not finished"):
        client.upload_file(rows, wait_for=60)


def test_async_code_can_upload_too(site, rows, monkeypatch):
    from fddp import _client

    monkeypatch.setattr(_client, "POLL", 0.01)
    site.answers = answers(site, state("running"), DONE)

    async def main():
        async with AsyncClient(url=site.url, model_id=MODEL, version_id=VERSION) as client:
            return await client.upload_file(rows)

    assert asyncio.run(main()).accepted == 1


def test_a_link_that_is_not_encrypted_is_refused(site, client, rows, clock):
    site.answers = [
        (201, {"pointer": POINTER, "upload_url": "http://store.example/x", "expires_at": ""})
    ]
    with pytest.raises(FddpError, match="not encrypted"):
        client.upload_file(rows)
