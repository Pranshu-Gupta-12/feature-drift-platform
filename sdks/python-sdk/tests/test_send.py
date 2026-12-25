import pytest
from conftest import KEY, MODEL, RECEIPT, VERSION

from fddp import Client, FddpError, InvalidData, NotAllowed, NotFound


def test_a_prediction_is_sent_and_its_receipt_returned(site, client):
    receipt = client.send(features={"amount": 120.0}, prediction={"is_fraud": False})

    assert receipt == RECEIPT
    r = site.requests[0]
    assert (r.method, r.path) == ("POST", "/v1/predictions")
    assert (r.headers["X-Api-Key"], r.headers["Content-Type"]) == (KEY, "application/json")
    assert site.json() == {
        "model_id": MODEL,
        "model_version_id": VERSION,
        "events": [{"features": {"amount": 120.0}, "prediction": {"is_fraud": False}}],
    }


def test_the_correct_answer_can_go_along(site, client):
    client.send(features={"a": 1}, prediction={"y": True}, outcome={"y": False})
    assert site.json()["events"][0]["ground_truth"] == {"y": False}


def test_the_correct_answer_can_be_sent_later(site, client):
    receipt = client.send(features={"a": 1}, prediction={"y": True})
    assert client.send_outcome(receipt, {"y": False}) is None
    assert site.requests[-1].path == "/v1/ground-truth"
    assert site.json() == {
        "model_id": MODEL,
        "model_version_id": VERSION,
        "event_id": RECEIPT,
        "labels": {"y": False},
    }


def test_one_connection_serves_many_predictions(site, client):
    for _ in range(5):
        client.send(features={"a": 1}, prediction={"y": 1})
    assert (len(site.requests), site.connections) == (5, 1)


class Array:
    """Stands in for NumPy, pandas and PyTorch values, which all offer tolist()."""

    def __init__(self, value):
        self.value = value

    def tolist(self):
        return self.value


def test_values_of_the_usual_libraries_are_sent_as_plain_ones(site, client):
    client.send(
        features={"amount": Array(1.5), "vector": Array([1.0, 2.0]), "pair": (1, 2)},
        prediction={"y": Array(True)},
    )
    event = site.json()["events"][0]
    assert event["features"] == {"amount": 1.5, "vector": [1.0, 2.0], "pair": [1, 2]}
    assert event["prediction"] == {"y": True}


@pytest.mark.parametrize(
    ("value", "says"),
    [
        (None, "amount must not be empty"),
        ([], "amount must contain at least one number"),
        (float("nan"), "amount must be a finite number"),
        (float("inf"), "amount must be a finite number"),
        (Array([1.0, float("nan")]), "amount must contain finite numbers only"),
        (object(), "amount cannot be sent (object); use a number, text, true or false, or a list"),
    ],
)
def test_what_cannot_be_sent_is_said_before_sending(site, client, value, says):
    with pytest.raises(InvalidData) as e:
        client.send(features={"amount": value}, prediction={"y": 1})
    assert says in str(e.value)
    assert site.requests == []


def test_a_bare_value_is_answered_with_the_right_form(site, client):
    with pytest.raises(InvalidData, match="by name"):
        client.send(features={"amount": 1}, prediction=0.87)


def test_every_problem_is_named_in_plain_words(site, client):
    site.answers = [
        (
            400,
            {
                "errors": [
                    {
                        "field": "events[0].features.amount",
                        "message": "expected number, got string",
                    },
                    {
                        "field": "events[0].features.colour",
                        "message": "is not declared in the model version's schema",
                    },
                    {
                        "field": "events[0].features.country",
                        "message": "is required by the model version's schema",
                    },
                    {
                        "field": "events[0].prediction.score",
                        "message": "is not declared in the model version's schema",
                    },
                ]
            },
        )
    ]
    with pytest.raises(InvalidData) as e:
        client.send(features={"amount": "12"}, prediction={"score": 1})
    assert e.value.problems == [
        "amount must be a number, not text",
        "colour is not an input of this version",
        "country is missing",
        "score is not an output of this version",
    ]
    assert str(e.value) == "; ".join(e.value.problems)


@pytest.mark.parametrize(
    ("field", "message", "says"),
    [
        (
            "events[0].prediction",
            "must contain at least one value",
            "prediction must contain at least one value",
        ),
        (
            "body",
            "request body exceeds the 1048576-byte limit",
            "The prediction is too large: more than 1 MB.",
        ),
    ],
)
def test_problems_of_the_whole_are_in_plain_words_too(site, client, field, message, says):
    site.answers = [(400, {"errors": [{"field": field, "message": message}]})]
    with pytest.raises(InvalidData) as e:
        client.send(features={"a": 1}, prediction={})
    assert str(e.value) == says


@pytest.mark.parametrize(
    ("answer", "error", "says"),
    [
        ((401, {"error": "unauthorized"}), NotAllowed, "The API key was not accepted"),
        ((403, {"error": "forbidden"}), NotAllowed, 'permission "Send data"'),
        ((404, {"error": "model version not found"}), NotFound, "Check model_id and version_id"),
        ((413, b"Payload Too Large"), InvalidData, "more than 1 MB"),
        ((200, b"<html>"), FddpError, "Check the address"),
        ((301, b"", {"Location": "https://elsewhere.example/"}), FddpError, "Check the address"),
        ((500, {"error": "internal error"}), FddpError, "HTTP 500"),
        (
            (
                400,
                {
                    "errors": [
                        {
                            "field": "model_version_id",
                            "message": "model version is deprecated and no longer accepts "
                            "predictions",
                        }
                    ]
                },
            ),
            InvalidData,
            "Model version is deprecated and no longer accepts predictions",
        ),
    ],
)
def test_refusals_say_what_to_do(site, client, answer, error, says):
    site.answers = [answer]
    with pytest.raises(error) as e:
        client.send(features={"a": 1}, prediction={"y": 1})
    assert says in str(e.value)
    assert len(site.requests) == 1


def test_a_receipt_that_is_none_is_refused_before_sending(site, client):
    with pytest.raises(InvalidData, match="receipt"):
        client.send_outcome("not-a-receipt", {"y": 1})
    assert site.requests == []


def make(url="https://site.example", model_id=MODEL, version_id=VERSION):
    return Client(url=url, model_id=model_id, version_id=version_id)


def test_the_key_comes_from_the_environment_and_is_never_shown(site, monkeypatch):
    site.answers = [(401, {"error": f"unauthorized {KEY}"})]
    c = make(site.url)
    with pytest.raises(NotAllowed) as e:
        c.send(features={"a": 1}, prediction={"y": 1})
    assert KEY not in f"{e.value!s} {e.value!r} {c!r}"

    monkeypatch.setenv("FDDP_API_KEY", "two\nlines-of-secret")
    with pytest.raises(FddpError) as e:
        make()
    assert "FDDP_API_KEY" in str(e.value) and "secret" not in str(e.value)

    monkeypatch.delenv("FDDP_API_KEY")
    with pytest.raises(FddpError, match="FDDP_API_KEY"):
        make()


def test_a_line_end_after_the_key_does_not_matter(site, monkeypatch):
    monkeypatch.setenv("FDDP_API_KEY", KEY + "\r\n")
    make(site.url).send(features={"a": 1}, prediction={"y": 1})
    assert site.requests[0].headers["X-Api-Key"] == KEY


@pytest.mark.parametrize("url", ["http://site.example", "site.example", "ftp://site.example", ""])
def test_the_key_is_sent_encrypted_or_to_this_computer_only(site, url):
    with pytest.raises(FddpError, match="https://"):
        make(url)


@pytest.mark.parametrize("end", ["/", "/v1", "/v1/"])
def test_the_address_may_be_copied_with_its_end(site, end):
    make(site.url + end).send(features={"a": 1}, prediction={"y": 1})
    assert site.requests[0].path == "/v1/predictions"


def test_wrong_ids_are_noticed_at_once(site):
    with pytest.raises(FddpError, match="model_id"):
        make(model_id="...")
    with pytest.raises(FddpError, match="version_id"):
        make(version_id="v1")
