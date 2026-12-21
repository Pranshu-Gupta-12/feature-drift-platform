# apps/billing-service

**Status:** Empty scaffold — not yet implemented.

**Purpose (EDD §12):** Meters ingestion volume asynchronously from the
event stream for usage-based billing. Never on the ingestion hot path.

**Planned language:** Go (per EDD §26 and ADR-0001).

**Depends on (when implemented):** Kafka (local dev stack), Core
PostgreSQL schema (usage_counters, §15.2).
