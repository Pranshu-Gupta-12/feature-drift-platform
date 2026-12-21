# ADR-0021: Narrow the alert engine login

**Status:** **Accepted** (owner, 2026-12-20, Task 31 T31-01); Task 31 is
**complete** (owner, 2026-12-20, T31-13). The owner decided the scope on
2026-12-20 (decisions A1–A3, `FDDP_Next\ALERT_ENGINE_NARROWING_SCOPE.md`).
Migration `0032` is approved for deployment (T31-12).
**Date:** 2026-12-20
**Scope:** the alert engine's database login, `fddp_alert_engine`;
`packages/audit` (`Prepare`); migration `0032`.
**Amends:** ADR-0012 (grant matrix: the alert engine's login holds no table
privilege), ADR-0015 A2 (the last worker login on `app.tenant_id` is
narrowed; `fddp_app`, test only, is the only one left) and ADR-0020 W2 (its
second ticket).
**Related:** ADR-0005, ADR-0006, ADR-0008, ADR-0019, ADR-0020.

## Context

ADR-0020 narrowed five worker logins to `SECURITY DEFINER` functions that
take the tenant from stored rows, and left the alert engine to its own
ticket (W2). Until now `fddp_alert_engine` could read rules, model versions,
alerts and evaluation state, write alerts, state, the alert-event outbox,
the audit outbox and the quarantine, and lock rules, for any tenant: each
evaluation sets `app.tenant_id` from the Kafka event, and row-level security
trusts it (threat T2). The engine is multi-tenant by design, so a stolen
password can always do its job for any tenant; the aim, as in ADR-0020 W1,
is that it can do nothing more.

## Decision

**A1 — one function per step.** The engine keeps its decision logic in Go,
its one transaction per measurement event and its crash hooks between the
steps (`rules_locked`, `alert_written`, `audit_written`, `outbox_written`,
`before_commit`). Each statement becomes a call to one definer function of
`0032`; none reads `app.tenant_id`, and the engine no longer sets it. A
whole-evaluation function (b) or one function per outcome (c) would have
rewritten logic that runs #40–#45 proved, and removed crash points.

| Function | Replaces | Tenant from | Refused |
|---|---|---|---|
| `alert_engine_rules` | rule query, `FOR NO KEY UPDATE OF r` | the rules (the event tenant must own them, as before) | — |
| `alert_engine_states` | state query | the rules | — |
| `alert_engine_lock_open` | open-alert lock, `FOR UPDATE` | the alert | — |
| `alert_engine_alert_new` | alert insert; threshold and comparison from the locked rule | the rule | missing rule (23503), second open alert (23505) |
| `alert_engine_alert_evidence` | both evidence updates (stream, concept) | the alert | alert not open (42501) |
| `alert_engine_alert_reminder` | both reminder updates (stream, concept) | the alert | alert not open (42501) |
| `alert_engine_state_upsert` | both state upserts (stream, concept) | the rule | missing rule (23503) |
| `alert_engine_outbox_add` | alert-event outbox insert | the alert | missing alert (23503), bad kind (23514) |
| `alert_engine_audit_add` | `audit.Record` for the engine | the alert; actor fixed to system `alert-engine` | another tenant's alert, an action other than `alert.created` / `alert.reminder_issued`, a digest that does not match the payload (42501) |
| `alert_engine_quarantine_add` | quarantine insert (`ON CONFLICT DO NOTHING`) | — (no tenant-owned table) | — |

The error codes are those the replaced statements raised, so the engine's
retry-or-quarantine classification (ADR-0008 D15) is unchanged; 42501 marks
the refusals the old statements could not express.

**A2 — the engine's own audit function.** The engine builds and validates
its audit record exactly as before, through a new `audit.Recorder.Prepare`
(every check `Record` makes before SQL, no SQL), and writes it through
`alert_engine_audit_add`. The request-path services keep `Record`
unchanged. Writing the record inside the alert function (b) would have
removed the crash point between alert and audit; keeping the
`audit_outbox` insert (c) would have left the login able to write audit
records for any tenant.

**A3 — naming and evidence.** Task 31, this ADR, migration
`0032_alert_engine_functions.sql` (no metrics-database migration), package
r45, checklist `Task_31_Alert_engine_login`, database check
`db-0032-alert-engine-login`. `fddp_app`, the test-only login the pinned
kits run the alert engine as, may execute all ten functions (including the
audit one, which the engine itself calls; `fddp_app` already inserts into
`audit_outbox`), so the kits run the new code unchanged (ADR-0020 W3).

### Database

`0032` adds the ten functions, grants them to `fddp_alert_engine` and
`fddp_app`, revokes every table and sequence privilege of
`fddp_alert_engine` (including the rule-lock column grant and the
`audit_outbox` insert), and checks at the end that none remains. It is
fail-closed: a missing login, or a `fddp_alert_engine` with an unsafe
attribute, a role membership or an owned table, stops it before any change.
No table, column or policy changes; policies naming the login stay and are
inert. `concept_queue_claim` and `concept_queue_finish` (`0030`) are
unchanged.

## Consequences

- A stolen `fddp_alert_engine` password can only do the alert engine's job:
  read and lock a version's rules for the tenant that owns them, raise or
  update alerts, state and notification intents for a rule or open alert
  whose id it knows (always under that rule's tenant), write the engine's
  two audit actions about such an alert, and quarantine records. It can no
  longer list or read other tenants' rows or write audit records of other
  kinds.
- The notification intent's payload is still built by the engine; the
  function checks its tenant column against the alert, not the bytes. The
  router reads the alert by id and routes on the alert's tenant (`0031`).
- Every worker login is now narrowed; `fddp_app` (test only) is the last
  login on `app.tenant_id`.
- Behaviour, events, payloads and audit records are unchanged.
- **Not done here:** the relay login `fddp_alert_relay`, which reads and
  marks every tenant's outbox by design; signed tenant proofs in events.

### What a deployment needs

- Deploy the alert engine first; then apply `0032` as a superuser after
  `0024` and `0030`, in the same window. Until `0032` is applied the new
  engine's evaluations fail and are retried, never quarantined (a missing
  function is 42883, not a privilege error), and its Kafka offsets do not
  advance.
- **No previous engine may still run when `0032` is applied.** Its
  statements would be refused with 42501, which it classifies as permanent
  (ADR-0008 D15), so it would quarantine the events it reads instead of
  retrying them.

## Alternatives considered

- **One whole-evaluation function** (A1 b) or **one per outcome** (A1 c).
- **Audit inside the alert function** (A2 b) or **keeping the audit insert**
  (A2 c).
- **A crash step over Kafka** (A3 b): the crash paths already run as the
  narrowed login in the engine's own tests.

## Verification

Task 31 checklist (`Task_31_Alert_engine_login.md`):
`db-0032-alert-engine-login` (no table privilege; the execute matrix;
probes with the engine's password; tenant from the stored rows; audit and
open-alert refusals; fail-closed); the updated grant matrix, login probes
and isolation assertions; the engine's repository, audit, end-to-end, relay
and concept suites as `fddp_alert_engine`, including every crash point;
`concept-alert-e2e` and `notify-e2e` with the narrowed engine; the pinned
kits and Task 20 unchanged as `fddp_app`.

**Run #46** (r45, 2026-12-20) passed every automated Task 31 row: `0032`
applied and re-ran unchanged; `fddp_alert_engine` holds no table, column or
sequence privilege and executes only its ten functions and the concept
queue's two; with its password, direct reads and writes were refused, the
tenant came from the stored rule or alert, and the audit function accepted
only the engine's own records; the engine's 80 Go tests, crash points
included, passed as `fddp_alert_engine`; `app.tenant_id` opened nothing for
it (42501); `concept-alert-e2e` and `notify-e2e` passed with the narrowed
engine; Task 20 passed with the changed engine run as `fddp_app`.
**Limits:** a stolen engine password can still do the engine's own job for
any tenant; `fddp_app` stays on the old path and may execute every engine
function; the crash paths are proven by the Go tests as the narrowed login,
not over real Kafka; no previous engine may run when `0032` is applied.
