# ADR-0006: Platform Audit Capability

**Status:** Accepted (owner, 2026-12-10, review pack AUD-34 / R-04, after
run #9: guarantees G-1…G-10 tested and passing). The `fddp_app` forgery
limitation below remains open (T17-15, ADR-0005).
**Date:** Platform Audit Capability (prerequisite to Task 18)
**Scope:** `packages/audit`, `apps/audit-service`, OLTP migrations
`0016`–`0017`, an additive change to `events/v1/audit_event.proto`, and
the audit retrofit of the four existing mutating endpoints in
`apps/model-registry-service` and `apps/baseline-service`.

## Context

EDD FR-11 requires that "every mutating action … is recorded immutably
for compliance". §12 and §28 require that audit logging never blocks a
user request and is never skipped. §15.2 defines `audit_log_pointers`,
with full payloads in object storage and a pointer row for query, and
§17.2 defines the `audit.events` topic consumed by the Audit Service.
Before this ADR, nothing wrote audit records: `apps/audit-service` was an
empty scaffold, and `fddp_app` could update and delete
`audit_log_pointers`.

## Decision

| Id | Decision |
|---|---|
| AUD-D1 | **Transactional outbox.** A producer writes the audit event into `audit_outbox` in the same OLTP transaction as the mutation; a relay publishes afterwards. Requests depend only on the database they already use. |
| AUD-D2 | Full payload in object storage (`audit/<tenant>/<yyyy>/<mm>/<dd>/<event_id>.json`). `audit_log_pointers` holds the key (`event_ref`), a SHA-256 digest and query columns. |
| AUD-D3 | Shared Go module `packages/audit` (producer library) and deployable `apps/audit-service` with two independently enabled loops: relay (outbox → object storage → Kafka) and sink (Kafka → `audit_log_pointers`). |
| AUD-D4 | `fddp_app` has INSERT only on `audit_outbox`. New fail-closed roles: `fddp_audit_relay` (read the outbox, update its delivery columns) and `fddp_audit_writer` (insert and select `audit_log_pointers` under tenant RLS). |
| AUD-D5 | `audit_log_pointers` is append-only. INSERT, UPDATE and DELETE are revoked from `fddp_app`, and triggers reject UPDATE, DELETE and TRUNCATE for every role. Retention purge (FR-14) is out of scope. |
| AUD-D6 | `actor_subject` and `actor_type` (`oidc`, `api_key`, `system`) are always stored. `actor_id` is set only when an OIDC subject matches `users.sso_subject` in the same tenant. |
| AUD-D7 | `AuditEvent` gains `actor_type = 8` and `payload_sha256 = 9`. `actor_id` (field 2) carries the subject string. |
| AUD-D8 | Retrofit included: `model.created`, `model_version.created`, `model_version.status_updated`, `baseline.created`. |
| AUD-D9 | No audit read or export API. The `(tenant_id, created_at)` index makes one implementable later. |
| AUD-D10 | At-least-once relay and an idempotent sink keyed on the unique `event_id`, so exactly one stored record per event. Kafka key = `tenant_id`. |
| AUD-D11 | Published outbox rows are kept, with `published_at` set. No deletion. |
| AUD-D12 | Per-record `payload_sha256` in the outbox, the object metadata, the event and the pointer row. No hash chain. |
| AUD-D13 | Optional trace id from the request context; the relay sets the `trace_id` header and proto field. Empty when there is none. |
| AUD-D14 | `.github/workflows/go.yml` also triggers on `packages/audit/**` and `packages/db-schema/**`. |
| AUD-D15 | This ADR is ADR-0006; Task 18 uses the next number. |
| AUD-D16 | (Remediation) **Audit-safe field allowlist.** `packages/audit` registers every audited (resource type, action) with the exact fields its payload may carry and their JSON kinds. Unregistered actions, fields outside the allowlist, nested objects outside declared schema maps, sensitive key names nested inside a schema definition, and credential-like content in any key or string are rejected before any SQL, so the mutation rolls back (500). Nothing is silently redacted. Producers serialize dedicated audit DTOs. |
| AUD-D17 | (Remediation) **Quarantine instead of silent skip or starvation.** Migration `0018` adds `audit_outbox.quarantined_at` and the append-only `audit_sink_quarantine`. Undeliverable outbox rows are quarantined in place; the relay orders by `(attempts, seq)`; sink records that can never be stored are stored durably in quarantine before their offset is committed. |

### Integration contract

Producers call `audit.Recorder.Record(ctx, tx, principal, event)` inside
their tenant transaction, after the mutation and before commit. A failure
rolls the mutation back and returns 500. Only successful mutations are
recorded, and tenant and actor come only from the authenticated
principal. The full contract, with a worked example, is in
[`packages/audit/README.md`](../../packages/audit/README.md).

## Guarantees and their evidence

| Id | Guarantee | Verified by |
|---|---|---|
| G-1 | A committed mutation has exactly one outbox row and a rolled-back one has none. An outbox failure rolls the mutation back (500). | `packages/audit` integration tests (AUD-05…07); registry and baseline audit tests (AUD-26) |
| G-2 | A row is marked published only after the object is stored and Kafka acknowledged it with `acks=all`. A crash at any point leads to re-delivery, not loss. | `TestRelay_PublishesEvent`, `TestRelay_CrashSafety` |
| G-3 | One stored record per `event_id`. Object writes are idempotent. | `TestSink_Idempotent`, `TestRelay_CrashSafety`, `TestRelay_Concurrency` |
| G-4 | Offsets are committed only after the DB commit. A record that can never be stored (malformed, or refused by a permanent database error) is written to `audit_sink_quarantine` (position, reason, exact bytes, digest) and only then committed; while that write fails, the offset is not committed. | `TestSink_OffsetsAfterCommit`, `TestSink_MalformedEventsQuarantined`, `TestSink_QuarantineDurableBeforeOffsetCommit` |
| G-5 | Kafka, object storage or the audit service being down never fails a producing request; the backlog drains on recovery. | `TestProducerAvailability`, `TestRelay_OutageTolerance` |
| G-6 | No role can update or delete `audit_log_pointers` or `audit_sink_quarantine`. The relay never overwrites a stored object with different bytes; such a row is quarantined. | `TestIntegration_AuditLogPointersAppendOnly`, `TestIntegration_QuarantinePrivileges`, `TestRelay_RefusesToOverwriteDifferentObject` |
| G-7 | Producers cannot read the outbox. Each record is stored under its own tenant's RLS context, and a record's tenant equals the producing transaction's tenant. | `TestIntegration_ProducerLeastPrivilege`, `TestIntegration_TenantMismatch`, `TestSink_TenantIsolation` |
| G-8 | Concurrent relays (`FOR UPDATE SKIP LOCKED`) and sinks (group `audit`) store every event exactly once. A row that keeps failing transiently moves behind newer rows (`ORDER BY attempts, seq`) and cannot starve them; a permanently undeliverable row is quarantined. | `TestRelay_Concurrency`, `TestRelay_RepeatedTransientFailureDoesNotStarveOthers`, `TestRelay_PermanentProduceErrorQuarantined` |
| G-10 | No credential, authorization data or other secret enters an audit payload; tenant-defined names (a feature called `token`) are preserved. | `TestAUD02_*` (packages/audit), `TestIntegration_Audit_UnsafePayloadRollsBack` (registry), `TestIntegration_Audit_BaselinePayloadIsAllowlistedDTO` (baseline), `TestIntegration_AuditUnsafeFeatureNameRollsBack` (alert-rule) |
| G-9 | Payload ≤ 64 KiB, summary ≤ 512 bytes; relay batch ≤ 1000; backoff 1 s doubling to 30 s. | `TestRecord_ValidationBeforeSQL`, `TestLoadConfig_Invalid` |

Kafka is simulated in tests by franz-go's `kfake`, and object storage by
an in-process S3 fake. Separate multi-process runs used the real registry
and audit-service binaries, a TCP `kfake` broker and moto's S3 server,
including outages, emulated relay crashes and redelivery. **Neither a real
Kafka broker nor MinIO has been exercised**: the environment that built
this capability could not obtain the `apache/kafka` or `minio/minio`
images or binaries. A verification kit for the `tools/local-dev-stack`
services is delivered separately.

## Deviations from the implementation prompt

- `audit_outbox.payload` is `BYTEA`, not `JSONB`, so the stored bytes match
  their digest exactly.
- The generated protobuf code lives in `apps/audit-service/gen/eventsv1`,
  not `packages/audit/gen`. Only the audit service publishes or consumes
  `audit.events`, and keeping protobuf out of `packages/audit` avoids
  adding a dependency to every producing service.

## Consequences

- FR-11 holds for every mutating endpoint that exists today, and Task 18
  has a tested contract to follow.
- An oversized audit payload (> 64 KiB canonical JSON) is a failed audit
  write. For example, a model version with a very large feature schema now
  fails with 500 instead of being created unaudited.
- `audit_log_pointers` can no longer be cleaned up by any runtime role, so
  tests that write it use scratch databases.
- A mutation whose audit payload would carry credential-like content (for
  example a model description containing `password=…`, or a feature
  schema with a nested `api_key` field) now fails with 500 instead of being
  stored: the audit evidence cannot be recorded safely, so the change is
  not made. A new resource or field must be added to the allowlist before
  it can be audited.
- Quarantined outbox rows and sink records need an operator: a relay row is
  re-driven by clearing `quarantined_at` after the cause is fixed; sink
  quarantine rows are evidence for investigation.

## Limitations

- **Isolation is application-level.** RLS trusts the caller-settable
  `app.tenant_id`, and `fddp_app` is shared by all services. Any holder of
  the `fddp_app` credential can therefore write outbox rows for any tenant
  and actor. There are no tenant-consistent foreign keys. See
  [ADR-0005](ADR-0005-tenant-identity-hardening-proposal.md).
- There is no hash chain across records.
- No audit read or export API, no retention purge, and no tracing
  infrastructure.
- The integration tests need PostgreSQL and do not run in CI (they skip).
- Object immutability is enforced by the relay's behaviour, not by the
  bucket: any holder of the object-storage credentials could overwrite or
  delete payload objects (no Object Lock or versioning is configured). The
  digest in `audit_log_pointers` detects such a change.
- Credential detection is pattern-based (authorization headers, JWTs,
  private keys, URL credentials, `key=value` secrets, AWS key ids). A
  secret without a recognizable shape inside free text is not detected;
  the field allowlist limits which free-text fields exist at all.
