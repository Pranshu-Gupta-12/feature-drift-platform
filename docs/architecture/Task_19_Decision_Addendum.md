# Task 19 Decision Addendum — Alert Engine (Revision 2)

| | |
|---|---|
| **Phase** | Phase 1, revised after owner review. Read-only: nothing was implemented, and no repository file was changed. |
| **Status** | **Revised — awaiting explicit owner authorization for Phase 2.** |
| **Inputs** | `Task_19_Scope_Specification_Alert_Engine.md`; the EDD; the Task 18 remediated checkpoint (SHA-256 `0040930217cda968e960251fa3a56278ccd46f23080e0983906a2c4210795d5f`); the implementation prompt, including its continuation (§3.1 items 10–13 through "Immediate instruction") |
| **Supersedes** | Revision 1 of this addendum, and the scope specification's §17, §18 and §19 where they differ |
| **Location** | Delivered outside the repository. On Phase 2 authorization it is added at `docs/architecture/Task_19_Decision_Addendum.md` (now on the allowlist). |

---

## 0. Revision log and owner decisions incorporated

| # | Owner decision (from the prompt continuation) | Where it lands |
|---|---|---|
| O1 | **D12 revised:** alert creation and lifecycle changes require compliance audit records. Do not fall back to no audit. Stop if immutable records cannot be guaranteed. | D12 rewritten (§5); the audit-capability changes are on the allowlist (§6); new criteria AE-71 to AE-79; assessment in §5 D12-G |
| O2 | **0018/0019 boundary:** 0019 may be developed against the checkpoint schema (which contains 0018). That is not approval to deploy either migration. | §2, D14, §7 header |
| O3 | **Real-Kafka completion gate:** AE-65 to AE-68 must pass on a real broker before Task 19 is fully complete. `kfake` results never substitute. Without a broker, mark them NOT RUN and keep Task 19 *pending external verification*. | D18 rewritten; AE-55 is now the gate criterion |
| O4 | **Reminders kept:** same `alert_id`; a distinct, deterministic event id for each reminder interval; none for acknowledged alerts; test the exact expiry boundary and duplicate relay delivery | D5, D11; AE-10, AE-35, AE-60 |
| O5 | The addendum and ADR-0008 go into `docs/architecture/`, with ADR-0008 kept Proposed | §6 |
| O6 | Prompt continuation received (old Q8): retry classification, tenant-first queries, shutdown, bounded resources, deterministic replay | D8, D15; AE-24, AE-48, AE-49, AE-64 |
| O7 | Stream-worker changes: read the stored rows back from TimescaleDB for an already-persisted window; chunk at ≤ 1,000 measurements; prove that chunking, ordering, keys and watermarks cannot silently skip measurements; stop and explain if an extra mechanism is needed | §4 gap **G1** and its proposed mechanism (D2) |
| O8 | Acceptance criteria: one contiguous, traceable list built from AE-01 to AE-55 plus AE-56 to AE-68 | §8 (AE-01 to AE-80) |

**New in Revision 2 from re-inspection:**

- **G1:** a measurement-skip gap in the stream worker, plus its mechanism.
- **G2:** a frozen `packages/audit` test checks that every registered action has a test case. Adding actions therefore requires adding entries to that test's case list.
- **G3:** `audit.ErrWrite` drops the PostgreSQL error code, so audit-insert database failures cannot be split into transient and permanent.

---

## 1. Baseline verification

These results are unchanged from Revision 1; every check ran on disposable copies.

| # | Check | Result | Evidence |
|---|---|---|---|
| B1 | Archive SHA-256 | **PASS** | `0040930217cda968e960251fa3a56278ccd46f23080e0983906a2c4210795d5f` (expected); the upload is byte-identical to the delivered checkpoint |
| B2 | Archive integrity | **PASS** | `unzip -t`: no errors; 320 files |
| B3 | Tree vs checkpoint | **PASS** | Fresh extraction is identical (`diff -r`) to the working copy. No `.git`, so byte identity is the cleanliness evidence. |
| B4 | Go suites on real PostgreSQL 16 + TimescaleDB 2.15.2, real Redis 7, `kfake` | **PASS** | auth-middleware 90, rbac-policy 11, model-registry 32, ingestion 75, archival-worker 44, baseline-service 67, stream-worker 129, query-service 131, audit 60, audit-service 77, alert-rule-service 68. **784 passed, 0 failed, 0 skipped**; vet, build and gofmt clean |
| B5 | drift-engine pytest | **PASS** | 155 passed |
| B6 | ruff (drift-engine, stream-worker bridge) | **PASS** | All checks passed |
| B7 | `tools/verify-structure.sh` | **PASS** | 98 passed, 0 failed |
| B8 | markdownlint-cli2 v0.13.0 | **PASS (baseline-equal)** | 57 pre-existing findings, the same as the Task 18 baseline |
| B9 | Dashboard chain | **NOT RUN** | No dependency installation in Phase 1; the dashboard is not touched |
| B10 | Real Kafka / MinIO | **NOT RUN** | No real broker or object store in this environment |

**Environment note.** The local PostgreSQL cluster and two Redis instances (ports 6380 and 6379) were started because the container had restarted. Their configuration matches the previous sessions. The first run skipped 9 tests because of a Redis auth mismatch; it was corrected and re-run. No repository file changed.

## 2. Migration 0018 and the 0018/0019 boundary (O2)

| Item | Finding / rule |
|---|---|
| 0018 approval | **No evidence of approval.** ADR-0006 is *Proposed*, and no sign-off is recorded. |
| 0018 applied | Only in this session's disposable local `fddp` database (applied 2026-10-15 08:05 UTC by the remediation run). |
| 0019 development | 0019 is developed and tested **on top of the checkpoint schema 0001–0018**. Its number assumes 0018 keeps its position. |
| Deployment | **Not approved for either migration.** `migrate.sh` applies every pending file in order, so deploying 0019 to a database without 0018 would also apply 0018. Any deployment of 0019 therefore needs a 0018 decision first. 0019's header comment, `packages/db-schema/README.md` and ADR-0008 must say this. |
| Dependency | 0019 uses no object that 0018 creates. If 0018 is rejected or renumbered, 0019 is renumbered and nothing else changes. |

## 3. Confirmed Task 18 and audit state

Unchanged from Revision 1.

- **Task 18.** CRUD only (ADR-0007, Proposed). 68 tests pass. `feature_name`, `metric_type` and `model_version_id` are immutable after creation. Updates are last-write-wins. Rules on deprecated versions are allowed. A referenced delete returns 409 (any 23503).
- **Audit (ADR-0006, Proposed).** The same-transaction outbox flows to the relay, then to object storage plus `audit.events`, then to the sink, then to append-only `audit_log_pointers`. Real Kafka/MinIO verification is NOT RUN. AUD-02 is PASS with a pattern-based residual; the scope prompt calls it "unresolved", and that mismatch remains recorded.
- **Isolation.** Application-level only: RLS trusts the caller-settable `app.tenant_id`; `fddp_app` is shared; there are no tenant-consistent foreign keys; TimescaleDB chunks are exposed (ADR-0004, ADR-0005).

## 4. Corrections and gaps

| # | Finding | Resolution |
|---|---|---|
| C1 | An already-persisted window is never recomputed (`flush` returns at the `Exists` pre-check), so its event can only be rebuilt from stored rows | `metricsWriter.ReadWindow`: read the window's `computed_by='stream'` rows under the window's tenant, using the existing `fddp_metrics_app` SELECT grant. The event is built **only** from these rows or from the rows just committed. It is never recomputed and never partial. |
| C2 | No bound on features per version was found, so events could exceed 1 MiB | Deterministic chunking at ≤ 1,000 measurements (D2) |
| C3 | The `metricsSink` interface change affects the stream-worker test fakes | Fakes in `helpers_test.go` / `worker_test.go` are on the allowlist |
| C4 | Reminders for acknowledged alerts | Never sent (O4) |
| C5 | 23503/23505 are races, not poison | Retried (D15) |
| C6 | Serialization point | Rule rows are locked `FOR NO KEY UPDATE` in id order (D8) |
| C7 | Second EDD copy at the repository root | Both frozen |
| C8 | 0013 grants `fddp_app` an explicit table list (no default privileges) | New tables get explicit grants only |
| **G1** | **Measurement skip under publish retry.** `tracker.closeDue` (`window.go`) returns only windows whose `nextAttempt` is due. Suppose window *N* of a model version is in publish-retry backoff and window *N+1* of the same version comes due. *N+1* would then be published first. The engine's per-rule watermark would advance to *N+1*, and *N*, published later, would be dropped as stale. *N*'s measurements would be **silently skipped**. | **Publication ordering gate** (D2): before publishing window *W*, the worker checks its tracker for any non-terminal window with the same (partition, tenant, model version) and an earlier start. If one exists, *W* is not published yet. It stays CLOSING (it already blocks the frontier) and is retried on the next tick, through the read-back path. The check lives in the new `publisher.go`, reading tracker state from the same package; `window.go` is unchanged. Windows are produced synchronously, in start order, one at a time, so there is no in-flight reordering. Criteria AE-69 and AE-70. |
| **G2** | `packages/audit/redaction_test.go` `TestAUD02_EveryRegisteredActionAccepted` fails when the registry has more actions than `validEvents()` has cases | Adding the two alert actions requires **adding two entries** to `validEvents()`. Existing entries and assertions are unchanged. The other AUD-02 tests (`UnexpectedFieldsRejected` and others) then cover the new actions automatically. This is an addition to a frozen test file, on the allowlist (§6) and called out in the report. |
| **G3** | `audit.Recorder.Record` wraps database failures as `fmt.Errorf("%w: %v", ErrWrite, err)`, which loses the SQLSTATE | `ErrWrite` is treated as **retryable**: roll back and back off. A permanent database fault at the audit insert would therefore stall the partition instead of quarantining. This is visible as consumer lag and ERROR logs. Changing `packages/audit/audit.go` to preserve the code is **not** proposed (frozen); the owner may approve it separately. |

## 5. Decision resolutions

These are proposed. Decisions that changed in Revision 2 are marked **(rev 2)**. Each gives: choice · EDD/ADR consistency · affected · consequences · criteria.

| ID | Decision (short) | Changed |
|---|---|---|
| D1 | Standalone `workers/alert-engine/` (evaluator + relay; each loop can be enabled separately) | — |
| D2 / D19 | `DriftMetricsComputedEvent` on new topic `drift.metrics.computed`, published by the stream worker after the TSDB commit; read-back for already-persisted windows; chunked; **ordering gate (G1)** | **rev 2** |
| D3 | Evaluate `computed_by='stream'` only | — |
| D4 | One open alert per rule, enforced by a PostgreSQL partial unique index | — |
| D5 | Event-time suppression; NULL → 1h default; reminders at `window_end ≥ suppressed_until`; none when acknowledged; no escalation | **rev 2** (exact boundary, O4) |
| D6 | No auto-resolve | — |
| D7 | Severity `warning` only; counts recorded | — |
| D8 | One transaction per event; tenant set first; rule-row lock; per-rule watermark | — |
| D9 | No Redis | — |
| D10 | PostgreSQL-authoritative state | — |
| D11 | Alert-event outbox + relay → `alerts.triggered`; reminder event ids deterministic per interval | **rev 2** (O4) |
| **D12** | **Compliance audit of alert creation and reminders through `packages/audit`, in the same transaction** | **rev 2 (O1)** |
| D13 | `fddp_app` for evaluation; new fail-closed `fddp_alert_relay` | — |
| D14 | 0019 as in §7; developed on top of 0018; not deployable without approval | **rev 2 (O2)** |
| D15 | Quarantine-then-commit; explicit retry classes, including audit errors | **rev 2** |
| D16 | Disabled, changed or deleted rule semantics; cascade on state only | — |
| D17 | Deprecated versions evaluated | — |
| **D18** | **AE-65 to AE-68 on real Kafka are completion gates** | **rev 2 (O3)** |
| D20 | No SLO asserted | — |
| D21 | No Alerts API or RBAC change | — |
| D22 | Baseline-statistics producer is a separate dependency | — |
| D23 | Platform audit items stay open; they now *affect* Task 19 through D12 | **rev 2** |

### D2 / D19 — Measurement input (rev 2)

- **Contract.** A new file, `packages/schema-contracts/events/v1/drift_metrics_computed_event.proto`:

  ```proto
  message DriftMetricsComputedEvent {
    EventMetadata metadata = 1;
    string model_version_id = 2;
    google.protobuf.Timestamp window_start = 3;
    google.protobuf.Timestamp window_end = 4;
    string computed_by = 5;                     // "stream"
    int32 chunk_index = 6;                      // 0-based
    int32 chunk_count = 7;                      // >= 1
    repeated DriftMeasurement measurements = 8; // sorted by (feature_name, metric_type), unique pairs
  }
  message DriftMeasurement { string feature_name = 1; string metric_type = 2; double value = 3; int64 sample_count = 4; }
  ```

- **Field rules.**
  - `event_id` is a UUIDv5 (standard-library SHA-1) over `drift-metrics|tenant|model_version|window_start|computed_by|chunk_index/chunk_count`.
  - `tenant_id` is the tenant of the persisted window.
  - `occurred_at` is `window_end`.
  - `trace_id` is the window's first observed trace id, when valid.
- **Key.** Lowercase hex SHA-256 of `lower(tenant):lower(model_version_id)`.
- **Topic.** Created if missing, never modified. Partitions and replication are configurable (defaults 6 and 1).
- **Publication order per window** (in `consumer.go` `flush`):
  1. Commit the TSDB rows (unchanged).
  2. **Ordering gate (G1).** Defer the window while an earlier non-terminal window of the same (partition, tenant, model version) exists.
  3. Build the chunks from the committed or read-back rows.
  4. Produce each chunk synchronously, in index order, with acks=all.
  5. Mark the window terminal.

  The frontier on `predictions.raw` therefore never passes a persisted window whose events are not all acknowledged. SKIPPED, COMPLETED_EMPTY and FAILED_PERMANENT windows publish nothing; their gaps are fine.
- **Failures.**
  - *Transient* publish error: the window stays CLOSING and is retried with backoff through the read-back path.
  - *Permanent* error (authorization, invalid topic, record too large): fatal exit, offset uncommitted. This follows the existing bridge-fatal policy.
- **No-skip argument** (verified by AE-56, AE-69, AE-70):
  - *Chunks.* Chunks of one window carry disjoint (feature, metric) pairs. Each rule matches exactly one (feature, metric) pair, so it sees at most one measurement per window, whatever the chunk order.
  - *Key.* The key keeps one model version on one partition, and the engine consumes a partition in order.
  - *Producer.* The gate plus synchronous production delivers windows to that partition in start order. A window the engine sees with `window_start ≤ watermark` has therefore already been evaluated (a republish or duplicate), not skipped.
  - *Rebalance.* During a stream-worker rebalance, the new owner replays from the committed frontier, which lies before any unpublished window. It re-forms windows in order.
- **Consistency.** Implements EDD §11 STREAM→ALERTENGINE and §21's trigger. **Explicit deviations:** §17.2 (five topics; stream workers → `alerts.triggered`) and the schema-contracts README ("exactly five topics"). Both are recorded in ADR-0008. Changes the frozen Task 16 stream worker **only** within the §6 allowlist; measurement processing and commit-frontier semantics are preserved.
- **Criteria.** AE-36, AE-37, AE-42, AE-56, AE-57, AE-65, AE-69, AE-70.

### D5 — Suppression and reminders (rev 2, O4)

- **Time base.** Event time only (`window_end`). `W` is the rule's `suppression_window`, or `ALERT_ENGINE_DEFAULT_SUPPRESSION_WINDOW` (default `1h`, same grammar) when it is NULL.

| Case | Effect |
|---|---|
| First breach, no open alert | Insert the alert (`new`, `warning`); `suppressed_until = window_end + W`; `last_notified_at = window_end`; outbox `new`; **audit `alert.created`** |
| Breach, open alert, `window_end < suppressed_until` | Evidence only: `last_*` and `breach_count + 1`. No notification, no audit record (see D12). |
| Breach, alert `new`/`escalated`, `window_end ≥ suppressed_until` (**boundary inclusive**) | Evidence; outbox `renotify` (status NEW, same `alert_id`); `suppressed_until = window_end + W`; `last_notified_at = window_end`; **audit `alert.reminder_issued`** |
| Breach, alert `acknowledged` | Evidence only. **Never reminded.** |
| Escalation | Not implemented (D7) |

- **Boundary tests.** With 5-minute windows and `W` = 1h: a breach at `window_end = suppressed_until − 5m` gives no reminder; a breach at `window_end = suppressed_until` gives exactly one.
- **Criteria.** AE-09, AE-10, AE-11, AE-12, AE-60.

### D11 — Notification handoff (rev 2, O4)

- **Outbox.** `alert_event_outbox` is written in the evaluation transaction.
- **Event id.** `event_id` = UUIDv5 over `alert-event|alert_id|kind|window_start`.
  - The `new` event and each reminder interval have **distinct, deterministic** ids.
  - A retry of the same interval reproduces the same id. The outbox's `UNIQUE (event_id)` is the backstop.
- **Relay** (`fddp_alert_relay`, audit-relay pattern):
  - picks `ORDER BY attempts, seq … FOR UPDATE SKIP LOCKED`;
  - produces with acks=all;
  - keys by hex SHA-256 of `lower(tenant):lower(model_id)`;
  - adds a trace header;
  - marks the row published on acknowledgement;
  - on a transient error, records attempts and a sanitized `last_error`;
  - on a permanent error, sets `quarantined_at`.
- **Delivery.** At-least-once. A crash between the broker ack and marking the row published re-publishes the **same** `event_id`. Consumers deduplicate on `event_id`.
- **Conflict recorded.** EDD §18 puts a notification-side dedup/suppression filter there. The engine owns suppression; notification workers deduplicate deliveries only.
- **Criteria.** AE-32 to AE-35, AE-62, AE-63, AE-68.

### D12 — Compliance audit of alert lifecycle (rev 2, O1)

**D12-A Choice.** The engine records compliance audit events through the existing `packages/audit` `Recorder`:

- **In the same PostgreSQL transaction** as the alert insert or update, the evaluation state and the alert-event outbox row;
- with principal `audit.NewSystemPrincipal(<event tenant>, "alert-engine")` (actor type `system`);
- with the measurement event's trace id, when valid (`audit.WithTraceID`).

**D12-B Audited actions** (new resource type `alert`):

| Action | When | Payload (allowlisted fields only) |
|---|---|---|
| `alert.created` (snapshot) | A new alert is inserted | `after`: `id`, `alert_rule_id`, `model_version_id` (UUID); `status`, `severity`, `comparison_at_trigger`, `first_window_start`, `window_end`, `suppressed_until` (string; RFC 3339 for times); `threshold_at_trigger`, `observed_value` (number) |
| `alert.reminder_issued` | A reminder is issued (an outbox `renotify` row) | `before` / `after`: `suppressed_until`, `last_notified_at` (string, RFC 3339) |

- **Not audited:** evidence-only updates inside the suppression window (`last_seen_at`, `last_observed_value`, `last_window_start`, `breach_count`). These are observations, not lifecycle changes; auditing them would mean one compliance record per breaching window per rule. **Owner confirmation required (Q3).**
- **Lifecycle changes the engine does not make:** escalation (D7) and resolution (D6). User acknowledge and resolve actions belong to the future Alerts API task, which must audit them.
- **Feature names are deliberately excluded** from alert audit payloads. The alert links to its rule through `alert_rule_id`, and the rule's `alert_rule.created` record already carries the feature name. This means tenant free text never reaches the credential-pattern check, so an alert cannot fail audit because of a feature name.

**D12-C Exact audit-capability changes** (allowlisted in §6; anything else means stop and ask):

1. `packages/audit/schema.go`: add `alertCreatedFields` and `alertReminderFields`, and the registry entry `"alert": {"alert.created": {fields: alertCreatedFields, snapshot: true}, "alert.reminder_issued": {fields: alertReminderFields}}`. No existing entry changes.
2. `packages/audit/redaction_test.go`: add the two actions to `validEvents()` (G2). There are no other edits.
3. `packages/audit/alert_actions_test.go` (new): accepted shapes; feature-name and other extra fields rejected; Before/After rules for each action.
4. `packages/audit/README.md`: allowlist table and "actions in use".
5. **No change** to `apps/audit-service`. The sink validates `action` and `resource_type` by pattern (`sink.go` `actionPattern`/`resourcePattern`), and the `audit_outbox` CHECKs are patterns (0016), not enumerations, so the new actions need no database or sink change. AE-77 verifies this.

**D12-D Transactional behaviour.** The engine runs alert write → audit `Record` → outbox insert → state upsert → commit, all in one transaction. Any failure rolls back everything. **There is no alert, reminder or notification without its audit record, and no audit record without the change.** The retry and replay idempotency comes from the watermark (D8), so a committed change is audited exactly once. A rolled-back attempt leaves nothing behind; `Record`'s random event id has no effect in that case.

**D12-E Audit failure classes** (part of D15):

| Error | Class | Action |
|---|---|---|
| `audit.ErrWrite` (database failure; SQLSTATE lost, G3) | Retryable | Roll back, back off, do not commit the offset. A persistent fault stalls the partition (visible). |
| `audit.ErrInvalidEvent`, `audit.ErrTenantMismatch` | Permanent (programming error) | Roll back, quarantine the measurement record with reason `audit_rejected`, log at ERROR, then commit. No alert is created. |

**D12-F Consistency.** Implements FR-11 for system-generated alert lifecycle changes, under the owner's interpretation. **Explicit deviation from ADR-0006's resource set** (configuration resources only), recorded in ADR-0008. ADR-0006 itself is not edited.

**D12-G Immutability assessment.** This determines whether to stop.

| Guarantee | Provided? | Basis |
|---|---|---|
| Atomic with the change | **Yes** | Same transaction (D12-D); testable locally (AE-73) |
| Producer cannot alter or read queued audit rows | **Yes (runtime roles)** | `fddp_app` has INSERT only on `audit_outbox` (0016); the relay can update delivery columns only |
| Stored audit index append-only | **Yes (runtime roles)** | `audit_log_pointers` triggers and grants (0017) |
| Tamper-proof against the table owner, a superuser or the object-store administrator | **No** | No hash chain or WORM/object lock in the platform (ADR-0006 limitation); application-level trust |
| End-to-end delivery to object storage + `audit.events` verified on real infrastructure | **No (NOT RUN)** | Platform dependency: the audit real-Kafka/MinIO kit has not been run |

- **Assessment.** The engine can give alert audit records **exactly the same immutability guarantee FR-11 audit records already have for Task 18**: atomic, append-only for runtime roles, application-level trust. It cannot give more without platform changes outside Task 19. I am **not** treating this as a stop condition, because it matches the existing accepted-for-implementation audit design.
- **If "immutable" must mean tamper-evident against administrators, or must be verified on real MinIO/Kafka before Task 19 completes, this is a blocker. The owner must say so (Q2).**

**D12-H Affected.** `workers/alert-engine/repository_pgx.go` and its module dependency on `packages/audit` (an internal module, `replace ../../packages/audit`, no new external dependency); the four `packages/audit` paths above.

**D12-I Criteria.** AE-21, AE-30, AE-31, AE-71 to AE-79.

### D14 — Migration (rev 2, O2)

- **Choice.** `0019_alert_engine_state.sql` exactly as in §7. It is developed and tested on top of 0001–0018 and is **not approved for deployment**. Its header states the 0018 ordering dependency.
- **Required test databases:**
  1. empty, 0001–0019 applied;
  2. an existing Task 18 database, at 0018 with Task 18 rules and an alert fixture, then 0019 applied;
  3. re-run;
  4. a pre-existing duplicate-open-alert state;
  5. a pre-existing unsafe `fddp_alert_relay` role.
- **Criteria.** AE-44 to AE-46, AE-80.

### D15 — Retry and quarantine classes (rev 2)

| Class | Examples | Action |
|---|---|---|
| Invalid record | Undecodable; non-UUID ids; bad window; `computed_by` not stream/batch; metric outside the four; non-finite or out-of-domain value; bad chunk fields; duplicate (feature, metric); record > 1 MiB | Quarantine, then commit. **If the quarantine insert fails, retry and never commit.** |
| Permanent processing error | SQLSTATE class 22, 23514, 42501; `audit.ErrInvalidEvent` / `ErrTenantMismatch` | Roll back, quarantine (with reason), ERROR log, commit |
| Retryable | Connection loss, timeouts, 40001, 40P01, 23503, 23505, `audit.ErrWrite`, broker errors | Back off from 1 s, doubling to 30 s, indefinitely. The partition stalls; the offset is not committed. **Never quarantined.** |

Tenant identity is validated as a UUID and set with `SET LOCAL` **before** any tenant-owned query. The quarantine insert is the only statement without a tenant, and it touches no tenant-owned table.

### D18 — Real-infrastructure verification (rev 2, O3)

- **AE-65, AE-66, AE-67 and AE-68 are completion gates.** They run only against a real Kafka broker. `kfake` results are reported separately and never counted as evidence for these four.
- **Phase 2 procedure:**
  1. Probe once for a reachable real broker; the dev-stack Kafka needs the `kafka` hosts-file workaround.
  2. If one is reachable, run the gates and record their output.
  3. If not, mark them **NOT RUN** with the exact blocker, deliver an owner-run kit **outside the repository** (audit-kit pattern), and report Task 19 as **"implemented, pending external verification"**, never "complete".
- **Separate platform dependency.** Real-infrastructure delivery of the alert *audit* records (Kafka + MinIO, AE-79) is not one of the owner's four gates. It is recorded as a platform dependency together with the existing audit kit, unless the owner adds it as a gate (Q2).

### D23 — Platform audit items (rev 2)

Because of D12, Task 19 now **depends** on the audit capability: the outbox in 0016, relay delivery and append-only pointers. The open items keep their status and are restated in the Task 19 report:

- 0018 sign-off;
- real Kafka/MinIO NOT RUN;
- the pattern-based AUD-02 residual;
- G3.

Unchanged decisions D1, D3, D4, D6–D10, D13, D16, D17 and D20–D22 keep their Revision 1 text, condensed in the summary table above.

## 6. Final proposed file allowlist

P = provisional: the exact hunks are fixed during implementation; any other file means stop and ask.

### 6.1 New files

| Path | Purpose |
|---|---|
| `workers/alert-engine/go.mod`, `go.sum` | Module. External dependencies only at already-pinned versions (pgx v5.5.5, franz-go v1.18.0, kadm v1.14.0, kfake `v0.0.0-20241015012055-0a9996b613b1` for tests, protobuf v1.34.2). Internal: `packages/audit` via `replace`. **No new external dependency.** |
| `workers/alert-engine/main.go`, `config.go`, `config_test.go` | Wiring, configuration, signals |
| `workers/alert-engine/event.go`, `event_test.go` | Decoding and validation |
| `workers/alert-engine/evaluate.go`, `evaluate_test.go` | Pure comparison and suppression logic |
| `workers/alert-engine/uuid.go`, `uuid_test.go` | UUIDv5 (standard library) |
| `workers/alert-engine/repository_pgx.go` | Tenant transaction, rule lock, state, alerts, audit, outbox, quarantine |
| `workers/alert-engine/consumer.go` | Consumer group, commit after the database commit, retry classes |
| `workers/alert-engine/relay.go`, `kafka.go` | Outbox relay, producer, ensureTopic |
| `workers/alert-engine/helpers_test.go`, `integration_test.go`, `relay_test.go`, `audit_test.go`, `e2e_test.go` | Tests (real PostgreSQL, `kfake`) |
| `workers/alert-engine/gen/generate.sh`, `gen/eventsv1/{common,alert_triggered_event,drift_metrics_computed_event}.pb.go` | The module's own bindings |
| `workers/alert-engine/README.md` | Behaviour, configuration, limitations |
| `workers/stream-worker/publisher.go`, `publisher_test.go` | Chunking, ordering gate, read-back publication |
| `workers/stream-worker/gen/eventsv1/drift_metrics_computed_event.pb.go` | Bindings |
| `packages/schema-contracts/events/v1/drift_metrics_computed_event.proto` | Contract |
| `packages/db-schema/migrations/0019_alert_engine_state.sql` | §7 |
| `packages/audit/alert_actions_test.go` | D12-C item 3 |
| `docs/architecture/ADR-0008-alert-engine.md` | Status **Proposed** |
| `docs/architecture/Task_19_Decision_Addendum.md` | This document (O5) |

### 6.2 Modified files

| Path | Change |
|---|---|
| `workers/stream-worker/consumer.go` | `metricsSink.ReadWindow`; `flush` calls the publisher before `terminal` for persisted and already-persisted windows |
| `workers/stream-worker/metrics_writer.go` | `ReadWindow` (read-only tenant transaction) |
| `workers/stream-worker/config.go`, `main.go` | Topic, partitions, replication, publish timeout; producer options on the existing client; ensureTopic |
| `workers/stream-worker/helpers_test.go`, `worker_test.go`, `metrics_writer_test.go`, `config_test.go`, `e2e_test.go` (P) | Fakes implement `ReadWindow`; new cases only; no existing expectation changed |
| `workers/stream-worker/gen/generate.sh`, `README.md` | New proto; documentation of publication, frontier and the ordering gate |
| `packages/audit/schema.go` | D12-C item 1, additions only |
| `packages/audit/redaction_test.go` | D12-C item 2: two `validEvents()` entries only (G2) |
| `packages/audit/README.md` | D12-C item 4 |
| `packages/schema-contracts/README.md` | Six topics; deviation noted |
| `packages/db-schema/README.md` | 0019, `fddp_alert_relay`, the 0018 ordering dependency |
| `tools/verify-structure.sh` | `./workers/alert-engine/go.mod` in `ALLOWED_GO_MODULES` |
| `.github/workflows/go.yml` | `workers/alert-engine/**` in both path lists |
| `docs/architecture/README.md` | Index entries for ADR-0008 and the addendum |

### 6.3 Must remain byte-identical

- Both EDD copies; ADR-0001 to ADR-0007 (including ADR-0006, despite D12).
- `apps/**`, including `audit-service`, `alert-rule-service`, `query-service`, `ingestion-service`, `web-dashboard`.
- `packages/auth-middleware/**`, `packages/rbac-policy/**`, `packages/drift-engine/**`.
- In `packages/audit`, everything except the four paths above: in particular `audit.go`, `validate.go`, `canonical.go`, `audittest/**`, `audit_test.go`, `integration_test.go`, `go.mod`, `go.sum`.
- Every existing `.proto`; `openapi.yaml`; migrations 0001–0018; `timeseries/**`; both `migrate.sh`; `tools/local-dev-stack/**`.
- Stream-worker `window.go`, `event.go`, `bridge.go`, `baseline_store.go`, `bridge/**`, existing `gen/eventsv1/*.pb.go`, `go.mod`, `go.sum`.

## 7. Final proposed migration design — `0019_alert_engine_state.sql`

The design is unchanged from Revision 1 apart from the header. D12 needs no schema change, because `audit_outbox` (0016) already accepts any `resource_type`/`action` matching its patterns, and `fddp_app` already has its INSERT policy.

```sql
-- 0019_alert_engine_state.sql — Task 19 Alert Engine state.
-- Additive. Developed against the checkpoint schema 0001–0018. NOT approved
-- for deployment: migrate.sh applies pending files in order, so deploying
-- 0019 also applies 0018, which awaits owner sign-off. 0019 uses no object
-- created by 0018. Run as the table owner; one transaction.
BEGIN;

-- 0. Fail closed.
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM alerts WHERE status IN ('new','escalated','acknowledged')
              GROUP BY alert_rule_id HAVING count(*) > 1) THEN
    RAISE EXCEPTION '0019: some alert rules have more than one open alert; resolve them before applying this migration';
  END IF;
END $$;
-- + fddp_alert_relay creation block, verbatim pattern of 0016 (LOGIN NOSUPERUSER
--   NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS; refuse unsafe attributes,
--   memberships or table ownership; no password).

-- 1. Alert evidence.
ALTER TABLE alerts
  ADD COLUMN first_window_start    TIMESTAMPTZ,
  ADD COLUMN last_window_start     TIMESTAMPTZ,
  ADD COLUMN last_seen_at          TIMESTAMPTZ,
  ADD COLUMN last_observed_value   DOUBLE PRECISION,
  ADD COLUMN breach_count          INTEGER NOT NULL DEFAULT 1,
  ADD COLUMN suppressed_until      TIMESTAMPTZ,
  ADD COLUMN last_notified_at      TIMESTAMPTZ,
  ADD COLUMN threshold_at_trigger  DOUBLE PRECISION,
  ADD COLUMN comparison_at_trigger TEXT,
  ADD CONSTRAINT alerts_breach_count_positive CHECK (breach_count >= 1),
  ADD CONSTRAINT alerts_comparison_at_trigger_valid
      CHECK (comparison_at_trigger IS NULL OR comparison_at_trigger IN ('gt','gte','lt','lte')),
  ADD CONSTRAINT alerts_last_observed_value_finite CHECK (last_observed_value IS NULL OR (
      last_observed_value <> 'NaN'::double precision AND last_observed_value <> 'Infinity'::double precision
      AND last_observed_value <> '-Infinity'::double precision)),
  ADD CONSTRAINT alerts_threshold_at_trigger_finite CHECK (threshold_at_trigger IS NULL OR (
      threshold_at_trigger <> 'NaN'::double precision AND threshold_at_trigger <> 'Infinity'::double precision
      AND threshold_at_trigger <> '-Infinity'::double precision)),
  ADD CONSTRAINT alerts_window_order CHECK (first_window_start IS NULL OR last_window_start IS NULL
      OR last_window_start >= first_window_start);
CREATE UNIQUE INDEX uq_alerts_one_open_per_rule ON alerts (alert_rule_id)
  WHERE status IN ('new','escalated','acknowledged');

-- 2. Per-rule evaluation state (watermark).
CREATE TABLE alert_rule_evaluations (
  alert_rule_id        UUID PRIMARY KEY REFERENCES alert_rules(id) ON DELETE CASCADE,
  tenant_id            UUID NOT NULL REFERENCES tenants(id),
  last_window_start    TIMESTAMPTZ NOT NULL,
  last_value           DOUBLE PRECISION NOT NULL CHECK (last_value <> 'NaN'::double precision
                         AND last_value <> 'Infinity'::double precision AND last_value <> '-Infinity'::double precision),
  last_breached        BOOLEAN NOT NULL,
  consecutive_breaches INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_breaches >= 0),
  updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_alert_rule_evaluations_tenant_id ON alert_rule_evaluations (tenant_id);
ALTER TABLE alert_rule_evaluations ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON alert_rule_evaluations
  USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
GRANT SELECT, INSERT, UPDATE ON alert_rule_evaluations TO fddp_app;

-- 3. Notification outbox.
CREATE TABLE alert_event_outbox (
  seq            BIGSERIAL PRIMARY KEY,
  event_id       UUID NOT NULL UNIQUE,
  tenant_id      UUID NOT NULL REFERENCES tenants(id),
  alert_id       UUID NOT NULL REFERENCES alerts(id),
  kind           TEXT NOT NULL CHECK (kind IN ('new','renotify')),
  payload        BYTEA NOT NULL CHECK (octet_length(payload) BETWEEN 1 AND 65536),
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  published_at   TIMESTAMPTZ,
  attempts       INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  last_error     TEXT CHECK (last_error IS NULL OR length(last_error) <= 512),
  quarantined_at TIMESTAMPTZ
);
CREATE INDEX idx_alert_event_outbox_deliverable ON alert_event_outbox (attempts, seq)
  WHERE published_at IS NULL AND quarantined_at IS NULL;
ALTER TABLE alert_event_outbox ENABLE ROW LEVEL SECURITY;
CREATE POLICY alert_event_outbox_insert ON alert_event_outbox FOR INSERT TO fddp_app
  WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
GRANT INSERT ON alert_event_outbox TO fddp_app;
GRANT USAGE ON SEQUENCE alert_event_outbox_seq_seq TO fddp_app;
CREATE POLICY alert_event_outbox_relay ON alert_event_outbox FOR ALL TO fddp_alert_relay
  USING (true) WITH CHECK (true);
GRANT SELECT ON alert_event_outbox TO fddp_alert_relay;
GRANT UPDATE (published_at, attempts, last_error, quarantined_at) ON alert_event_outbox TO fddp_alert_relay;

-- 4. Poison evidence (the audit_sink_quarantine pattern of 0018; writer fddp_app).
CREATE TABLE alert_engine_quarantine (
  id              BIGSERIAL PRIMARY KEY,
  topic           TEXT NOT NULL CHECK (length(topic) BETWEEN 1 AND 249),
  kafka_partition INTEGER NOT NULL CHECK (kafka_partition >= 0),
  kafka_offset    BIGINT NOT NULL CHECK (kafka_offset >= 0),
  reason          TEXT NOT NULL CHECK (length(reason) BETWEEN 1 AND 512),
  record_value    BYTEA NOT NULL CHECK (octet_length(record_value) <= 1048576),
  record_sha256   TEXT NOT NULL CHECK (record_sha256 ~ '^[0-9a-f]{64}$'),
  event_id        TEXT CHECK (event_id IS NULL OR length(event_id) <= 64),
  tenant_id       TEXT CHECK (tenant_id IS NULL OR length(tenant_id) <= 64),
  quarantined_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (topic, kafka_partition, kafka_offset, record_sha256)
);
ALTER TABLE alert_engine_quarantine ENABLE ROW LEVEL SECURITY;
CREATE POLICY alert_engine_quarantine_insert ON alert_engine_quarantine FOR INSERT TO fddp_app WITH CHECK (true);
CREATE POLICY alert_engine_quarantine_conflict_check ON alert_engine_quarantine FOR SELECT TO fddp_app USING (true);
GRANT INSERT ON alert_engine_quarantine TO fddp_app;
GRANT SELECT (topic, kafka_partition, kafka_offset, record_sha256) ON alert_engine_quarantine TO fddp_app;
GRANT USAGE ON SEQUENCE alert_engine_quarantine_id_seq TO fddp_app;
-- + BEFORE UPDATE OR DELETE (row) and BEFORE TRUNCATE (statement) triggers
--   raising 'alert_engine_quarantine is append-only', as for audit_sink_quarantine.
COMMIT;
```

### 7.1 Migration review against the prompt's §3.2 rules

| Rule | How the design meets it |
|---|---|
| Compared with the actual schema and history | Checked against 0007, 0008, 0013, 0016, 0017, 0018 and the local `schema_migrations` (0001–0018) |
| 0018 status | §2; deployment not approved |
| RLS and least privilege on new tenant tables | `tenant_isolation` on state; producer and relay policies on the outbox; column grants on quarantine and outbox |
| One open alert per rule enforced by PostgreSQL | `uq_alerts_one_open_per_rule` |
| Crash before / after commit | One transaction (alert + audit + outbox + state); offset after commit; watermark makes redelivery a no-op |
| Foreign-key deletion vs Task 18 | State `ON DELETE CASCADE`, so a rule with only state is deletable (204). `alerts` FK unchanged, so a rule with alerts still returns 409. The outbox references `alerts`, not rules. |
| No weakened constraints | Nothing dropped or narrowed; 0001–0018 untouched |
| No claim of database-enforced tenant consistency | New tables carry `tenant_id` without tenant-consistent foreign keys; isolation stays application-level and is documented as such |
| Approved audit integration | Uses the 0016 `audit_outbox` in the same transaction; no schema change needed (§7 header) |
| Required tests | AE-44, AE-45, AE-46, AE-80, AE-19, AE-20, AE-26, AE-28, AE-39, AE-62 |

## 8. Final acceptance-criteria list (AE-01 to AE-80)

- IDs are contiguous with no duplicates.
- **Origin** gives traceability: S = scope specification AE-xx; A1 = addendum revision 1; R2 = revision 2.
- None has been evaluated.
- Infrastructure: PG = PostgreSQL 16 (0001–0019); TS = TimescaleDB; K = `kfake`; RK = **real Kafka**; S3e = local S3 emulator; MinIO = real MinIO.

| ID | Requirement | Verification | Expected | Infra | Origin |
|---|---|---|---|---|---|
| AE-01 | Only enabled, same-tenant rules of the version are evaluated | Seed mixed rules | Only those | PG, K | S01 |
| AE-02 | A rule change applies to the next event | PATCH or disable, then an event | New values used | PG, K | S02 (rev) |
| AE-03 | No Redis dependency | Inspect `go.mod` and configuration; run with no Redis | No Redis client; works | none | S03 (repurposed) |
| AE-04 | gt / gte / lt / lte | Below, equal, above | Exact | none | S04 |
| AE-05 | Exact feature and metric match; four metrics; long names ignored | Mismatch cases | No match; others quarantined | PG, K | S05 |
| AE-06 | Non-finite or out-of-domain values rejected | NaN, ±Inf, PSI < 0, ks > 1 | Quarantined | PG, K | S06 |
| AE-07 | First breach creates one alert with evidence | One breach | One `new`/`warning` row with trigger values | PG, K | S07 |
| AE-08 | No breach → no alert, outbox or audit | Non-breach | Only the state row | PG, K | S08 |
| AE-09 | Inside W: evidence only | Consecutive breaches < W | One alert; no outbox or audit row | PG, K | S09 |
| AE-10 | Reminder at the exact boundary | `suppressed_until − 5m` vs `= suppressed_until` | None / exactly one; same `alert_id`; distinct deterministic `event_id` per interval | PG, K | S10 (rev, O4) |
| AE-11 | Event-time determinism | Replay into a fresh database | Identical rows | PG, K | S11 |
| AE-12 | NULL W → configured default | NULL rule; invalid default | 1h applied; startup error | PG | S12 |
| AE-13 | No escalation | Large breach | Stays `warning`, never `escalated` | PG, K | S13 (rev) |
| AE-14 | Recovery does not resolve | Breach, then non-breach | Open; consecutive = 0 | PG, K | S14 |
| AE-15 | Resolved → next breach opens a new alert | Fixture | Second `new` alert | PG, K | S15 |
| AE-16 | Duplicate delivery is a no-op | Same event 3× | One alert, outbox row, audit record | PG, K | S16 |
| AE-17 | Older window ignored | Newer, then older | Counted no-op | PG, K | S17 |
| AE-18 | `batch` no-op; unknown `computed_by` quarantined | Both | As stated | PG, K | S18 |
| AE-19 | Concurrent engines produce one effect | Two engines, duplicated events | One alert, one audit record | PG, K | S19 |
| AE-20 | Database enforces one open alert | Direct second INSERT, including concurrently | 23505 | PG | S20 |
| AE-21 | Atomicity of alert + audit + outbox + state | Fault after each step | Nothing committed; redelivery succeeds | PG, K | S21 (rev, D12) |
| AE-22 | Offset committed only after the database commit | Crash hooks before and after commit | No loss, no duplicate | PG, K | S22 |
| AE-23 | Database outage → retry, stall | Database down | Recovery, no loss | PG, K | S23 |
| AE-24 | Quarantine before commit; quarantine failure → no commit | Invalid records; database down during quarantine | As stated | PG, K | S24 (rev, O6) |
| AE-25 | Tenant from the event only; tenant set before tenant queries | Cross-tenant event; statement-order check | No cross-tenant write; `SET LOCAL` first | PG, K | S25 (rev, O6) |
| AE-26 | RLS WITH CHECK enforced | Forced mismatched write | 42501 → quarantine | PG | S26 |
| AE-27 | Malformed tenant never reaches SQL | Non-UUID tenant | Quarantined | PG, K | S27 |
| AE-28 | Grants exactly as §7 | Role probes | Match | PG | S28 |
| AE-29 | No HTTP; RBAC unchanged | Review; diff | As stated | none | S29 |
| AE-30 | Audit records exactly per D12-B | Count `audit_outbox` by action across all tests | `alert.created` per new alert; `alert.reminder_issued` per reminder; none otherwise | PG, K | S30 (rev, D12) |
| AE-31 | Audit capability changed only as in D12-C | Scripted diff of `packages/audit`, `apps/audit-service` | Only the four paths, additions only | none | S31 (rev, D12) |
| AE-32 | `AlertTriggeredEvent` correct | Consume | Mapping, key, trace header | PG, K | S32 |
| AE-33 | Outbox drains after an outage | Broker down, then up (`kfake`) | All published | PG, K | S33 |
| AE-34 | Outage never blocks evaluation | Broker down | Outbox grows | PG, K | S34 |
| AE-35 | Duplicate relay delivery keeps `event_id` | Crash after ack, before mark; second relay | Same `event_id`; consumer dedup works | PG, K | S35 (rev, O4) |
| AE-36 | Crash after the TSDB commit, before publish | Crash hook | Read-back publish after restart | PG, TS, K | S36 |
| AE-37 | Stream-worker regression, before and after | Full suite | ≥ 129 passed, 0 failed; no expectation changed | PG, TS, K | S37 |
| AE-38 | Task 18 regression | Suite | 68 passed, 0 failed | PG | S38 |
| AE-39 | Delete: state only → 204; with alerts → 409 | Task 18 API | As stated | PG | S39 |
| AE-40 | Disabled or changed rule with an open alert | Per D16 | As stated | PG, K | S40 |
| AE-41 | Deprecated version evaluated | Fixture | Alert | PG, K | S41 |
| AE-42 | Proto additive and valid | `protoc`; diff | New file only | none | S42 |
| AE-43 | Deterministic code generation | `generate.sh` ×2, both modules | Byte-identical | none | S43 |
| AE-44 | 0019 on an empty database, an existing Task 18 database, and re-run | `migrate.sh` | Applies once; skips on re-run; Task 18 data intact | PG | S44 (rev, O2) |
| AE-45 | 0019 fails closed on duplicate open alerts | Seed | Fails; no change | PG | S45 |
| AE-46 | 0019 refuses an unsafe `fddp_alert_relay` | Pre-create unsafe | Fails before change | PG | A1-46 |
| AE-47 | Safe logging | Capture all logs | No credentials, DSNs, payloads, feature values or feature names | PG, K | S47 |
| AE-48 | Graceful shutdown | SIGTERM mid-stream (engine and stream worker) | No partial commit; clean exit | PG, TS, K | S48 |
| AE-49 | Bounded resources | Backlog | Bounded by poll and chunk sizes; no SLO claim | K | S49 |
| AE-50 | Build hygiene | gofmt, vet, `build -mod=readonly`, `test -race` (12 modules) | Clean | — | S50 |
| AE-51 | Frozen regression | All suites, pytest, ruff (and the dashboard chain if dependencies are available) | Counts ≥ §1; 0 failed | PG, TS, Redis | S51 |
| AE-52 | Structure and allowlist diff | `verify-structure.sh`; scripted diff vs §6 | Only allowlisted paths | none | S52 |
| AE-53 | Documentation accurate | Review | Deviations, application-level isolation, at-least-once, 0018/0019 boundary, audit limits | none | S53 |
| AE-54 | Doc lint | markdownlint vs 57 | No new findings | none | S54 |
| AE-55 | **Completion gate:** AE-65 to AE-68 all PASS on real Kafka | Report | PASS, or Task 19 "pending external verification" | RK | S55 (repurposed, O3) |
| AE-56 | Deterministic chunking across chunk boundaries | > 1000 measurements; rules matching chunks 0 and 1; publish twice | Same chunks and ids; every matching rule evaluated once | PG, TS, K | A1-56 (rev) |
| AE-57 | Permanent publish error is fatal | Unauthorized or invalid topic | Non-zero exit; offset uncommitted | K | A1-57 |
| AE-58 | Evaluator and relay can be enabled separately | Configuration matrix | As stated | none | A1-58 |
| AE-59 | CI triggers | Review `go.yml` | Path present | none | A1-59 |
| AE-60 | Acknowledged alert never reminded | Ack fixture; breach ≥ boundary | No outbox or audit row | PG, K | A1-60 |
| AE-61 | Rule lock vs Task 18 concurrency | Parallel PATCH, DELETE, evaluation | No deadlock surfaced | PG | A1-61 |
| AE-62 | Relay least privilege | Probes | Outbox SELECT and delivery-column UPDATE only | PG | A1-62 |
| AE-63 | Relay quarantines undeliverable rows | Corrupt or oversize | `quarantined_at` set; others continue | PG, K | A1-63 |
| AE-64 | Retryable errors never quarantined | Inject 23503, 23505, 40001, `ErrWrite`, broker errors | Retried | PG, K | A1-64 (rev) |
| AE-65 | **Real broker:** topic creation and configuration; stream-worker publication (acks=all; advertised listeners) | Kit | PASS / NOT RUN | RK, PG, TS | A1-65 (gate) |
| AE-66 | **Real broker:** engine group offset commit and recovery after restart | Kit | PASS / NOT RUN | RK, PG | A1-66 (gate) |
| AE-67 | **Real broker:** two-engine rebalance, no duplicate alert | Kit | PASS / NOT RUN | RK, PG | A1-67 (gate) |
| AE-68 | **Real broker:** relay recovery and drain after an outage | Kit | PASS / NOT RUN | RK, PG | A1-68 (gate) |
| AE-69 | Publication ordering gate (G1) | Window *N* in publish backoff while *N+1* comes due | *N+1* not published before *N* | TS, K | R2 (O7) |
| AE-70 | No silent skip end to end | Transient publish failure on *N*; *N+1* breaches; recovery | Engine evaluates both *N* and *N+1* | PG, TS, K | R2 (O7) |
| AE-71 | `alert.created` audit record | New alert | One `audit_outbox` row: system actor `alert-engine`, resource `alert`, `after` per D12-B, trace id | PG, K | R2 (D12) |
| AE-72 | `alert.reminder_issued` audit record | Reminder | One row with `before`/`after` per D12-B | PG, K | R2 (D12) |
| AE-73 | Audit write failure: atomic and retried | Inject `ErrWrite` (failing recorder; database fault) | Nothing committed; offset uncommitted; one audit record after recovery | PG, K | R2 (D12) |
| AE-74 | Audit rejection | Inject `ErrInvalidEvent` / `ErrTenantMismatch` | Rollback; quarantine `audit_rejected`; no alert | PG, K | R2 (D12) |
| AE-75 | Audit payload allowlist | `packages/audit` tests | Feature name and extra fields rejected for both actions | none | R2 (D12) |
| AE-76 | `packages/audit` regression | Suite | ≥ 60 + new, 0 failed; `redaction_test.go` diff = two added cases only | PG | R2 (G2) |
| AE-77 | `apps/audit-service` regression and alert delivery | Suite (77); local scripted relay and sink run of alert audit rows with `kfake` + S3 emulator | 0 failed; alert records reach `audit_log_pointers` | PG, K, S3e | R2 (D12) |
| AE-78 | Audit immutability for runtime roles | `fddp_app`/engine UPDATE or DELETE on `audit_outbox` / `audit_log_pointers` for alert rows | Denied | PG | R2 (D12-G) |
| AE-79 | Alert audit delivery on real Kafka + MinIO | Audit kit | PASS / NOT RUN (platform dependency; a gate only if the owner says so) | RK, MinIO | R2 (D12-G) |
| AE-80 | Quarantine table append-only for every role | UPDATE, DELETE, TRUNCATE as owner and `fddp_app` | All fail | PG | R2 (O2 test list) |

**Completion rule.** Task 19 may be declared **fully complete** only when:

- every criterion is PASS;
- AE-65 to AE-68 are PASS on real Kafka;
- no unapproved file has changed.

Otherwise the report states **"implemented, pending external verification"**, or names the failing criteria.

## 9. Dependencies

| Dependency | Status | Effect |
|---|---|---|
| Phase 2 authorization (this revision) | Open | Blocks all implementation |
| Real Kafka broker | Unavailable here | AE-65 to AE-68 (gates) NOT RUN; Task 19 pending external verification |
| Real MinIO | Unavailable here | AE-79 NOT RUN (platform dependency) |
| 0018 sign-off | Open | Blocks deployment of 0018/0019, not development |
| Audit capability (ADR-0006 Proposed; G3) | Accepted for use, Proposed | D12 depends on it |
| Baseline-statistics producer | Not scheduled | No real end-to-end alerts; tests use fixtures |
| Notification Service; Alerts API + RBAC `alert` | Future | Alerts are published but not delivered; no acknowledge/resolve |
| Local Go module cache | Present | No network needed for dependencies |

## 10. Questions for the owner before Phase 2

| # | Question | Default if approved as written |
|---|---|---|
| Q1 | **Authorize Phase 2** on this revision: the decisions in §5, the migration in §7, the allowlist in §6 (including the stream-worker files, the four `packages/audit` paths, CI and `verify-structure.sh`) | — (required) |
| Q2 | Confirm that D12-G's immutability level suffices: atomic, append-only for runtime roles, application-level trust, real MinIO/Kafka delivery a platform dependency (AE-79 not a gate). If not, Task 19 is **blocked** on platform audit work. | Accept; AE-79 not a gate |
| Q3 | Confirm that evidence-only updates inside the suppression window are not audited (D12-B). The alternative is an `alert.evidence_updated` action, one record per breaching window per rule. | Not audited |
| Q4 | Accept G3 (`ErrWrite` treated as retryable) instead of changing `packages/audit/audit.go` to preserve SQLSTATE | Accept G3 |
| Q5 | Approve the ordering gate (G1) as the mechanism in place of a change to `window.go` | Approve |

Phase 1 (Revision 2) ends here. **Implementation will not begin until Q1 is explicitly authorized.**
