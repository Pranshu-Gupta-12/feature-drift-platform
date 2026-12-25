# sdks/python-sdk

The Python library of the platform (Task 46,
[ADR-0038](../../docs/architecture/ADR-0038-python-library.md); EDD FR-13). It sends a
model's predictions, and later their correct answers, from the program that runs the
model. It needs Python 3.11 or newer and no other package.

## Installation

```bash
pip install "git+https://github.com/Pranshu-Gupta-12/feature-drift-platform#subdirectory=sdks/python-sdk"
```

It is not on PyPI. A package of the same name there is not this one.

## Use

On the Settings page, create an API key with the permission **Send data** and set the
environment variable `FDDP_API_KEY` to it. The page also shows this example with the
two IDs filled in.

```python
from fddp import Client

client = Client(url="https://your-site", model_id="...", version_id="...")

receipt = client.send(features={"amount": 120.0}, prediction={"is_fraud": False})

# later, when the correct answer is known
client.send_outcome(receipt, {"is_fraud": True})
```

Create one client per model version when the program starts, and keep it. Several
threads may use it at once. If the correct answer is already known, send it along:
`client.send(..., outcome={"is_fraud": True})`.

### Without waiting

```python
pending = client.send_in_background(features={"amount": 120.0}, prediction={"is_fraud": False})
receipt = pending.result()  # only where the receipt is needed
```

The call returns at once and never raises an error. A problem is written to the log
named `fddp`. What still waits is sent when the client is closed (`client.close()`, or
`with Client(...) as client:`) or the program ends.

### Async code

```python
from fddp import AsyncClient

async with AsyncClient(url="https://your-site", model_id="...", version_id="...") as client:
    receipt = await client.send(features={"amount": 120.0}, prediction={"is_fraud": False})
```

### A file

```python
result = client.upload_file("predictions.csv")
print(result.accepted, result.rejected, result.problems)
```

CSV or Parquet, by default at most 100 MB and 1,000,000 rows. The columns are named
`features.<name>`, `prediction.<name>` and, for the correct answers,
`ground_truth.<name>`.

## Errors

| Error | Meaning |
|---|---|
| `InvalidData` | The data does not fit the version; `problems` names each problem, such as "amount must be a number, not text" |
| `NotAllowed` | The API key was refused |
| `NotFound` | The workspace has no such model version |
| `Unavailable` | The site could not be reached or stayed busy, also after trying again |
| `FddpError` | Any of these, and every other problem |

## Good to know

- By default the site takes about 200 predictions a second per API key. The library
  waits when it is asked to; for more, upload files.
- A request is tried again for 30 seconds (`retry_for`). If the connection breaks after
  the site stored a prediction but before it answered, that prediction is counted
  twice.
- At most 10,000 predictions wait in the background. When the site is away for longer,
  further ones are refused and logged.
- It does not use a proxy server.

## Tests

```bash
pip install pytest ruff
pytest
ruff check .
```

The tests use a small web server on the same computer. In the demo, the acceptance
test installs the library and sends through the real gateway.
