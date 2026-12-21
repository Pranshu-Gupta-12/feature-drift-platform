# ADR-0001: EDD Is the Authoritative Architecture; Confirmed Technology Stack

**Status:** Accepted
**Date:** Phase 0, Task 1
**Deciders:** Platform owner (approved), Lead Architect (proposed options)

## Context

Before Phase 0 implementation began, a conflict was identified between:

1. The approved Engineering Design Document (EDD), which specifies **Go**
   for core services, **Python** (isolated behind a service boundary) for
   the drift-computation library, **Apache Kafka** as the event backbone,
   and polyglot persistence (**PostgreSQL** + a columnar **TSDB** + **S3-compatible
   object storage** + **Redis**) — see EDD §15, §17, §20, §26.
2. A prior, separate implementation attempt (`apps/api` built in
   Node.js/Express/TypeScript/Prisma/BullMQ, with no Kafka and no
   Go/Python) that was produced under different instructions before this
   EDD was finalized as the project's authoritative architecture.

Continuing to build on the Node.js prototype without a decision would have
meant silently replacing Go with Node.js and Kafka with a Redis-backed
queue (BullMQ) — a substantive architectural change made without approval,
which the project's governing instructions explicitly forbid.

Three options were presented:

- **Option A** — Follow the EDD strictly. Archive/ignore the Node.js
  prototype; implement Phase 0 onward in Go (core services), Python
  (drift-engine), and Kafka (event backbone), per the EDD as written.
- **Option B** — Amend the EDD to formally adopt Node.js/TypeScript/
  Express/Prisma/BullMQ as the implementation stack, dropping Go/Python/
  Kafka from the architecture.
- **Option C** — Hybrid: keep the Node.js prototype temporarily alongside
  new EDD-compliant (Go/Kafka) work, with a later decision on when to
  retire the prototype.

## Decision

**Option A was selected.** The EDD is confirmed as the authoritative
architecture for this project, without modification. Specifically:

- **Go** is confirmed as the language for core services (`apps/*` and most
  of `workers/*`), per EDD §26's stated reasoning (concurrency profile for
  the high-throughput ingestion path, low memory footprint under
  autoscaling, gRPC/Protobuf ecosystem maturity).
- **Python**, isolated behind a service/library boundary
  (`packages/drift-engine`), is confirmed for drift-computation logic, per
  EDD §26's reasoning (statistical/ML ecosystem maturity) and EDD §20's
  requirement that the drift engine be a pure, framework-independent
  library shared identically by stream and batch workers.
- **Apache Kafka** is confirmed as the event backbone, per EDD §17's
  decisive rationale: FR-15 (backfill/reprocessing) requires a durable,
  replayable log with independent multi-consumer-group fan-out, which
  managed queues (SQS/Pub-Sub) and Redis-backed queues (BullMQ) do not
  provide.
- **Polyglot persistence is confirmed as specified in EDD §15**:
  PostgreSQL for OLTP/metadata/RBAC, a columnar TSDB for drift metric time
  series, S3-compatible object storage for raw prediction archives, and
  Redis strictly for caching, rate-limiting, and alert-suppression
  coordination — not as a job queue broker.
- The **prior Node.js/Express/Prisma/BullMQ prototype is explicitly
  excluded from this architecture.** It is not part of `fddp-platform`,
  must not be reused, ported, or referenced as a design input for any
  service in this repository, and has no influence on any decision made
  under this ADR or the EDD it confirms.

## Consequences

- All Phase 0 work (and onward) is implemented in Go/Python/Kafka/
  Postgres/TSDB/Object-Storage/Redis, exactly as the EDD specifies. No
  further reconciliation between "what was built" and "what the EDD says"
  is needed going forward — the two are now the same thing by definition.
- The engineering cost the EDD itself already acknowledged (§31 — Kafka
  operational complexity, a two-language runtime for core services vs.
  drift-engine) is accepted as-is, with the mitigations already specified
  in the EDD (managed Kafka offering, drift-engine isolated as its own
  horizontally-scaled service rather than embedded in the Go request path).
- Any future desire to deviate from this stack requires a new ADR and
  explicit approval — it is not a decision any single task or phase may
  make unilaterally.

## Alternatives Considered

See Options B and C above. Both were rejected: Option B would have
silently discarded EDD §17's decisive Kafka rationale and §26's Go
concurrency rationale without re-deriving why those NFRs no longer
mattered; Option C would have carried indefinite dual-stack maintenance
cost for no architectural benefit once Option A was viable.
