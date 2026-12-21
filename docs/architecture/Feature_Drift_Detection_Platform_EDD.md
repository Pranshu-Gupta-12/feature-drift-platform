# Feature Drift Detection Platform — Engineering Design Document (EDD)

**Document Owner:** Principal Architecture Group
**Status:** Approved — signed off by the owner on 2026-12-10 (Tasks 0–20 were built on this version)
**Scope:** Full-system architecture for a multi-tenant, horizontally scalable ML observability SaaS

---

## 1. Executive Summary

The Feature Drift Detection Platform (FDDP) is a multi-tenant SaaS system that continuously monitors machine learning models in production for **data drift**, **concept drift**, and **prediction drift**, and raises actionable alerts before model degradation impacts business outcomes.

At target scale, the platform ingests **100M+ predictions/day** across **1,000+ models** owned by many tenants, computes statistical drift metrics in near-real-time and in batch, and exposes results through APIs, dashboards, and alerting integrations (Slack, PagerDuty, email, webhooks).

The system is designed with the same engineering posture as internal observability platforms at Datadog, Stripe, or Uber: **event-driven ingestion**, **stream + batch dual-path computation**, **strong multi-tenant isolation**, **horizontal statelessness**, and **defense-in-depth security**. This document is the single source of architectural truth prior to implementation. No code is written here — every decision is justified, alternatives are compared, and trade-offs are made explicit so that the eventual implementation is a mechanical translation of already-agreed decisions rather than a series of ad-hoc choices made under delivery pressure.

The core engineering bet of this platform is: **ingestion must never block on computation, and computation must never block on alerting.** Every section below reinforces this separation of concerns through queues, async workers, and idempotent stateless services.

---

## 2. Problem Statement

Machine learning models are trained on a static snapshot of the world but deployed into a world that keeps changing. Two classes of failure emerge silently, without throwing exceptions or failing health checks:

1. **Data Drift** — the statistical distribution of input features seen in production diverges from the distribution seen during training (e.g., a `user_age` feature that used to range 18–65 now skews younger because of a new marketing channel).
2. **Concept Drift** — the relationship between features and the target label changes over time, even if feature distributions look stable (e.g., "fraud" patterns evolve as fraudsters adapt).

Traditional application monitoring (latency, error rate, CPU) is blind to both. A model can return HTTP 200 with p99 latency of 40ms while silently making increasingly wrong predictions. By the time business metrics (revenue, churn, fraud losses) reflect the degradation, the damage is done and root-causing is expensive because there was no continuous, queryable record of *how* the input/output distributions evolved.

Teams currently solve this by: (a) doing nothing until a post-mortem forces it, (b) writing one-off notebooks per model that nobody maintains, or (c) buying a full MLOps suite (which is expensive and heavyweight for the single job of drift detection). There is a gap for a **focused, API-first, horizontally scalable drift detection service** that any team can point predictions at — the same way teams point logs at Datadog instead of building their own log pipeline.

---

## 3. Why This Platform Is Important

- **Silent failure is the most dangerous failure mode.** Systems that fail loudly get fixed quickly. ML models that fail quietly erode trust in ML-driven decisions across an organization, often for months before detection.
- **Regulatory and compliance pressure is increasing.** Financial services, healthcare, and insurance regulators increasingly require documented model monitoring (e.g., EU AI Act, SR 11-7 in US banking). A drift detection platform is becoming a compliance primitive, not just an engineering nicety.
- **Model retraining is expensive; blind retraining is wasteful.** Without drift signals, teams either retrain on a fixed calendar cadence (wasting compute when nothing changed) or never retrain (risking degradation). Drift detection turns retraining into a triggered, evidence-based decision.
- **It generalizes across every ML use case** — fraud detection, recommendation systems, credit scoring, demand forecasting, churn prediction — making it a horizontal platform play rather than a single-team internal tool, which is precisely why this is modeled as a multi-tenant SaaS rather than a library.

---

## 4. Real-World Industry Use Cases

| Industry | Scenario | Drift Type Relevant |
|---|---|---|
| Fintech / Fraud | Fraud patterns shift after a holiday shopping season | Concept drift |
| Credit Risk | Macroeconomic shift changes applicant income distributions | Data drift |
| E-commerce | Recommendation model degrades after a UI redesign changes click behavior | Prediction + concept drift |
| Healthcare | Diagnostic model trained on one hospital's patient population deployed to a new region | Data drift |
| Ad-Tech | Bidding model's feature distributions shift after an iOS privacy change removes device IDs | Data drift |
| Ride-hailing (Uber-like) | ETA prediction model drifts as new cities/road networks are onboarded | Data + concept drift |
| Streaming (Netflix-like) | Content recommendation drifts after a new content category is added | Prediction drift |
| SaaS Billing (Stripe-like) | Churn-prediction model drifts as a new pricing tier changes customer behavior | Concept drift |

These are the reference scenarios used throughout this document to sanity-check design decisions (e.g., "would this survive Uber's 1,000-city model fleet?").


---

## 5. Functional Requirements

**FR-1 — Model Registration.** Tenants register a model with metadata: name, version, feature schema, prediction schema, owning team, reference (baseline) dataset pointer.

**FR-2 — Prediction Ingestion.** Tenants stream individual prediction events (features + prediction + optional ground truth) via a high-throughput ingestion API and/or batch upload (S3/GCS pointer, CSV/Parquet).

**FR-3 — Baseline Management.** Each model version has one or more reference distributions (baseline windows) against which live traffic is compared. Baselines can be a static training snapshot or a rolling prior-window.

**FR-4 — Drift Computation.** The platform computes statistical drift metrics (PSI, KL-divergence, KS-test, Chi-Squared, Wasserstein distance, Jensen-Shannon divergence) per feature, per model version, on configurable rolling windows (5 min, 1 hr, 1 day).

**FR-5 — Concept Drift Detection.** When ground-truth labels are supplied (possibly delayed), the platform computes model performance metrics (accuracy, AUC, F1, calibration) over time and detects degradation trends.

**FR-6 — Threshold & Alert Rule Configuration.** Tenants define per-feature/per-model thresholds and alerting rules (static thresholds, dynamic/statistical thresholds, consecutive-breach counts).

**FR-7 — Alerting & Notification.** On rule breach, the platform fires alerts through configurable channels (email, Slack, PagerDuty, generic webhook) with de-duplication and suppression windows.

**FR-8 — Dashboards & Querying.** Tenants query historical drift metrics via API and view time-series dashboards per model/feature.

**FR-9 — Multi-Tenancy & Isolation.** Every resource (models, predictions, metrics, alerts) is strictly scoped to a tenant; no cross-tenant data leakage under any failure mode.

**FR-10 — RBAC.** Fine-grained roles (Owner, Admin, ML Engineer, Viewer, Billing Admin) control who can register models, change thresholds, view raw data, or manage billing.

**FR-11 — Audit Log.** Every mutating action (threshold change, model deletion, role change) is recorded immutably for compliance.

**FR-12 — API-First Access.** Every capability is available via a versioned public REST/gRPC API, with the web UI as a client of that same API (no UI-only backdoors).

**FR-13 — SDK / Client Libraries.** Lightweight client SDKs (Python primary, given ML ecosystem dominance) to simplify prediction logging from training/serving code.

**FR-14 — Data Retention & Export.** Configurable retention windows per tenant tier; ability to export raw/aggregated data (compliance, offline analysis).

**FR-15 — Backfill & Reprocessing.** Ability to reprocess historical predictions against a new baseline or new drift algorithm without re-ingesting raw data.

---

## 6. Non-Functional Requirements

| Category | Requirement |
|---|---|
| **Throughput** | Sustain 100M predictions/day sustained (~1,157 events/sec average, design for 10x burst ≈ 12K events/sec) |
| **Latency (ingestion)** | p99 ingestion API response < 150ms |
| **Latency (drift compute)** | Streaming metrics available within 5 minutes of ingestion; batch metrics within 1 hour |
| **Availability** | 99.95% for ingestion path (the path tenants' production traffic depends on); 99.9% for query/dashboard path |
| **Durability** | Zero data loss for acknowledged prediction events (at-least-once persistence guarantee) |
| **Multi-tenancy isolation** | No tenant can access, infer existence of, or degrade another tenant's data or performance (noisy-neighbor isolation) |
| **Horizontal Scalability** | All stateless services scale linearly by adding pods/instances; no single-node bottleneck in the ingestion or compute path |
| **Elasticity** | Auto-scale to absorb burst traffic (e.g., a tenant re-scoring a historical dataset) within minutes |
| **Security** | Encryption in transit and at rest; tenant-scoped API keys with rotation; least-privilege IAM |
| **Observability** | Full request tracing, metrics, and structured logs correlated by trace ID across every hop |
| **Maintainability** | Clear module boundaries, contract-tested services, no shared mutable state between services |
| **Cost Efficiency** | Compute cost scales sub-linearly with data volume via sampling, pre-aggregation, and tiered storage |
| **Compliance** | SOC 2 Type II-ready audit trails; data residency configurability for regulated tenants |

---

## 7. Stakeholders

| Stakeholder | Interest |
|---|---|
| ML Engineers / Data Scientists | Primary users; need to trust model health without manual notebook work |
| Platform/Infra Teams (tenant-side) | Integrate ingestion SDK into serving infrastructure with minimal latency overhead |
| Engineering Leadership (tenant-side) | Wants risk reduction and audit trails for regulated models |
| Compliance / Risk Officers | Require documented monitoring evidence for regulators |
| FDDP Product/Eng Leadership | Owns platform reliability, cost, and roadmap |
| FDDP SRE/On-call | Owns uptime and incident response for the platform itself |
| End Customers of Tenants (indirect) | Ultimately protected from silently degraded ML-driven decisions |

---

## 8. User Roles

| Role | Description |
|---|---|
| **Owner** | Full control of a tenant workspace, billing, and role assignment |
| **Admin** | Manage models, thresholds, integrations; cannot manage billing |
| **ML Engineer** | Register models, configure baselines/thresholds, view all data |
| **Viewer** | Read-only access to dashboards and alerts |
| **Billing Admin** | Manage subscription/invoices only, no data access |
| **Platform Superadmin** (FDDP internal) | Cross-tenant operational access for support/SRE, fully audited |

---

## 9. User Stories

- *As an ML Engineer*, I want to register a new model version with a baseline dataset so that drift is measured against the correct reference.
- *As an ML Engineer*, I want to stream predictions from my serving layer with < 5ms added latency so that monitoring doesn't affect my SLA.
- *As an Admin*, I want to configure a PSI threshold of 0.2 on the `transaction_amount` feature so that I'm alerted only on meaningful shifts.
- *As a Viewer*, I want to see a 30-day drift trend chart per feature so I can spot slow degradation visually.
- *As an Owner*, I want to invite teammates with scoped roles so that only authorized people can change alert thresholds.
- *As a Compliance Officer*, I want an exportable audit log of all threshold changes for the last 12 months.
- *As an ML Engineer*, I want to backfill drift computation against a new baseline after retraining, without re-sending raw prediction data.
- *As an SRE (platform-internal)*, I want per-tenant rate limiting so that one tenant's traffic spike cannot degrade another tenant's ingestion latency.
- *As a Billing Admin*, I want usage-based billing visibility (predictions ingested this month) to forecast cost.


---

## 10. Complete Feature List

**Core Platform**
- Model & model-version registry with schema validation
- Streaming + batch prediction ingestion
- Baseline/reference dataset management (static + rolling)
- Drift computation engine (statistical + ML-based detectors)
- Concept drift via delayed ground-truth joins
- Configurable alert rules with suppression/de-duplication
- Multi-channel notification delivery (Slack, PagerDuty, email, webhook)
- Time-series query API for dashboards
- Tenant, user, and role management (RBAC)
- API key issuance/rotation, OAuth2/OIDC SSO
- Audit logging
- Usage metering & billing hooks
- Data export & retention policy engine
- Historical backfill/reprocessing jobs

**Platform Operations**
- Multi-region deployment capability
- Per-tenant rate limiting & quota enforcement
- Feature flagging for gradual rollout of new drift algorithms
- Admin/support console (internal, fully audited)
- Self-serve onboarding + SDK generation (API keys, quick-start snippets)

**Developer Experience**
- Python SDK (sync + async client)
- OpenAPI-generated client libraries (Go, Node, Java)
- Webhook signature verification for outbound alerts
- Sandbox/test-mode tenant for integration testing

---

## 11. High-Level Architecture

The system is split into five macro planes: **Ingestion Plane**, **Streaming/Compute Plane**, **Storage Plane**, **Serving/API Plane**, and **Control Plane**. This separation exists so that each plane can scale, fail, and deploy independently — a burst in ingestion must never slow down dashboard queries, and a bug in the compute plane must never cause ingestion to reject data.

```mermaid
flowchart TB
    subgraph Client["Tenant Systems"]
        SDK["Prediction SDK / Batch Uploader"]
        UI["Web Dashboard"]
    end

    subgraph Edge["Edge / API Gateway"]
        GW["API Gateway<br/>AuthN, Rate Limiting, Routing"]
    end

    subgraph Ingestion["Ingestion Plane"]
        ING["Ingestion Service<br/>(stateless, horizontally scaled)"]
    end

    subgraph Streaming["Streaming Backbone"]
        KAFKA["Event Bus (Kafka)<br/>predictions.raw topic"]
    end

    subgraph Compute["Compute Plane"]
        STREAM["Stream Processors<br/>(windowed drift metrics)"]
        BATCH["Batch Jobs<br/>(daily/backfill drift)"]
        ALERTENGINE["Alert Evaluation Engine"]
    end

    subgraph Storage["Storage Plane"]
        OLTP[("Postgres<br/>metadata, config, RBAC")]
        TSDB[("Time-Series Store<br/>drift metrics")]
        OBJ[("Object Storage<br/>raw predictions, baselines")]
        CACHE[("Redis<br/>hot config, rate limits")]
    end

    subgraph Serving["Serving / API Plane"]
        API["Public REST/gRPC API"]
        NOTIFY["Notification Service"]
    end

    SDK -->|"HTTPS"| GW --> ING
    ING -->|"produce"| KAFKA
    ING -->|"async archive"| OBJ
    KAFKA --> STREAM
    KAFKA --> BATCH
    STREAM --> TSDB
    BATCH --> TSDB
    STREAM --> ALERTENGINE
    BATCH --> ALERTENGINE
    ALERTENGINE --> NOTIFY
    ALERTENGINE --> OLTP
    UI --> GW --> API
    API --> OLTP
    API --> TSDB
    API --> CACHE
    ING --> CACHE
```

**Why this shape (event-driven hub-and-spoke via Kafka) vs. alternatives:**

| Approach | Description | Chosen? |
|---|---|---|
| **Direct synchronous write to DB from ingestion API** | Ingestion API writes prediction rows directly to Postgres/TSDB | ❌ Rejected — couples ingestion availability to storage availability/latency; cannot absorb bursts; a slow DB write directly raises tenant-facing p99 |
| **Event bus (Kafka) decoupling ingestion from compute** | Ingestion only needs to durably enqueue; compute consumes asynchronously | ✅ **Selected** |
| **Serverless queue (SQS/PubSub) instead of Kafka** | Fully managed queue, no cluster ops | Considered, see §17 for detailed comparison |

The single most important architectural decision in this document is: **ingestion's only job is to validate and durably enqueue an event as fast as possible.** Everything else (drift math, alerting, storage) happens downstream, asynchronously, and can degrade gracefully (increased lag) without ever returning errors to the tenant's production serving path.


---

## 12. Component Architecture

```mermaid
flowchart LR
    subgraph EdgeSvc["Edge Services"]
        A1["API Gateway"]
        A2["Auth Service"]
    end
    subgraph CoreSvc["Core Domain Services"]
        B1["Model Registry Service"]
        B2["Ingestion Service"]
        B3["Baseline Service"]
        B4["Drift Compute Service"]
        B5["Alert Rule Service"]
        B6["Notification Service"]
        B7["Query/Analytics Service"]
        B8["Tenant & RBAC Service"]
        B9["Audit Service"]
        B10["Billing/Usage Service"]
    end
    subgraph Workers["Async Workers"]
        C1["Stream Worker Pool"]
        C2["Batch Worker Pool"]
        C3["Backfill Worker Pool"]
        C4["Notification Dispatch Worker"]
    end

    A1 --> A2 --> B2
    A1 --> B1
    A1 --> B3
    A1 --> B5
    A1 --> B7
    A1 --> B8
    B2 --> C1
    B2 --> C2
    C1 --> B4
    C2 --> B4
    B4 --> B5
    B5 --> C4 --> B6
    B1 --> B9
    B5 --> B9
    B8 --> B9
    B2 --> B10
```

**Component responsibilities (single responsibility boundary for each):**

- **Model Registry Service** — owns model/version metadata, schema definitions. No knowledge of drift math.
- **Ingestion Service** — validates payload against registered schema, enriches with tenant/model context, publishes to event bus. Stateless, no business logic beyond validation.
- **Baseline Service** — manages reference distributions; computes/stores baseline histograms/statistics once per baseline registration (expensive, done rarely, cached).
- **Drift Compute Service** — pure computation: given a window of events + a baseline, produce drift scores. Framework-agnostic; can run in stream workers or batch workers identically (shared library, not duplicated logic).
- **Alert Rule Service** — CRUD for threshold configuration; evaluates rule definitions against computed metrics (not raw data).
- **Notification Service** — channel-agnostic dispatch with retry/backoff and per-channel adapters.
- **Query/Analytics Service** — read path only; queries TSDB/Postgres; never writes drift results (write path is workers only) — this read/write separation prevents accidental coupling of the query API's scaling needs to the compute path's scaling needs.
- **Tenant & RBAC Service** — the single authority for "can principal X do action Y on resource Z" — every other service calls this rather than re-implementing authorization logic.
- **Audit Service** — append-only sink, consumed via event bus so that no service's user-facing latency depends on audit-log write success.
- **Billing/Usage Service** — meters ingestion volume asynchronously from the same event stream (never on the ingestion hot path).

This is a **modular monolith at the codebase level, deployed as independently scalable services** — see §25 for why we choose modular-monolith-in-monorepo over microservices-per-repo, and §11 for why compute is separated from ingestion at the infrastructure level regardless of code organization.

---

## 13. Request Lifecycle

### 13.1 Prediction Ingestion Request Lifecycle

```mermaid
sequenceDiagram
    participant SDK as Tenant SDK
    participant GW as API Gateway
    participant Auth as Auth Service
    participant Ing as Ingestion Service
    participant Cache as Redis
    participant Bus as Kafka
    participant Obj as Object Storage

    SDK->>GW: POST /v1/predictions (API key, JSON/Protobuf batch)
    GW->>Auth: validate API key (cached JWT/introspection)
    Auth-->>GW: tenant_id, scopes
    GW->>Ing: forward request + tenant context
    Ing->>Cache: fetch model schema (cache-first)
    Cache-->>Ing: schema (cache hit ~99%)
    Ing->>Ing: validate payload against schema
    alt validation fails
        Ing-->>SDK: 400 with field-level errors
    else validation passes
        Ing->>Bus: produce event (async, batched)
        Ing->>Obj: async raw archive (fire-and-forget, buffered)
        Ing-->>SDK: 202 Accepted (event_id)
    end
```

**Why 202 Accepted instead of 200 with synchronous confirmation of drift processing:** Ingestion is decoupled from computation by design (§11). Returning 202 correctly communicates "durably accepted for async processing" rather than falsely implying the drift pipeline has run. This is the same contract pattern as Stripe's async webhook-driven event model.

### 13.2 Dashboard Query Request Lifecycle

```mermaid
sequenceDiagram
    participant UI as Web Dashboard
    participant GW as API Gateway
    participant Query as Query Service
    participant RBAC as RBAC Service
    participant TSDB as Time-Series Store
    participant Cache as Redis

    UI->>GW: GET /v1/models/{id}/drift?window=30d
    GW->>RBAC: authorize(user, tenant, resource)
    RBAC-->>GW: allow
    GW->>Query: forward
    Query->>Cache: check pre-aggregated cache
    alt cache hit
        Cache-->>Query: cached rollup
    else cache miss
        Query->>TSDB: range query (downsampled)
        TSDB-->>Query: rows
        Query->>Cache: populate cache (TTL 60s)
    end
    Query-->>UI: JSON time series
```


---

## 14. End-to-End Data Flow

```mermaid
flowchart TD
    P1["Prediction Event Produced<br/>(tenant serving system)"] --> P2["Ingestion Service validates + enriches"]
    P2 --> P3["Kafka topic: predictions.raw (partitioned by tenant_id+model_id)"]
    P3 --> P4["Raw archive to Object Storage (Parquet, partitioned by date/tenant)"]
    P3 --> P5["Stream Processor consumes micro-batches (windowed, e.g. tumbling 5-min)"]
    P5 --> P6["Drift Compute: feature histograms vs baseline"]
    P6 --> P7["Drift scores written to Time-Series Store"]
    P7 --> P8["Alert Rule Evaluation"]
    P8 -->|"breach"| P9["Alert record created + Notification dispatch"]
    P8 -->|"no breach"| P10["No-op, metrics visible on dashboard"]
    P4 --> P11["Nightly Batch Job: recompute daily rollups + late-arriving ground truth join"]
    P11 --> P7
    P11 --> P12["Concept drift metrics (accuracy/AUC over time)"]
    P12 --> P8
```

**Key property: dual-path computation (stream + batch) reconciling into the same TSDB.** Streaming gives fast (~5 min) approximate drift signals for early warning; the nightly batch job recomputes exact drift metrics over the full day's data (including late-arriving ground truth for concept drift) and **overwrites/reconciles** the streaming approximation. This is the same lambda-architecture trade-off pattern used in ad-tech and fraud systems: **speed now, precision later, single source of truth in storage.**

| Approach | Description | Trade-off |
|---|---|---|
| **Stream-only** | All drift computed in real time | Simpler, but delayed/out-of-order events and label joins (ground truth can arrive days later) are hard to handle correctly in pure streaming state |
| **Batch-only** | All drift computed nightly | Simple, correct, but violates FR-4 (near-real-time signal) — a tenant wouldn't know about drift for up to 24h |
| **Lambda (stream + batch reconciliation)** ✅ | Stream gives fast approximate signal, batch gives authoritative reconciled signal | More moving parts, but meets both latency and correctness requirements — **selected** |

---

## 15. Database Design

We use **polyglot persistence**: no single database is good at both relational integrity and high-cardinality time-series aggregation at this scale.

| Store | Used For | Why |
|---|---|---|
| **PostgreSQL** (primary OLTP) | Tenants, users, roles, models, model versions, baselines metadata, alert rules, audit log pointers | Strong consistency, relational integrity for RBAC/billing correctness — this data must never be "eventually consistent" |
| **Time-series DB** (e.g., a columnar TSDB such as TimescaleDB/ClickHouse-class store) | Drift metric time series, per-feature/per-window scores | Optimized for high-cardinality range queries, downsampling, retention-based compaction — Postgres row-based storage would choke on billions of metric rows |
| **Object Storage (S3-compatible)** | Raw prediction archives (Parquet), baseline snapshots, batch job outputs | Cheapest cost/GB at this volume (100M/day ≈ tens of TB/year); natively supports partitioned batch reads for Spark/Flink-style jobs |
| **Redis** | Config cache (model schemas, alert rules), rate-limit counters, dedup keys for alert suppression | Sub-millisecond reads on the ingestion hot path; ingestion must never hit Postgres per-event |

### 15.1 Why not a single database for everything

A single Postgres instance handling both RBAC/config *and* 100M+ metric rows/day would require either (a) constant heavy partitioning/archival engineering to keep OLTP tables small and fast, or (b) accepting degraded OLTP latency as metric tables balloon. Splitting by access pattern (low-volume-strong-consistency vs. high-volume-append-only-time-series) is the same reasoning Datadog, Uber (M3DB), and Netflix (multiple specialized stores) apply — **use the right storage engine for the write/read pattern, not a single database for developer convenience.**

### 15.2 Core Postgres Schema (conceptual, not DDL)

- `tenants` (id, name, tier, region, created_at)
- `users` (id, tenant_id, email, role, sso_subject, created_at)
- `models` (id, tenant_id, name, description, owner_team)
- `model_versions` (id, model_id, version_label, feature_schema JSONB, prediction_schema JSONB, status)
- `baselines` (id, model_version_id, type[static|rolling], reference_pointer, computed_stats JSONB, created_at)
- `alert_rules` (id, model_version_id, feature_name, metric_type, threshold, comparison, suppression_window, enabled)
- `alerts` (id, alert_rule_id, triggered_at, resolved_at, severity, status)
- `notification_channels` (id, tenant_id, type, config JSONB, verified)
- `api_keys` (id, tenant_id, hashed_key, scopes, created_at, last_used_at, revoked_at)
- `audit_log_pointers` (id, tenant_id, event_ref, summary, actor_id, created_at) — full payloads in object storage, pointer here for query
- `usage_counters` (tenant_id, period, predictions_ingested, storage_bytes)

### 15.3 Time-Series Schema (conceptual)

- `drift_metrics(tenant_id, model_version_id, feature_name, metric_type, window_start, window_end, value, sample_count, computed_by[stream|batch])`
- Partitioned/sharded by `tenant_id` + time range; compacted/downsampled beyond 90 days (raw 5-min granularity → hourly → daily rollups) to bound storage growth — see §27.

---

## 16. Entity Relationships

```mermaid
erDiagram
    TENANT ||--o{ USER : has
    TENANT ||--o{ MODEL : owns
    TENANT ||--o{ API_KEY : issues
    TENANT ||--o{ NOTIFICATION_CHANNEL : configures
    MODEL ||--o{ MODEL_VERSION : has
    MODEL_VERSION ||--o{ BASELINE : references
    MODEL_VERSION ||--o{ ALERT_RULE : defines
    MODEL_VERSION ||--o{ DRIFT_METRIC : produces
    ALERT_RULE ||--o{ ALERT : triggers
    ALERT ||--o{ NOTIFICATION_DISPATCH : sends
    USER ||--o{ AUDIT_LOG_ENTRY : performs
    TENANT ||--o{ USAGE_COUNTER : accrues

    TENANT {
        uuid id
        string name
        string tier
        string region
    }
    MODEL_VERSION {
        uuid id
        uuid model_id
        string version_label
        jsonb feature_schema
        string status
    }
    DRIFT_METRIC {
        uuid model_version_id
        string feature_name
        string metric_type
        timestamp window_start
        float value
    }
    ALERT_RULE {
        uuid id
        string feature_name
        string metric_type
        float threshold
        bool enabled
    }
```

Every entity below `TENANT` carries a `tenant_id` (directly or via foreign key chain), enforced at the database layer via row-level security (Postgres RLS) in addition to application-layer checks — **defense in depth against a single authorization bug leaking cross-tenant data** (see §22, §28).


---

## 17. Queue Architecture

### 17.1 Choice of Backbone: Kafka vs. Managed Cloud Queues vs. Redis Streams

| Option | Pros | Cons | Verdict |
|---|---|---|---|
| **Apache Kafka** | Massive sustained throughput, log-based replay (critical for backfill/reprocessing FR-15), partition-level ordering, mature ecosystem (Kafka Streams/Flink connectors), multi-consumer-group fan-out (stream + batch + audit all read the same topic independently) | Operational complexity (cluster management, though mitigated by managed offerings like Confluent Cloud/MSK) | ✅ **Selected** |
| **SQS / Cloud Pub/Sub** | Fully managed, zero cluster ops | No long-term replay log (retention is a queue, not a durable log), harder to have multiple independent consumer groups replay from arbitrary offsets, weaker ordering guarantees within high-throughput fan-out | Rejected for the core backbone; acceptable for auxiliary low-volume queues (e.g., email dispatch retries) |
| **Redis Streams** | Very low latency, simple ops | Not designed for this durability/throughput ceiling (100M+ msgs/day sustained with multi-day replay); memory-bound | Rejected for backbone; usable for small transient queues only |

**Decisive factor: FR-15 (backfill/reprocessing).** Backfilling drift computation for a new baseline requires **replaying historical raw events** without re-ingesting from the tenant. Kafka's log-retention model (configurable retention, e.g. 7–30 days hot + archived to Object Storage beyond that via tiered storage/Kafka Tiered Storage or a "replay from Parquet archive" path) is the only backbone option among the three that treats the event log itself as a source of truth suitable for replay, rather than a transient queue.

### 17.2 Topic & Partitioning Strategy

```mermaid
flowchart LR
    T1["predictions.raw<br/>partitioned by hash(tenant_id, model_id)"]
    T2["predictions.archived<br/>(DLQ / audit fan-out)"]
    T3["alerts.triggered"]
    T4["notifications.dispatch"]
    T5["audit.events"]

    ING["Ingestion Service"] --> T1
    T1 --> SW["Stream Workers (consumer group: drift-stream)"]
    T1 --> ARCH["Archival Workers (consumer group: archive)"]
    T1 --> AUD["Audit sink (consumer group: audit)"]
    SW --> T3
    T3 --> NW["Notification Workers"]
    NW --> T4
    T4 --> DISPATCH["Channel Adapters (Slack/PagerDuty/Email)"]
```

**Partitioning by `hash(tenant_id, model_id)`** guarantees per-model-version ordering (critical: drift windows must process events in arrival order per model) while spreading load across partitions/tenants for parallelism. A large tenant (e.g., a top-10 model producing 10M events/day alone) can be given dedicated partitions to avoid noisy-neighbor skew — this is the same "tenant-aware partition key" pattern used for multi-tenant Kafka topics at scale.

**Dead Letter Queue (DLQ):** malformed events that pass initial schema validation but fail downstream (e.g., baseline missing) are routed to a DLQ topic with full context for replay after operator remediation — never silently dropped.

### 17.3 Backpressure & Consumer Lag Strategy

- Stream workers auto-scale on **consumer lag** (a KEDA/HPA-style custom metric), not just CPU — lag is the true signal of "am I keeping up."
- If lag exceeds SLA (>5 min for streaming path), the system **does not drop data** — it falls behind gracefully and the nightly batch reconciliation (§14) guarantees eventual correctness. This is why the dual-path lambda design in §14 exists: streaming can lag under load without violating the durability/correctness NFR, only the "fast approximate" latency NFR, which is the acceptable degradation mode.

---

## 18. Worker Architecture

```mermaid
flowchart TB
    subgraph StreamPool["Stream Worker Pool"]
        SW1["Windowing + Micro-batch Aggregator"]
        SW2["Drift Compute (shared lib)"]
        SW3["Metric Writer"]
    end
    subgraph BatchPool["Batch Worker Pool"]
        BW1["Daily Rollup Job"]
        BW2["Ground-Truth Join Job"]
        BW3["Baseline Recompute Job"]
    end
    subgraph BackfillPool["Backfill Worker Pool"]
        BF1["Replay Orchestrator"]
        BF2["Drift Compute (shared lib, same as SW2)"]
    end
    subgraph NotifyPool["Notification Worker Pool"]
        NW1["Dedup/Suppression Filter"]
        NW2["Channel Adapter Dispatch"]
        NW3["Retry/DLQ Handler"]
    end

    SW1 --> SW2 --> SW3
    BW1 --> BW2 --> BW3
    BF1 --> BF2
    NW1 --> NW2 --> NW3
```

**Worker design principles:**

1. **Stateless, horizontally scalable workers.** No worker holds session state; window state lives in the stream processing framework's state store (e.g., Kafka Streams RocksDB state stores, checkpointed) — a worker crash loses no data, another instance resumes from the last committed offset.
2. **Shared drift-computation library between stream and batch workers.** This avoids the classic "lambda architecture drift" bug where streaming and batch implementations of the "same" metric silently diverge because they're two different codebases. One computation library, two schedulers.
3. **Idempotent processing.** Every worker operation is designed to be safely re-run (e.g., upsert-by-window-key into the TSDB rather than insert-only) so that at-least-once delivery from Kafka never produces duplicate/incorrect drift scores.
4. **Isolation by job class.** Backfill jobs (potentially very heavy, tenant-triggered, bursty) run in a **separate worker pool with separate resource quotas** from the always-on streaming pool — a tenant backfilling a year of data must never starve real-time drift computation for other tenants.


---

## 19. Background Job Strategy

| Job | Trigger | Scheduler | Isolation |
|---|---|---|---|
| Daily rollup & downsampling | Cron (per tenant, staggered) | Batch orchestrator (e.g., Airflow/Temporal-class) | Batch pool |
| Ground-truth late join | Event-driven (new labels uploaded) + nightly catch-up | Batch orchestrator | Batch pool |
| Baseline recomputation | Manual trigger (new baseline uploaded) or scheduled rolling-window refresh | Batch orchestrator | Batch pool |
| Backfill/reprocessing | User-initiated API call (FR-15) | Backfill orchestrator, rate-limited per tenant | Backfill pool |
| Alert suppression window expiry | Time-based, evaluated by Alert Engine | In-process scheduler within Alert Engine | N/A |
| Data retention purge | Scheduled per-tenant-tier policy | Batch orchestrator | Batch pool |
| API key expiry/rotation reminders | Scheduled | Batch orchestrator | Batch pool |
| Usage aggregation for billing | Streaming (from event bus) + nightly reconciliation | Stream + Batch | Both |

**Why a workflow orchestrator (Temporal/Airflow-class) instead of naive cron:** Jobs here have dependencies (rollup must complete before ground-truth join reconciles against it), need retries with backoff, need visibility into failure (an SRE must be able to see "backfill job for tenant X failed at step 3 of 5"), and need per-tenant concurrency limits. Naive cron + custom retry code re-invents a workflow engine poorly; we adopt a proven orchestrator rather than building one, consistent with "don't build undifferentiated infrastructure" — the platform's differentiated value is drift science and multi-tenant serving, not a bespoke job scheduler.

---

## 20. Drift Detection Engine Architecture

```mermaid
flowchart TB
    IN["Windowed Event Batch<br/>(features + predictions + optional labels)"]
    IN --> FE["Feature Extraction / Type Routing<br/>(numeric vs categorical vs embedding)"]
    FE --> NUM["Numeric Detectors<br/>PSI, KS-test, Wasserstein"]
    FE --> CAT["Categorical Detectors<br/>Chi-Squared, Jensen-Shannon"]
    FE --> EMB["High-Dim/Embedding Detectors<br/>MMD, centroid distance (optional/advanced tier)"]
    NUM --> AGG["Score Aggregation & Normalization"]
    CAT --> AGG
    EMB --> AGG
    AGG --> BASECMP["Compare vs Baseline Reference Stats"]
    BASECMP --> OUT["Per-feature Drift Score + Confidence"]
    OUT --> STORE["Write to Time-Series Store"]

    LABELS["Delayed Ground Truth"] --> PERF["Performance Metric Calc<br/>(Accuracy/AUC/F1/Calibration)"]
    PERF --> TREND["Trend/Change-Point Detection<br/>(e.g., CUSUM, Page-Hinkley)"]
    TREND --> OUT2["Concept Drift Signal"]
    OUT2 --> STORE
```

**Why a pluggable multi-detector architecture rather than a single "one metric fits all" approach:**

| Feature Type | Best-fit Detector | Why |
|---|---|---|
| Continuous numeric (e.g., transaction amount) | PSI (Population Stability Index), KS-test | Industry-standard, interpretable, well-understood thresholds (PSI > 0.2 = significant shift) — used widely in credit risk, hence familiar to compliance teams |
| Categorical (e.g., merchant category) | Chi-Squared test, Jensen-Shannon divergence | Handles discrete distributions correctly; JS divergence is bounded [0,1], easy to threshold |
| High-cardinality/embeddings (e.g., text/image embeddings feeding a model) | Maximum Mean Discrepancy (MMD), centroid distance | PSI/KS assume 1-D distributions; embeddings need distributional distance in vector space — offered as an advanced-tier detector given higher compute cost |
| Prediction output drift | PSI/KS on the prediction distribution itself | Catches drift even when individual features look stable but their *interaction* shifts |
| Concept drift (needs labels) | Rolling accuracy/AUC + change-point detection (Page-Hinkley/CUSUM) | Detects statistically significant degradation trends, not just noise, reducing false-positive alert fatigue |

**Design principle: the engine is a stateless, pure function library** — `compute(window_data, baseline_stats, detector_config) -> scores`. This is what allows the exact same code to run inside a stream worker (5-min windows) and a batch worker (daily windows) as established in §18, eliminating stream/batch metric divergence.

**Alternative considered and rejected: fully ML-based drift detection (e.g., training a discriminator classifier to distinguish "old" vs "new" data — Domain Classifier drift detection).** This is more powerful for very subtle multivariate drift but is significantly more expensive per computation (training a model per window, per feature-set, per tenant) and much harder to explain to a compliance auditor than "PSI = 0.31." We include it as an **optional advanced/premium detector**, not the default, to keep default-tier compute cost predictable at 1,000+ model scale.

---

## 21. Alert Engine Architecture

```mermaid
flowchart TB
    SCORE["New Drift Score Computed"] --> RULEFETCH["Fetch Active Alert Rules<br/>(cached from Redis)"]
    RULEFETCH --> EVAL["Evaluate Threshold Condition"]
    EVAL -->|"no breach"| NOOP["No-op"]
    EVAL -->|"breach"| DEDUP["Dedup/Suppression Check<br/>(is this alert already firing? in cooldown?)"]
    DEDUP -->|"suppressed"| NOOP
    DEDUP -->|"new/escalating"| CREATE["Create Alert Record"]
    CREATE --> SEVERITY["Assign Severity<br/>(based on magnitude & consecutive breaches)"]
    SEVERITY --> ROUTE["Route to Notification Channels<br/>(per-rule config)"]
    ROUTE --> DISPATCH["Notification Dispatch Worker"]
    DISPATCH -->|"success"| DONE["Mark Delivered"]
    DISPATCH -->|"failure"| RETRY["Retry w/ Exponential Backoff"]
    RETRY -->|"exhausted"| DLQFAIL["Dead-letter + Ops Alert"]
```

**Suppression/de-duplication design:** A drift score that stays above threshold across many consecutive 5-minute windows must **not** page an on-call engineer every 5 minutes. The Alert Engine maintains a suppression window (configurable, default e.g. 1 hour) per (model_version, feature, rule) tuple in Redis — subsequent breaches within the window update the existing alert's "last seen"/magnitude but do not re-dispatch notifications, only an **escalation** (e.g., severity increased from warning→critical) re-triggers dispatch. This mirrors PagerDuty/Datadog's own alert-fatigue mitigation patterns.

**Static vs. dynamic thresholds:**

| Approach | Description | Trade-off |
|---|---|---|
| **Static threshold** (e.g., PSI > 0.2) | Simple, tenant-configured constant | Easy to reason about, but doesn't adapt to naturally noisy features (false positives) or slowly-shifting-but-fine features |
| **Dynamic/statistical threshold** (e.g., N standard deviations from a rolling mean of the metric itself) | Threshold adapts to each feature's historical volatility | Reduces alert fatigue for noisy features, but harder to explain, cold-start problem (needs history) |
| **Hybrid** ✅ | Static thresholds by default (fast to configure, auditable); dynamic thresholds as opt-in per rule once sufficient history exists | Balances simplicity for new tenants with sophistication for mature ones — **selected** |


---

## 22. Authentication Strategy

**Two distinct authentication surfaces exist and must not be conflated:**

1. **Human users → Web Dashboard:** OIDC/OAuth2 with support for enterprise SSO (SAML/OIDC via an identity broker like a hosted Auth0/Ory/Keycloak-class service) so that enterprise tenants can enforce their own SSO/MFA policy. Session tokens are short-lived JWTs with refresh-token rotation.
2. **Machine/service → Public API (predictions, queries):** **API keys**, scoped per-tenant, hashed at rest (never stored in plaintext, verified via constant-time comparison), with support for **key rotation without downtime** (two active keys during rotation window) and per-key scopes (e.g., an ingest-only key cannot read data or manage config).

| Approach | Why chosen / rejected |
|---|---|
| **API keys for machine-to-machine (ingestion SDK)** ✅ | Simple to embed in serving infra, low overhead per request (cache-friendly), industry standard for this exact use case (Stripe, Datadog, Segment all use API keys for ingestion) |
| **mTLS for machine-to-machine** | More secure but operationally heavy for tenant onboarding (cert distribution/rotation) — offered as an **enterprise-tier opt-in**, not the default |
| **OAuth2 client-credentials for machine-to-machine** | More standards-compliant but adds a token-exchange round trip on a latency-sensitive ingestion hot path; API keys avoid this extra hop |
| **OIDC/SSO for human users** ✅ | Required for enterprise procurement (most enterprise buyers mandate SSO); delegates identity/MFA to tenant's own IdP rather than us reinventing password security |

**API key validation on the hot path is cache-first (Redis, TTL-based invalidation on revoke)** — never a synchronous Postgres lookup per ingestion request, to protect the ingestion latency NFR (§6).

---

## 23. Authorization (RBAC)

```mermaid
flowchart LR
    subgraph Roles
        OWNER["Owner"]
        ADMIN["Admin"]
        MLENG["ML Engineer"]
        VIEWER["Viewer"]
        BILLING["Billing Admin"]
    end
    subgraph Resources
        R1["Model / Model Version"]
        R2["Baseline"]
        R3["Alert Rule"]
        R4["API Key"]
        R5["Billing/Invoice"]
        R6["User/Role Management"]
    end

    OWNER -->|"CRUD all"| R1 & R2 & R3 & R4 & R5 & R6
    ADMIN -->|"CRUD"| R1 & R2 & R3 & R4
    ADMIN -.->|"read-only"| R5
    MLENG -->|"CRUD"| R1 & R2 & R3
    MLENG -.->|"read-only"| R4
    VIEWER -.->|"read-only"| R1 & R2 & R3
    BILLING -->|"CRUD"| R5
```

**Design: centralized policy evaluation (a single RBAC/policy service, not per-service ad-hoc checks), using a declarative policy model** (role → resource-type → action, tenant-scoped) rather than scattering `if user.role == 'admin'` checks across every service.

| Approach | Trade-off |
|---|---|
| **Ad-hoc checks per service** | Fast to write initially, but drifts inconsistently across services over time — the classic source of authorization bugs (one service forgets a check) |
| **Centralized policy service (RBAC Service, §12)** ✅ | Single source of truth, testable in isolation, every service calls `authorize(principal, action, resource)`; enables future migration to attribute-based access control (ABAC) or OPA/Rego-style policy-as-code without touching every service |

**Database-layer defense in depth:** Postgres Row-Level Security policies enforce `tenant_id = current_setting('app.tenant_id')` on every tenant-scoped table, so that even a bug in application-layer authorization cannot leak cross-tenant rows — the database itself refuses the query. This two-layer model (app-layer RBAC + DB-layer RLS) is the same "defense in depth" pattern recommended for any serious multi-tenant SaaS (see §28).

---

## 24. Complete API List

All endpoints are versioned (`/v1/...`), tenant-scoped implicitly via the authenticated principal (never via a client-supplied tenant_id parameter, to prevent tenant-spoofing).

**Model Registry**
- `POST /v1/models` — register a model
- `GET /v1/models` / `GET /v1/models/{id}` — list/get
- `POST /v1/models/{id}/versions` — register a model version + feature schema
- `PATCH /v1/models/{id}/versions/{version_id}` — update status (active/deprecated)

**Baselines**
- `POST /v1/models/{id}/versions/{version_id}/baselines` — register baseline (upload pointer or rolling-window config)
- `GET /v1/.../baselines/{baseline_id}` — get baseline stats

**Ingestion**
- `POST /v1/predictions` — stream single/batch prediction events
- `POST /v1/predictions/batch-upload` — register a batch file (S3/GCS pointer) for async processing
- `POST /v1/ground-truth` — submit delayed labels for concept drift

**Alert Rules**
- `POST /v1/models/{id}/versions/{version_id}/alert-rules`
- `GET /v1/.../alert-rules` / `PATCH .../{rule_id}` / `DELETE .../{rule_id}`

**Alerts**
- `GET /v1/alerts` (filterable: model, severity, status, time range)
- `PATCH /v1/alerts/{id}` — acknowledge/resolve

**Metrics/Query**
- `GET /v1/models/{id}/versions/{version_id}/drift` — time series query
- `GET /v1/models/{id}/versions/{version_id}/features/{feature}/distribution` — histogram comparison view

**Notification Channels**
- `POST /v1/notification-channels` (Slack/PagerDuty/webhook/email)
- `POST /v1/notification-channels/{id}/verify`

**Tenant & Users**
- `POST /v1/users/invite`, `PATCH /v1/users/{id}/role`, `DELETE /v1/users/{id}`
- `GET /v1/tenant` / `PATCH /v1/tenant` (settings, retention policy)

**API Keys**
- `POST /v1/api-keys`, `POST /v1/api-keys/{id}/rotate`, `DELETE /v1/api-keys/{id}`

**Audit & Compliance**
- `GET /v1/audit-log` (filterable, paginated)
- `GET /v1/export/audit-log` — async export job

**Billing/Usage**
- `GET /v1/usage` — current-period ingestion volume/storage
- `GET /v1/invoices`

**Backfill**
- `POST /v1/models/{id}/versions/{version_id}/reprocess` — trigger backfill against new baseline/detector version
- `GET /v1/reprocess-jobs/{id}` — job status

**Platform (internal, superadmin-only)**
- `GET /internal/tenants/{id}/health`
- `POST /internal/tenants/{id}/suspend`


---

## 25. Recommended Folder Structure (Monorepo)

**Decision: Modular Monolith organized as a Monorepo, deployed as independently scalable services.** This means the *codebase* lives in one repo with strict module boundaries, but *deployment artifacts* (container images) are still separately built and scaled per component.

| Approach | Why chosen / rejected |
|---|---|
| **Microservices, one repo per service** | Maximum deployment independence, but at this stage introduces cross-repo versioning overhead, duplicated CI/tooling, harder atomic refactors across service boundaries (e.g., changing a shared drift-scoring contract touches multiple repos/PRs) |
| **Single monolith, single deployable** | Simplest to develop, but violates the NFR that ingestion and compute must scale/fail independently (§6, §11) |
| **Modular monorepo, multiple deployables** ✅ | Shared tooling/CI, atomic cross-module refactors, enforced module boundaries via internal package visibility rules, while still producing independently deployable/scalable services — this is the pattern used internally at Google (single monorepo) and, at smaller scale, by many high-performing platform teams (Airbnb, Uber's early monorepo phase) |

```text
feature-drift-platform/
├── apps/                          # Independently deployable services (each has its own Dockerfile)
│   ├── api-gateway/
│   ├── ingestion-service/
│   ├── model-registry-service/
│   ├── baseline-service/
│   ├── alert-rule-service/
│   ├── notification-service/
│   ├── query-service/
│   ├── rbac-service/
│   ├── audit-service/
│   ├── billing-service/
│   └── web-dashboard/             # Frontend SPA
│
├── workers/
│   ├── stream-worker/
│   ├── batch-worker/
│   ├── backfill-worker/
│   └── notification-dispatch-worker/
│
├── packages/                      # Shared internal libraries (versioned, strict public API)
│   ├── drift-engine/               # Pure drift computation library (used by stream + batch workers, §18/§20)
│   ├── schema-contracts/           # Event schemas (Avro/Protobuf), OpenAPI specs — single source of truth
│   ├── rbac-policy/                 # Shared policy evaluation client
│   ├── observability-sdk/          # Standardized logging/metrics/tracing wrappers
│   ├── auth-middleware/
│   └── common-types/
│
├── sdks/                           # Public client SDKs (generated + hand-maintained)
│   ├── python-sdk/
│   ├── node-sdk/
│   └── go-sdk/
│
├── infra/
│   ├── terraform/                 # Cloud infra as code (per environment)
│   ├── kubernetes/                # Helm charts / manifests per app
│   └── ci-cd/
│
├── docs/
│   ├── architecture/              # This EDD and ADRs (Architecture Decision Records)
│   └── runbooks/                  # On-call runbooks per service
│
└── tools/
    ├── schema-codegen/
    └── local-dev-stack/            # docker-compose for full local environment
```

**Enforcement mechanism:** module boundaries in `packages/` are enforced via build-system visibility rules (e.g., Bazel `visibility` or Nx module boundaries) — `apps/ingestion-service` may depend on `packages/drift-engine` but `packages/drift-engine` may never depend on any `apps/*`, preventing circular coupling and preserving the "pure library" property required in §18/§20.

---

## 26. Technology Stack with Justification

| Layer | Technology | Justification | Key Alternative Considered |
|---|---|---|---|
| API/Service Language | Go (core services) | Excellent concurrency primitives for high-throughput ingestion, low memory footprint, fast startup (good for autoscaling), strong gRPC/Protobuf ecosystem | Java/Kotlin (more verbose, heavier JVM footprint per pod at this pod-count scale); Node.js (weaker CPU-bound throughput for validation-heavy ingestion path) |
| Drift Compute Library | Python (isolated, called via a compute microservice/RPC or a Go↔Python bridge for heavy statistical/ML detectors) | ML ecosystem (NumPy/SciPy/statistical libs, and future ML-based detectors from §20) is overwhelmingly Python-native; isolating it behind a service boundary prevents Python's GIL/perf limits from constraining the high-throughput ingestion path | Reimplementing statistical tests in Go (loses ecosystem, more maintenance for marginal perf gain in a component that's not the throughput bottleneck) |
| Event Bus | Apache Kafka (managed: Confluent Cloud / MSK) | Justified in depth in §17 | Pulsar (comparable but smaller ecosystem/hiring pool) |
| OLTP Database | PostgreSQL | Strong consistency, mature RLS support for multi-tenancy (§23), huge operational tooling maturity | MySQL (weaker native RLS/JSONB support) |
| Time-Series Store | ClickHouse-class columnar store (or TimescaleDB for simpler ops) | Handles high-cardinality time-range aggregation queries at the required scale; strong compression for cost control | InfluxDB (smaller ecosystem at this scale); raw Postgres partitioning (would require excessive manual partition management at billions of rows) |
| Object Storage | S3-compatible | Cheapest durable storage for raw archives/backfill source-of-truth; native integration with Spark/Flink-style batch compute | N/A — industry default |
| Cache | Redis | Sub-ms config/rate-limit lookups on hot path (§17, §22); pub/sub for suppression-window coordination | Memcached (no native TTL-rich data structures needed for suppression/dedup logic) |
| Stream Processing | Kafka Streams or Apache Flink | Native windowing, exactly-once/idempotent sink support, integrates directly with the Kafka backbone | Spark Structured Streaming (heavier for pure event-at-a-time low-latency processing; better suited to the batch path instead) |
| Batch/Workflow Orchestration | Temporal or Airflow-class orchestrator | Justified in §19 (retries, dependencies, visibility) | Bare cron + custom scripts (rejected — reinvents a workflow engine poorly) |
| Container Orchestration | Kubernetes | Industry-standard horizontal autoscaling (HPA/KEDA on custom metrics like consumer lag, §17.3), rolling deploys, multi-region support | Nomad (smaller ecosystem, less managed-cloud tooling) |
| API Gateway | A managed API gateway (e.g., Kong/Envoy-based) | Centralizes authN, rate limiting, routing without duplicating this logic in every service | Hand-rolled gateway (unnecessary reinvention) |
| Observability | OpenTelemetry (traces/metrics/logs) + a metrics backend (Prometheus/Mimir) + log aggregation (Loki/ELK-class) | Vendor-neutral instrumentation standard, avoids lock-in, correlates traces across all services via a single trace ID (§29) | Proprietary APM-only lock-in (rejected to preserve optionality) |
| Frontend | React + TypeScript SPA | Mature ecosystem for dashboard-heavy UIs, strong typing reduces integration bugs against the OpenAPI-generated client | N/A |


---

## 27. Scalability Strategy

**Target: 1,000+ models, 100M predictions/day (~1,157/sec avg, design for ~10–15K/sec burst).**

### 27.1 Ingestion Scaling
- Stateless ingestion pods behind the API Gateway, horizontally autoscaled on request rate + CPU.
- Schema validation uses cached (Redis) schemas — no per-request DB hit — keeping the hot path scaling linearly with pod count, not database connection limits.
- Kafka partition count sized for target parallelism (e.g., partitions ≥ max expected concurrent stream-worker consumers), with tenant-aware partition keys (§17.2) to avoid hot partitions from a single very large tenant.

### 27.2 Compute Scaling
- Stream workers autoscale on **consumer lag**, not just CPU (§17.3) — the correct scaling signal for a queue-fed system.
- Batch jobs scale horizontally via the orchestrator's worker pool (§19); heavy tenants' backfills are isolated to a separate pool (§18) so they scale independently without affecting steady-state streaming capacity.

### 27.3 Storage Scaling
- Time-series data is **downsampled over time**: 5-min raw granularity retained for 7–14 days, hourly rollups for 90 days, daily rollups beyond that (configurable per tenant tier) — bounding storage growth sub-linearly relative to raw ingestion volume.
- Object storage archives are partitioned by `tenant_id/date` for efficient lifecycle policies (e.g., move to cold/glacier tier after 90 days) and efficient backfill reads (only relevant date/tenant partitions are scanned).
- Postgres remains small by design (metadata/config only, §15.1) — it never needs to scale with prediction volume, only with tenant/model/rule count, which grows orders of magnitude slower.

### 27.4 Multi-Region & Noisy-Neighbor Isolation
- Per-tenant rate limiting (token bucket in Redis) enforced at the API Gateway prevents one tenant's burst from starving another's ingestion capacity.
- Tenant tiering (e.g., dedicated Kafka partitions or even dedicated worker pools for enterprise tenants above a volume threshold) provides a scaling escape valve for outlier tenants without re-architecting the shared pool.
- Read replicas for Postgres and geo-distributed TSDB clustering support future multi-region deployment for latency and data-residency requirements (compliance NFR, §6).

```mermaid
flowchart LR
    LOAD["Traffic Growth"] --> A["Add Ingestion Pods<br/>(stateless, linear scale)"]
    LOAD --> B["Add Kafka Partitions/Brokers"]
    LOAD --> C["Add Stream Worker Pods<br/>(scale on consumer lag)"]
    LOAD --> D["TSDB Downsampling + Sharding"]
    LOAD --> E["Object Storage — inherently elastic"]
```

---

## 28. Security Strategy

**Defense-in-depth across five layers:**

1. **Network:** Private VPC, no direct public access to databases/Kafka; API Gateway is the sole public ingress; mutual TLS between internal services (service mesh, e.g., Istio/Linkerd-class).
2. **Identity:** API keys hashed at rest with per-key scopes (§22); OIDC/SSO with optional MFA enforcement per enterprise tenant; short-lived JWTs for session auth.
3. **Authorization:** Centralized RBAC policy service (§23) + Postgres Row-Level Security as a second independent enforcement layer — a single-layer bug cannot leak data.
4. **Data:** Encryption at rest (KMS-managed keys, tenant-specific key option for enterprise tier) and in transit (TLS 1.2+ everywhere); PII/feature-value fields support tenant-configurable field-level encryption or hashing for sensitive features (e.g., a `ssn_last4` feature).
5. **Application:** Strict schema validation at ingestion (rejects malformed/oversized payloads before they reach any downstream system — a form of input-layer DoS protection); signed webhook payloads (HMAC) so tenants can verify outbound alert authenticity; rate limiting and quota enforcement per tenant and per API key.

**Audit & compliance:**
- Every mutating action produces an immutable audit event (§FR-11) written via the event bus so audit logging never blocks the originating request and can never be "conveniently skipped" by a code path forgetting to call it directly — it's a side effect of the event already being published for other consumers.
- Secrets (DB credentials, API signing keys) managed via a secrets manager (Vault/KMS-class), never in config files or environment variables checked into the monorepo.
- Regular dependency scanning (SCA) and container image scanning integrated into CI/CD (§30).

**Threat model highlights specific to this domain:**
- **Tenant-spoofing:** mitigated by deriving `tenant_id` exclusively from the authenticated principal (API key/JWT claim), never trusting a client-supplied tenant identifier in the request body/path (§24).
- **Cross-tenant data inference via timing/error-message side channels:** mitigated by uniform error responses that never reveal whether a resource exists in *another* tenant (404 for both "doesn't exist" and "exists but not yours").
- **Malicious/malformed baseline uploads causing compute-resource exhaustion:** mitigated by resource quotas per backfill job and sandboxed/resource-limited compute for the drift-engine service (§20, §27).

---

## 29. Observability Strategy

**Three pillars, correlated by a single trace ID propagated through every hop (HTTP header → Kafka message header → worker log line):**

1. **Distributed Tracing (OpenTelemetry):** Every request from SDK → Gateway → Ingestion → Kafka → Stream Worker → TSDB write → Alert Engine → Notification is traced end-to-end, so a "why did my alert take 20 minutes to fire" question is answerable by one trace lookup instead of grepping five services' logs independently.
2. **Metrics (Prometheus/Mimir-class):** Golden signals (latency, traffic, errors, saturation) per service; **domain-specific metrics** critical to this platform specifically: Kafka consumer lag per topic/partition, drift-computation duration per detector type, alert-to-notification delivery latency, per-tenant ingestion rate (for both capacity planning and noisy-neighbor detection).
3. **Structured Logging (Loki/ELK-class):** JSON-structured logs with `trace_id`, `tenant_id`, `model_version_id` as indexed fields — enabling "show me all logs for tenant X's model Y drift computation in the last hour" without full-text scanning.

**SLOs and alerting-on-the-platform-itself** (the platform must observe its own health independently of the drift-detection product it sells):
- Ingestion availability SLO (99.95%) backed by a synthetic canary predication sent every minute per region.
- Consumer lag SLO alarms feed into the platform's own on-call rotation (dogfooding pattern — internally, the team's on-call setup mirrors what tenants configure via FR-6/FR-7).
- Dashboards separate "platform health" (for FDDP SRE) from "tenant-facing drift dashboards" (the product itself) — these must never be the same view, since a platform incident dashboard contains cross-tenant operational data.

```mermaid
flowchart LR
    REQ["Incoming Request"] -->|"trace_id injected"| SVC1["Service A"]
    SVC1 -->|"trace_id propagated"| SVC2["Service B"]
    SVC2 -->|"trace_id propagated"| SVC3["Kafka message header"]
    SVC3 --> W["Worker"]
    W --> OTEL["OTel Collector"]
    SVC1 --> OTEL
    SVC2 --> OTEL
    OTEL --> TRACES["Tracing Backend"]
    OTEL --> METRICS["Metrics Backend"]
    OTEL --> LOGS["Log Backend"]
```


---

## 30. Deployment Strategy

**CI/CD pipeline per deployable unit (§25 `apps/` and `workers/`), triggered by monorepo path-based change detection** (only rebuild/redeploy services whose owned paths changed, plus any dependents of a changed shared `packages/` library) — this preserves independent deployability despite the shared monorepo.

```mermaid
flowchart LR
    PR["Pull Request"] --> CI["CI: Lint, Unit Tests, Contract Tests"]
    CI --> BUILD["Build Container Images<br/>(only affected services)"]
    BUILD --> SCAN["Security Scan (SCA + image scan)"]
    SCAN --> STAGE["Deploy to Staging"]
    STAGE --> E2E["E2E + Load Test Suite"]
    E2E --> CANARY["Canary Deploy (5% traffic, one region)"]
    CANARY --> MONITOR["Automated Canary Analysis<br/>(error rate, latency vs baseline)"]
    MONITOR -->|"healthy"| ROLLOUT["Progressive Rollout (25% → 50% → 100%)"]
    MONITOR -->|"regression"| ROLLBACK["Automatic Rollback"]
```

**Why canary + progressive rollout over big-bang deploys:** at 1,000+ models and 100M predictions/day, a bad ingestion-service deploy affects every tenant simultaneously. Canary analysis (comparing error rate/latency of the new version against the stable baseline on a small traffic slice) catches regressions before they're tenant-visible at scale, and automated rollback removes dependence on a human noticing in time.

**Environment strategy:** local (docker-compose full stack, §25 `tools/local-dev-stack`) → staging (production-like, synthetic tenants) → production (multi-region). Contract tests (using the shared `schema-contracts` package, §25) run in CI to catch breaking changes to event schemas or the public API **before** merge, since ingestion/stream-worker schema mismatches are a particularly dangerous class of bug in an async, decoupled architecture (a producer and consumer can silently disagree on schema for hours before anyone notices, given the decoupling described in §11).

**Database migrations:** expand/contract pattern (additive migration → dual-write/backfill → cutover → cleanup) to support zero-downtime schema changes on the OLTP store, given the availability NFR (§6) applies to the whole platform including deploys.

---

## 31. Risks & Engineering Trade-offs

| Risk / Trade-off | Impact | Mitigation |
|---|---|---|
| **Lambda architecture (stream+batch) complexity** (§14) | Two computation paths to maintain, risk of divergence | Shared drift-engine library (§18/§20) used by both; batch is authoritative and reconciles stream approximations |
| **Kafka operational complexity** (§17) | Requires dedicated platform/infra expertise | Use managed Kafka (Confluent Cloud/MSK) rather than self-hosting the cluster, trading cost for reduced ops burden |
| **Eventual consistency between ingestion and dashboard visibility** | A tenant sends a prediction and doesn't see it reflected in drift metrics instantly | Explicit 202-Accepted contract (§13.1) sets correct expectations; dashboard shows "processing lag" indicator rather than pretending real-time |
| **Noisy-neighbor risk in shared multi-tenant infrastructure** | One tenant's burst degrading others | Per-tenant rate limits, tenant-aware Kafka partitioning, tiered dedicated-pool option for large tenants (§27.4) |
| **Cost of dual storage (TSDB + Object Storage + Postgres)** | Higher operational/licensing cost than a single database | Justified by access-pattern mismatch (§15.1); cost controlled via downsampling/tiered storage (§27.3) |
| **Statistical drift metrics can produce false positives on naturally noisy features** | Alert fatigue erodes trust in the platform | Hybrid static/dynamic thresholds (§21), suppression windows, and severity escalation logic |
| **Concept drift requires ground truth, which many tenants may not/cannot supply promptly (or at all)** | Concept drift detection coverage gap for label-scarce tenants | Platform degrades gracefully to data/prediction drift only when labels are absent; concept drift is additive, not a hard dependency |
| **Monorepo build/CI scaling as team grows** | CI times increase, potential for accidental coupling despite module boundaries | Path-based selective builds (§30), enforced dependency-direction rules (§25), periodic architecture review (ADRs) |
| **Python drift-compute service as a potential throughput bottleneck** (§26) | Statistical/ML compute is CPU-heavy and Python has GIL constraints | Isolated as its own horizontally-scaled service (multi-process, not multi-threaded), never in the synchronous ingestion path |
| **Backfill jobs are resource-intensive and tenant-triggered (self-service)** | A large backfill could be used (accidentally or abusively) to exhaust shared compute | Separate worker pool with per-tenant concurrency/resource quotas (§18, §19) |

---

## 32. Future Improvements

- **Advanced ML-based drift detectors** (domain classifier/discriminator approach, §20) as a premium tier, once default statistical detectors have proven adoption and trust.
- **Automated retraining trigger integration** — webhook/event that can kick off a tenant's own retraining pipeline directly on sustained drift, closing the loop from "detect" to "remediate."
- **Explainability layer** — automatically surface *which* features contributed most to an overall drift alert (feature-importance-weighted drift scores) to speed up root-causing.
- **Anomaly-aware baselines** — baselines that automatically exclude known anomalous periods (e.g., a Black Friday spike) from "normal" reference statistics, rather than requiring fully manual baseline curation.
- **Federated/on-prem data plane** — for regulated tenants who cannot send raw feature data off-premises, allow a "bring your own compute" mode where only aggregated drift scores (not raw data) leave the tenant's environment, connecting to FDDP as a control plane only.
- **Cross-model drift correlation** — detect when drift in one upstream feature-producing model correlates with drift in multiple downstream consumer models (useful in large orgs with shared feature stores).
- **Native feature-store integrations** (Feast, Tecton) to auto-register features and baselines rather than requiring manual schema registration.

---

## 33. Complete Development Roadmap

**Phase 0 — Foundations (Weeks 1–4)**
Monorepo scaffolding (§25), CI/CD skeleton, local-dev-stack, schema-contracts package, core Postgres schema + RBAC/tenant model, Auth service (API keys + basic OIDC).

**Phase 1 — Ingestion & Storage Backbone (Weeks 5–8)**
Ingestion Service (validation + Kafka produce), Kafka topic/partition setup, raw archival to Object Storage, Model Registry Service, Baseline Service (static baselines only).

**Phase 2 — Core Drift Engine (Weeks 9–13)**
Drift-engine shared library (PSI, KS-test, Chi-Squared, JS-divergence — §20 numeric/categorical detectors), Stream Worker Pool consuming and writing to TSDB, basic Query Service + minimal dashboard (read-only, no alerting yet).

**Phase 3 — Alerting (Weeks 14–17)**
Alert Rule Service, Alert Engine (static thresholds, dedup/suppression), Notification Service (email + webhook first, Slack/PagerDuty next), audit logging via event bus.

**Phase 4 — Batch Reconciliation & Concept Drift (Weeks 18–22)**
Workflow orchestrator integration, daily rollup jobs, ground-truth ingestion + join, concept drift metrics (accuracy/AUC + change-point detection), backfill/reprocessing API + isolated worker pool.

**Phase 5 — Multi-Tenancy Hardening & Scale Validation (Weeks 23–26)**
Row-Level Security rollout, per-tenant rate limiting, load testing to 100M/day-equivalent synthetic traffic, consumer-lag-based autoscaling tuning, chaos testing (kill workers/brokers, verify no data loss).

**Phase 6 — Enterprise Readiness (Weeks 27–30)**
SSO/SAML, dynamic thresholds, tiered dedicated worker pools for large tenants, data retention/export tooling, SOC 2 audit-trail hardening, multi-region groundwork.

**Phase 7 — Polish & GA (Weeks 31–34)**
Full SDK suite (Python/Node/Go), OpenAPI-generated docs, dashboard UX polish, advanced detector (MMD/embeddings) as opt-in beta, public API rate-limit/quota self-service, launch.

---

*End of Engineering Design Document. Per instructions, no code or pseudocode has been produced. This document is submitted for architectural review and approval before any implementation phase begins.*
