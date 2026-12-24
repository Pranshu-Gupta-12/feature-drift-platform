# ADR-0035: Model repair

**Status:** **Accepted** (owner, 2026-12-25, T43-01); Task 43 is **complete**
(owner, 2026-12-25, T43-17) and `0042` is approved for deployment (T43-16).
Evidence: runs #73 and #74 (0 FAIL). The
owner chose way A on 2026-12-24 and approved the build the same day ("Save r75,
then build"); scope note `FDDP_Next\MODEL_REPAIR_SCOPE.md`.
**Date:** 2026-12-24
**Scope:** `apps/model-registry-service`, `workers/batch-worker` (a new command),
`packages/rbac-policy`, `packages/audit`, the contract and the generated client,
`apps/api-gateway` (routes), `apps/web-dashboard`, the demo, migration `0042`.
**Related:** ADR-0017 and ADR-0030 (`performance_spec`, true outcomes, rolling
baselines), ADR-0018 (background jobs), ADR-0020 (worker logins), ADR-0031 (drift
exports), ADR-0034 (the demo).

## Context

FDDP said that a model's data had changed. Its user still had to find out whether
that hurts and what to do. FDDP already keeps what is needed to answer both: the
inputs, the model's own answers and, where they are sent, the true outcomes.
EDD §37 names retraining as a future step.

FDDP never has the customer's model, so it cannot change it. It can build another
one from the same data, test both on the same rows, and let a person decide.

## Decision

**R1 — any model FDDP can score:** a yes or no, one of several groups, or a number,
as the version's `performance_spec` says. No name of a business field appears in
the feature. Inputs are numbers, text and true/false; a `number-array` input is
left out and listed.

**R2 — off until allowed:** training on stored data is a new use of it, and a
model file can hold traces of it. The table `training_settings` has no row by
default, which means no. An owner or admin turns it on
(`PATCH /v1/training-setting`); that is audited. It is checked when a repair is
asked for, when the worker claims it, and at every sign of life after that, so
turning it off also stops a running repair and keeps nothing of it.

**R3 — a job, not Temporal:** one repair is one step, so there is nothing to
resume half-way. The worker (`python -m batch_worker repair-worker`) claims it with
a lease and an attempt number, as drift exports do. One runs per workspace, three
may wait (429). A worker that was thought dead cannot finish. A repair lost by
three workers fails.

**R4 — a fair test:** only rows whose true answer is known, in order of time and
never shuffled: the oldest 60% teach, the next 20% tune, the newest 20% test, once.
Compared on those test rows:

| Candidate | What it is |
|---|---|
| Current model | its stored answers; it is not run again |
| Quick fix | another cut-off for a yes/no with a score, or a constant added to a number; none for groups |
| New model | scikit-learn's histogram gradient boosting |
| Simple guess | always the most common answer, or the middle value |

Better means that a 95% range from 1,000 resamplings of the test rows lies above
zero **and** that it beats the simple guess. Otherwise the result is "No better
model found", which is a normal outcome.

**R5 — what decides:** macro F1 for a yes/no and for groups, because accuracy looks
good for a model that never says yes when yes is rare; the mean absolute error for
a number. If the person enters what mistakes cost (a missed yes and a false yes, a
wrong group, one unit off), the cost per row decides instead. FDDP does not guess
costs.

**R6 — limits:** 1,000 rows with a known answer, from 5 different days (rows of one
uploaded file all carry the time of the upload); 50 test rows per group and at most
50 groups; 92 days per repair; the newest 200,000 rows. A text input keeps its 50
most frequent words; every other word counts as "other".

**R7 — the file:** ONNX, because loading a Python model file can run code. One input
per feature, 32-bit numbers. The worker runs the file on the test rows and compares
it with the trained model; one different answer fails the repair (`file_mismatch`).
A tuned cut-off is part of the file.

**R8 — kept as a row:** the file (at most 20 MiB) is a row in PostgreSQL behind the
same row-level security as its job, so no new bucket, login or S3 client is needed.
It is deleted after 30 days, or when the repair is rejected.

**R9 — a person decides:** nothing starts or is approved by itself. Approving adds
the next version with the same schemas and makes the file downloadable; the company
puts it into its own system. The page then asks for a 7-day rolling baseline, which
is ready after the first night with data of the new version. Two people approving
at once create one version. Owners, admins and ML engineers may start, decide and
download; viewers see results only. API keys have no access.

**R10 — quiet about data:** logs, error codes and audit events carry identifiers,
days, counts and the target's name, never values or costs. `onnxruntime` reports
its use (the computer, model names and hashes) to Microsoft by default; the worker
and its image switch that off (`ORT_DISABLE_TELEMETRY=1`). Whoever runs a
downloaded model with `onnxruntime` decides that for their own system.

## Limits

- Known answers can be one-sided: a refused loan never shows whether it would have
  been repaid. The result shows how many rows had one and warns below half.
- FDDP does not run the new model and does not know when the company switches.
- One kind of model is tried, not many. No photos, sound, free text or lists.
- The made-up change in the demo's samples is strong; real gains are smaller.

## Alternatives considered

- **A signed message to the company's own retraining program:** full control for the
  company, but every company has to write that program and FDDP repairs nothing.
- **Both models on live traffic:** the strongest proof, but FDDP would have to serve
  predictions, which is another product.
- **Changing the model automatically:** a new kind of fraud or a broken sensor would
  be taught as normal.

## Deployment

Migration `0042` as a superuser (it refuses an unsafe `fddp_repair`), that login's
password, the model registry, the repair worker (its image is built with
`EXTRAS=[repair]`), the gateway and Envoy, then the dashboard.

## Verification

Checklist `Task_43_Model_repair.md`: the rules in the database, all three kinds
with changed and unchanged data, and in the demo the whole way through the real
gateway: allow, repair, approve, download, run the file.
