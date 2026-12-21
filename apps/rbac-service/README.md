# apps/rbac-service

**Status:** Empty scaffold — not yet implemented. (The Phase 0, Task 7
deliverable — the canonical RBAC policy definition — now exists at
`packages/rbac-policy/policy.yaml`; this service itself, which will load
and evaluate that policy at runtime, remains future work beyond Task 7.)

**Purpose (EDD §12, §23):** Single centralized authority for
"can principal X do action Y on resource Z" — every other service calls
this rather than re-implementing authorization logic. Backed by
PostgreSQL Row-Level Security as a second, independent enforcement layer.

**Planned language:** Go (per EDD §26 and ADR-0001).

**Depends on (when implemented):** Core PostgreSQL schema, Tenant model
(Phase 0 Tasks 5–6), and the canonical policy definition at
`packages/rbac-policy/policy.yaml` (Phase 0, Task 7) — this service is
expected to load that file's role/resource/action matrix rather than
re-deriving it.
