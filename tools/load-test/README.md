# load-test

Sends predictions to a running platform and measures how fast they are accepted
(Task 42, [ADR-0040](../../docs/architecture/ADR-0040-health-page.md)). It uses
Go's standard library only. Never point it at a platform that other people use.

## Results

Measured on 25 December 2026, on one GitHub machine with 4 processors and 16 GB of memory,
which ran the whole demo and the load test together.

| Question | Answer |
|---|---|
| Up to which speed are 99 of 100 predictions accepted within 150 ms? | 3000 a second |
| At which speed did it still keep up? | 4000 a second, the fastest one tried |
| How long until all 357000 predictions of this test were stored? | 63 seconds |
| One company sends 1600 a second, with a limit of 400. What gets in? | 418 a second |
| What does another company notice? 99 of 100 within | 4 ms before, 5 ms then; nothing refused |
| The drift worker stops for 63 seconds. What is lost? | Nothing |
| The queue stops for 30 seconds. What is lost? | Nothing that was accepted; for 37 seconds new predictions got an error |
| Predictions counted in the drift results, of all that were stored | 411525 of 411525 |

| Predictions a second | Accepted | Half within | 99 of 100 within |
|---|---|---|---|
| 50 | 1000 of 1000 | 3.1 ms | 10 ms |
| 100 | 2000 of 2000 | 2.6 ms | 5.1 ms |
| 200 | 4000 of 4000 | 1.7 ms | 110.6 ms |
| 300 | 6000 of 6000 | 1.8 ms | 3.2 ms |
| 400 | 8000 of 8000 | 1.7 ms | 4 ms |
| 600 | 12000 of 12000 | 1.6 ms | 4.4 ms |
| 800 | 16000 of 16000 | 1.7 ms | 5.7 ms |
| 1000 | 20000 of 20000 | 1.7 ms | 5.9 ms |
| 1300 | 26000 of 26000 | 2 ms | 8.3 ms |
| 1600 | 32000 of 32000 | 2.5 ms | 10.1 ms |
| 2000 | 40000 of 40000 | 3.5 ms | 19.5 ms |
| 2500 | 50000 of 50000 | 4.5 ms | 18.8 ms |
| 3000 | 60000 of 60000 | 5.8 ms | 56.2 ms |
| 4000 | 80000 of 80000 | 10.6 ms | 203.3 ms |

The first questions were measured with the gateway's speed limits raised, the rest with
its normal ones: 200 predictions a second per key and 400 per workspace
(`RATE_LIMIT_*` in [`apps/api-gateway`](../../apps/api-gateway/README.md)).

## Try it

Start the demo with the gateway's speed limits raised:

```bash
docker compose -f tools/local-dev-stack/docker-compose.demo.yml -f tools/load-test/limits.yml up
```

On the site, add a model, and on the Settings page create a key that may send data.
Write both into a file, `targets.json`:

```json
[
  {
    "key": "<API key>",
    "model_id": "<model ID>",
    "model_version_id": "<version ID>",
    "rows": [{ "features": { "amount": 120.5 }, "prediction": { "is_fraud": false } }]
  }
]
```

The rows are sent one by one, again and again; several targets take turns. The file
holds a key, so do not commit it.

```bash
cd tools/load-test
go run . steady -targets targets.json -rate 50 -for 30s
go run . speed -targets targets.json
```

| Command | What it does |
|---|---|
| `steady` | Sends at one speed (`-rate`, predictions a second) for a time (`-for`) |
| `speed` | Goes faster step by step (`-rates`, each for `-for`) until the platform breaks |

Both take `-site` (`http://localhost:8000` if left out) and `-log`, a file with one
line for every prediction: when it was due (Unix milliseconds), the status, the time
in milliseconds and the event ID. A key is in no output, log line or error.

## What the numbers mean

- **The speed does not depend on the answers.** The next prediction is sent when it is
  due, whether the last one was answered or not, as with many customers at once.
- **A prediction's time starts when it was due**, so waiting is never hidden.
- `within_goal`: the fastest speed up to which 99 of 100 predictions were accepted in
  under 150 ms (EDD §6) and at most 1 in 1,000 was not accepted.
- `top`: the fastest speed that did not break. It breaks when more than 1 in 100 is
  not accepted, or 99 of 100 take longer than a second.
- `refused`: over the gateway's speed limit (429). `failed`: any other answer than
  "accepted", or none within 15 seconds.

The program and the platform share one computer here, so the numbers are lower than
on servers of their own. They do not show that the platform takes the 100 million
predictions a day of EDD §6.

## Tests

`go test ./...` needs nothing else. The checks against the whole platform (a busy
company beside a quiet one, a stopped worker, a stopped queue) run on GitHub.
