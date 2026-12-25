# packages/db-schema

**Status:** Implemented (Phase 0, Task 5 — schema/migrations/RLS
foundation; Task 6 — tenant lifecycle/configuration columns).

**Purpose (EDD §15.2, §23, §28):** The single source of truth for the
PostgreSQL OLTP schema — tenants, users, models, model versions,
baselines, alert rules, alerts, notification channels, API keys, audit
log pointers, and usage counters — plus the Row-Level Security
foundation for tenant isolation. Multiple service READMEs already refer
to this as a shared dependency ("Core PostgreSQL schema") rather than
owning their own copy of the schema, which is why this lives in
`packages/` (a shared library, same pattern as `packages/schema-contracts`)
rather than inside any single `apps/*` service.

This package is **schema + migrations only** — no application code, no
ORM models, no service logic. Tenant-management application logic
(Task 6), RBAC implementation (Task 7), and authentication (Task 8) are
explicitly out of scope here.

## Why this location (implementation decision)

EDD §25's folder tree doesn't name a migrations directory. But
`apps/model-registry-service/README.md`, `apps/rbac-service/README.md`,
and `apps/audit-service/README.md` all already say `Depends on: Core
PostgreSQL schema` — singular and shared, not per-service. That matches
`packages/`'s stated purpose ("Shared internal libraries... strict
public API") and mirrors how `packages/schema-contracts` already works
for Kafka/API contracts. Placed here as `packages/db-schema/`.

## Schema (EDD §15.2)

11 tables, in migration/dependency order:

| # | Table | Tenant-scoped via |
|---|---|---|
| 1 | `tenants` | is the tenant (own `id`) |
| 2 | `users` | `tenant_id` column (EDD-listed) |
| 3 | `models` | `tenant_id` column (EDD-listed) |
| 4 | `model_versions` | `tenant_id` column (**added**, see below) |
| 5 | `baselines` | `tenant_id` column (**added**, see below) |
| 6 | `alert_rules` | `tenant_id` column (**added**, see below) |
| 7 | `alerts` | `tenant_id` column (**added**, see below) |
| 8 | `notification_channels` | `tenant_id` column (EDD-listed) |
| 9 | `api_keys` | `tenant_id` column (EDD-listed) |
| 10 | `audit_log_pointers` | `tenant_id` column (EDD-listed) |
| 11 | `usage_counters` | `tenant_id` column (EDD-listed, composite PK) |

`drift_metrics` (EDD §15.3) is **not** here — it belongs to the separate
time-series store (TimescaleDB, already provisioned by Task 3's
`tools/local-dev-stack`), not this OLTP schema.

No `roles` table: EDD §15.2 models role as a `users.role` column, not a
separate table. A real role/permission model is Task 7 (RBAC).

### Tenant lifecycle & configuration (Task 6, `0014_add_tenant_lifecycle_and_settings.sql`)

EDD §15.2's conceptual `tenants` columns (`id, name, tier, region,
created_at`) don't cover two capabilities EDD §24's API surface
requires. Task 6 adds them additively, without rewriting Task 5's
`0002_create_tenants.sql`:

| Column | Type | Justification |
|---|---|---|
| `status` | `TEXT NOT NULL DEFAULT 'active'`, `CHECK (status IN ('active', 'suspended'))` | `POST /internal/tenants/{id}/suspend` (EDD §24) implies a tenant lifecycle state. Set by the operator's `workspace suspend` and `resume` commands (Task 40, ADR-0039). Only the two states the EDD actually evidences — no speculative `pending`/`deleted` states, no `suspended_at` timestamp. |
| `retention_policy` | `JSONB NOT NULL DEFAULT '{}'::jsonb` | `GET/PATCH /v1/tenant (settings, retention policy)` (EDD §24) and FR-14 ("Configurable retention windows per tenant tier") both name retention policy explicitly. Kept as its own column, not folded into a generic `settings` bucket — a deliberate choice to keep this responsibility explicit in the schema rather than an unstructured catch-all. |

Both are plain columns on an existing RLS-protected table — no RLS
policy changes were needed or made; `tenant_isolation` on `tenants` is
row-level and already governs every column on rows it governs.

### Denormalized `tenant_id`

`model_versions`, `baselines`, `alert_rules`, and `alerts` do **not**
list a `tenant_id` column in EDD §15.2's conceptual schema — they're
tenant-scoped only transitively, via their foreign-key chain up to
`models.tenant_id`. This package adds a direct `tenant_id` column to
each of those four tables anyway, because EDD §23 states the RLS
mechanism as `tenant_id = current_setting('app.tenant_id')` on "**every**
tenant-scoped table" — a literal per-table column predicate, not a
multi-level subquery up the FK chain. A denormalized column is what
makes that literal design possible.

**Known limitation:** nothing in this migration set enforces that a
row's denormalized `tenant_id` actually matches its parent chain's
tenant (e.g. that `model_versions.tenant_id` equals the owning model's
`tenant_id`). No trigger or constraint checks this. That consistency is
left to the future model-registry/baseline/alert-rule services (Task 6+)
to guarantee at write time. This is a deliberate, documented scope
boundary for Task 5, not an oversight. The alert-rule service (Task 18)
checks, in application code, that a new rule's model version belongs to
the caller's tenant and to the model in the path. **Since r7** migration
`0021` closes this limitation for the parent chains: composite foreign
keys `(tenant_id, <parent>_id)` now make the database enforce that
`model_versions`, `baselines`, `alert_rules`, `alerts`,
`alert_rule_evaluations` and `alert_event_outbox` rows belong to their
parent's tenant (see "Tenant consistency and active tenants" below).

### Other implementation decisions (EDD gives concept, not exact type)

- `users.role`: `CHECK` constraint against the 5 roles named in EDD §23
  (`owner`, `admin`, `ml_engineer`, `viewer`, `billing_admin`), stored as
  `TEXT` rather than a Postgres `ENUM` — cheaper to extend later (Task 7)
  than an enum type.
- `users.email` uniqueness is scoped to `(tenant_id, email)`, not global
  — the same email can plausibly belong to different tenants.
- `alert_rules.metric_type` / `.comparison` are `TEXT`, not enums — EDD
  §20 explicitly describes the detector catalog as pluggable/extensible.
- `model_versions.status`, `alerts.severity`/`.status`,
  `notification_channels.type` reuse the exact value sets Task 4's
  OpenAPI contract already fixed, rather than inventing different ones.
- `api_keys.hashed_key` is `UNIQUE` — it's the authentication lookup key
  (EDD §22), so it must identify exactly one key.

### Known gaps (flagged, not silently added)

EDD §15.2 does not list `created_at`/`updated_at` on `models`,
`model_versions`, `alert_rules`, or `notification_channels`. Per Task
5's instruction not to add speculative columns, none were added here,
even though most other tables in this same schema do have `created_at`.
This is table-by-table fidelity to the EDD's literal column list, not
an inconsistency — worth revisiting in a later task if audit/sorting
needs surface a real requirement for it.

Status today (r10): `models`, `model_versions` and `alert_rules` still have
no `created_at`/`updated_at`. `notification_channels` gained `created_at`
in migration `0020` (Task 20, with its delivery columns), so it is no
longer a gap.

## Row-Level Security (`0013_enable_rls.sql`)

Every one of the 11 tables above has RLS enabled with a single
`tenant_isolation` policy:

```sql
USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
```

(`tenants` uses its own `id` column in place of `tenant_id`, since a
tenant row *is* the tenant.)

### Security model and assumptions — read before connecting a service to this

1. **No authentication exists yet.** This migration set only builds the
   *database-side* mechanism. A future, authenticated service layer
   (Task 8+) is responsible for determining the caller's `tenant_id`
   from a verified credential (API key hash lookup / JWT claim — never
   from a client-supplied value, per EDD §28's tenant-spoofing
   mitigation) and setting it **per transaction**:

   ```sql
   SET LOCAL app.tenant_id = '<uuid>';
   ```

   before running any query on that connection. `SET LOCAL` (not plain
   `SET`) matters if the service uses a connection pooler in
   transaction-pooling mode (e.g. PgBouncer), so the setting can't leak
   across pooled connections between requests.

2. **Fail-closed by default.** `current_setting('app.tenant_id', true)`
   uses `missing_ok = true`, so an unset session variable evaluates to
   `NULL`, not an error — and `tenant_id = NULL` is never true in SQL.
   A service that forgets to set the tenant context sees **zero rows**
   on every tenant-scoped table, never all rows. This is the deliberate
   fail-safe property.

3. **RLS does not apply to the table owner** (the role these migrations
   run as) unless `FORCE ROW LEVEL SECURITY` is set — which this
   migration deliberately does **not** set, so migrations/admin tooling
   can run without a tenant context. Instead, a separate, unprivileged
   role, `fddp_app`, is created and granted `SELECT/INSERT/UPDATE/DELETE`
   on all 11 tables. **RLS only takes effect for connections using
   `fddp_app`** (or an equivalent non-owner role) — future application
   services must connect as this role, not as the migration-owning role.
   No login password is set for `fddp_app` in this migration; that is a
   deployment-time secret (EDD §28: secrets never checked into the
   monorepo).

4. **Malformed (not just missing) tenant context fails loudly.** If
   `app.tenant_id` is set to something that isn't a valid UUID, the
   `::uuid` cast raises an error rather than silently matching nothing
   or everything — the query fails outright, which is preferable to a
   silent security-relevant fallback.

**Current state (r10).** The four points above were written in Task 5,
before authentication existed. Today:

- **Authentication exists** (`packages/auth-middleware`, Tasks 8–10: OIDC
  and API keys). Every service takes the tenant only from the verified
  principal and sets it per transaction, as point 1 requires (`SET LOCAL
  app.tenant_id`, or `set_config('app.tenant_id', …, true)`, which is the
  same).
- **Points 2 and 4 hold unchanged.**
- **Point 3 is no longer the whole picture.** The API services still
  connect as `fddp_app`, but tables added after Task 5 carry their own
  grants, and six more roles exist, each limited to one job:
  `fddp_audit_relay` and `fddp_audit_writer` (see "Audit storage"),
  `fddp_alert_relay` ("Alert Engine state"), `fddp_notification_relay`
  ("Notification delivery state"), and `fddp_baseline_stats` and
  `fddp_archive_retention` ("Baseline statistics and retention").
- **Three SECURITY DEFINER functions** bypass RLS on purpose, because a
  caller has no tenant yet when it calls them; each takes no filter beyond
  its narrow input and returns a fixed column set:
  `lookup_api_key_by_hash` (`0015`, active tenants only since `0021`),
  `list_baselines_pending_stats` and `list_retention_policies` (`0022`).
- **Known limit:** RLS trusts whatever `app.tenant_id` a `fddp_app`
  connection sets, so tenant isolation also depends on the application
  setting it correctly. This is recorded in
  [ADR-0005](../../docs/architecture/ADR-0005-tenant-identity-hardening-proposal.md),
  which proposes database-verified tenant identity. It is accepted as
  future work and scheduled after Tasks 0–20 (owner, 2026-12-10); it is
  not implemented.

## Audit storage (Platform Audit Capability, `0016`–`0018`)

[ADR-0006](../../docs/architecture/ADR-0006-platform-audit-capability.md)
(**Accepted**, owner 2026-12-10). Producers record audit events through
[`packages/audit`](../audit/README.md). `apps/audit-service` delivers
them.

- **`audit_outbox`** (`0016`): one row per successful mutation, written
  by the producing service **in the same transaction** as the mutation.
  `payload` is `BYTEA`, not `JSONB`. It holds the exact canonical JSON
  bytes whose SHA-256 is `payload_sha256`; `JSONB` would re-serialise the
  document and break the byte-exact digest. RLS is enabled. `fddp_app`
  has `INSERT` only, through a policy that requires
  `tenant_id = app.tenant_id`. It has no `SELECT`, so the library inserts
  without `RETURNING`. Published rows are kept, with `published_at` set;
  nothing deletes outbox rows.
- **`audit_log_pointers`** (`0011`, hardened by `0017`) is **append-only**.
  `0017` adds `event_id` (unique), `action`, `resource_type`,
  `resource_id`, `actor_subject`, `actor_type`, `payload_sha256` and
  `occurred_at`, nullable at the DDL level for compatibility. The sink
  always fills them. `0017` also revokes `INSERT`/`UPDATE`/`DELETE` from
  `fddp_app`, which keeps `SELECT` under tenant RLS. Its triggers raise
  `audit_log_pointers is append-only` on every `UPDATE`, `DELETE` and
  `TRUNCATE`, for every role including the owner. A future retention
  purge (FR-14) needs its own controlled path.
- **Roles**, created by `0016` with the fail-closed pattern of
  `timeseries/0003`: `LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE
  NOREPLICATION NOBYPASSRLS`. A pre-existing role with any unsafe
  attribute, any role membership, or ownership of an audit table makes the
  migration fail before any change.
  - `fddp_audit_relay`: `SELECT` on `audit_outbox` and `UPDATE` of
    `published_at`, `attempts` and `last_error` only, across all tenants
    (policy `audit_outbox_relay`).
  - `fddp_audit_writer`: `SELECT` and `INSERT` on `audit_log_pointers`,
    subject to `tenant_isolation`, so the sink sets `app.tenant_id` per
    event. It also has `SELECT (id, tenant_id, sso_subject)` on `users`,
    for `actor_id` attribution only.

- **Quarantine** (`0018`). `audit_outbox.quarantined_at` marks a row the
  relay can never deliver (digest mismatch, conflicting stored object, or
  a record the broker rejects); the row is kept as evidence and skipped by
  later passes (`idx_audit_outbox_deliverable` on `(attempts, seq)` for
  unpublished, unquarantined rows). `fddp_audit_relay` may also update
  `quarantined_at`. `audit_sink_quarantine` holds every `audit.events`
  record the sink can never store (position, reason, exact bytes up to
  1 MiB, SHA-256, decoded ids); it is append-only for every role
  (`audit_sink_quarantine_immutable` triggers), `fddp_audit_writer` may
  insert and read only the key columns, and no other runtime role has any
  access.

No password is set by the migrations. Set them out of band; for local
development, once, as the owner:

```sql
ALTER ROLE fddp_audit_relay  PASSWORD 'fddp_audit_relay_local_only';
ALTER ROLE fddp_audit_writer PASSWORD 'fddp_audit_writer_local_only';
```

These values are local-development placeholders, never deployment
secrets.

**Limitations, stated plainly.** Tenant isolation of audit data was
**application-level** when this migration was written: every service shared
`fddp_app`, whose holder could write outbox rows that claim any tenant. Later
migrations changed that: each service has its own login (`0024`), requests
need the gateway's tenant assertion (`0026`), and the workers write through
functions that take the tenant from the stored rows (`0031`, `0032`). Still
true:

- A service can name any actor in the rows of its own tenant.
- There are no tenant-consistent foreign keys.
- Payload digests are independent; there is no hash chain.

## Alert Engine state (Task 19, `0019`)

[ADR-0008](../../docs/architecture/ADR-0008-alert-engine.md) (**Accepted**, owner 2026-12-10).
`0019_alert_engine_state.sql` is additive: it changes no earlier
migration and drops, renames or narrows nothing.

**Deployment status: approved** (owner, 2026-12-10; see "Deployment
approval"). `0019` was developed and tested on top of the checkpoint schema
`0001`–`0018`. `migrate.sh` applies every pending file in order, so
deploying `0019` to a database without `0018` also applies `0018` (also
approved). `0019` uses no
object `0018` creates; if `0018` is renumbered or withdrawn, renumber
`0019` and change nothing else.

- **Fail-closed pre-checks.** The migration refuses to run, changing
  nothing, if any rule already has more than one open alert, or if a
  pre-existing `fddp_alert_relay` has an unsafe attribute, a membership
  or ownership of an alert table (the `0016` pattern).
- **`alerts`** gains evidence and suppression columns, all nullable or
  defaulted (existing rows are untouched): `first_window_start`,
  `last_window_start`, `last_seen_at`, `last_observed_value`,
  `breach_count` (default 1), `suppressed_until`, `last_notified_at`,
  `threshold_at_trigger`, `comparison_at_trigger`, with CHECKs for
  finiteness, the comparison set and window order. Times are event time
  (window ends), never wall-clock time.
- **`uq_alerts_one_open_per_rule`**: a partial unique index on
  `alerts (alert_rule_id) WHERE status IN ('new','escalated','acknowledged')`
  — at most one open alert per rule, enforced by PostgreSQL.
- **`alert_rule_evaluations`**: one row per rule, the engine's idempotency
  and ordering watermark (`last_window_start`) and consecutive-breach
  count. `tenant_isolation` RLS; `fddp_app` has `SELECT`, `INSERT`,
  `UPDATE`. Its foreign key to `alert_rules` is `ON DELETE CASCADE`, so
  evaluation state never blocks a rule delete; a rule referenced by an
  alert still cannot be deleted (Task 18's 409 is unchanged).
- **`alert_event_outbox`**: the serialized `AlertTriggeredEvent` written in
  the same transaction as the alert change. `fddp_app` may only `INSERT`
  rows for its `app.tenant_id`; it cannot read or change them.
- **`alert_engine_quarantine`**: append-only evidence (triggers, for every
  role including the owner) for measurement records the engine can never
  process; `fddp_app` may insert and read only the four conflict-key
  columns.
- **Role `fddp_alert_relay`**: `LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE
  NOREPLICATION NOBYPASSRLS`; `SELECT` on `alert_event_outbox` and `UPDATE`
  of `published_at`, `attempts`, `last_error` and `quarantined_at` only,
  across all tenants (policy `alert_event_outbox_relay`). No other table.

No password is set by the migration. For local development, once, as a
superuser:

```sql
ALTER ROLE fddp_alert_relay PASSWORD 'fddp_alert_relay_local_only';
```

**Limitations.** As for the rest of this schema, isolation is
application-level: RLS trusts `app.tenant_id`, `fddp_app` is shared, and
no constraint proves that an alert's, evaluation row's or outbox row's
`tenant_id` equals its rule's. The relay role reads every tenant's
outbox payloads (feature name, metric, threshold, observed value) by
design.

## Slack and PagerDuty channels (Task 21, `0023`)

`0023_notification_slack_pagerduty.sql`
([ADR-0011](../../docs/architecture/ADR-0011-slack-pagerduty-channels.md),
Accepted) is **approved for deployment** (owner, 2026-12-12; see
"Deployment approval"; its header's "NOT APPROVED" text predates this).
The approved Task 21 proposal calls it `0021` (and the ADR ADR-0010); both
numbers were already taken by r7/r8, so they were renumbered to `0023` and
ADR-0011 when Task 21 was ported onto r11 (owner decision 2026-12-11). It
needs only `0020` and does not depend on `0021` or `0022`. In one
transaction it fails closed unless the `0020` tables exist and the
`notification_dispatches` `channel_type` check has exactly the `0020`
definition (found by catalog lookup, R-6); it then re-creates that check
under the same name allowing `slack` and `pagerduty`, and adds
`notification_channels_provider_secret_check` (`NOT VALID`): new or
updated `slack` / `pagerduty` channel rows must carry `secret_ciphertext`
and `secret_key_id`. The reverse script is the test fixture
`apps/notification-service/testdata/0023_reverse.sql`; it refuses while
Slack or PagerDuty dispatch rows exist.

## Notification delivery state (Task 20, `0020`)

[ADR-0009](../../docs/architecture/ADR-0009-notification-service.md) (**Accepted**, owner 2026-12-10).
`0020_notification_delivery.sql` is additive: apart from two ALTERs it
changes no earlier object, and it drops, renames or narrows nothing.

**Deployment status: approved** (owner, 2026-12-10; see "Deployment
approval"). It was developed and tested on top of `0001`–`0019`;
`migrate.sh` applies every pending file in order. If `0018` or `0019` is
renumbered or withdrawn, renumber and re-verify `0020`. (Until that
approval it was for disposable databases only; the file's own header
still says so.)

- **Fail-closed pre-check.** The migration refuses to run, changing
  nothing, if a pre-existing `fddp_notification_relay` has an unsafe
  attribute (SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB, REPLICATION), a
  role membership or ownership of a notification or alert table.
- **`notification_channels`** (ALTER) gains `created_at`, `verified_at`,
  `disabled_at`, `secret_ciphertext` (AES-256-GCM, never plaintext),
  `secret_key_id`, `verification_code_hash` (keyed hash, never the code),
  `verification_expires_at`, `verification_attempts` (0–6) and
  `last_code_sent_at`; `UNIQUE (tenant_id, id)`; and
  `notification_channels_webhook_secret_check` (`NOT VALID`: every new or
  updated webhook row carries a ciphertext and key id; pre-existing rows
  are not validated). Existing columns, the type CHECK, RLS and grants are
  unchanged.
- **`alerts`** (ALTER): `UNIQUE (tenant_id, id)` only, the target of a
  composite foreign key.
- **`notification_dispatches`**: one durable delivery record per (alert
  event, channel) — `id` = `notification_id` = UUIDv5(event, channel),
  `UNIQUE (alert_event_id, notification_channel_id)`, status
  `pending` / `in_flight` / `delivered` / `failed_permanent` /
  `dead_lettered`, `attempts` 0–8, `alert_snapshot` (the delivered alert
  fields, ≤ 16 KiB). **Composite foreign keys** `(tenant_id, alert_id)` →
  `alerts` and `(tenant_id, notification_channel_id)` →
  `notification_channels`. `tenant_isolation` RLS; `fddp_app` has
  `SELECT`, `INSERT`, `UPDATE` — no `DELETE`.
- **`notification_outbox`**: serialized `NotificationDispatchEvent` (ids
  only) per (notification, attempt), `available_at` schedules retries;
  composite FK `(tenant_id, notification_id)` → `notification_dispatches`.
  `fddp_app` may only `INSERT` rows for its `app.tenant_id`.
- **`notification_quarantine`**: append-only evidence (triggers for every
  role, including the owner) of records the router or worker can never
  process; decoded ids are untrusted text; `fddp_app` may insert and read
  only the four conflict-key columns.
- **Role `fddp_notification_relay`**: `LOGIN NOSUPERUSER NOCREATEDB
  NOCREATEROLE NOREPLICATION NOBYPASSRLS`; `SELECT` on
  `notification_outbox` and `UPDATE` of `published_at`, `attempts`,
  `last_error`, `quarantined_at` only, across all tenants. No other table.

No password is set by the migration (set it out of band). The Task 20
tests never set one: they apply `0020` to scratch databases with the role
renamed to a per-run role.

**Rollback.** Migrations are forward-only. The reviewed reverse script
(drops the three tables, their function, the two UNIQUE constraints, the
CHECK, the nine columns and the role; destroys delivery history, secrets,
verification state and quarantine evidence) is kept only in
`docs/architecture/Task_20_Decision_Addendum.md` and
`apps/notification-service/testdata/0020_reverse.sql` — never in
`migrations/`, because `migrate.sh` applies every `*.sql` file there. It is
for disposable databases only; a rollback procedure for any shared
environment belongs to a future deployment approval.

**Limitations.** Isolation stays application-level: RLS trusts the
caller-set `app.tenant_id`, `fddp_app` is shared, so RLS is defense in
depth and does not prevent tenant spoofing by code that sets the wrong
tenant. The composite foreign keys make cross-tenant references
impossible; they do not solve the other limits. The relay role reads every
tenant's outbox rows (ids only) by design.

## Tenant consistency and active tenants (r7, `0021`)

`0021_tenant_consistency_and_active_tenants.sql` closes three gaps found in
the r7 review:

- **Tenant-consistent foreign keys.** Foreign-key checks ignore RLS, so a
  child row in one tenant could point at another tenant's parent; only the
  services prevented it. `models`, `model_versions` and `alert_rules` gain
  `UNIQUE (tenant_id, id)` (alerts already has it from `0020`), and
  `model_versions`, `baselines`, `alert_rules`, `alerts`,
  `alert_rule_evaluations` and `alert_event_outbox` gain a composite
  `FOREIGN KEY (tenant_id, <parent>_id)`. The single-column keys stay.
- **SSO subjects are unique per tenant**, `UNIQUE (tenant_id, sso_subject)`,
  replacing the global `UNIQUE (sso_subject)`.
- **Suspended tenants cannot use API keys.** `lookup_api_key_by_hash`
  (same signature and columns as `0015`) returns a key only when its
  tenant's `status` is `active`. Cached keys stop working within
  `API_KEY_CACHE_TTL`.

Every migration now runs in one transaction together with its
`schema_migrations` row (`migrate.sh --single-transaction`), so a failed
migration leaves nothing behind and a re-run starts it cleanly.

## Baseline statistics and retention (r8, `0022`)

`0022_baseline_stats_and_retention.sql` (ADR-0010):

- **Statistics lifecycle on `baselines`:** `stats_status`
  (`pending` default, `ready`, `failed`), `stats_error` (failed only, 1–1,024
  characters) and `stats_skipped` (JSON object, feature → reason). A CHECK
  keeps them consistent with `computed_stats` (ready ⇔ statistics present;
  failed ⇔ error present). A trigger sets `ready` whenever `computed_stats`
  is written to a `pending` row, so writers that set `computed_stats`
  directly keep working. Existing rows with statistics become `ready`.
- **`tenants.retention_policy` format:** `{}` (keep raw data forever, the
  default) or exactly `{"version": 1, "raw_archive_days": N}` with an
  integer N from 1 to 36,500. Anything else is rejected.
- **Two worker roles** (same fail-closed checks as `0016`/`0019`/`0020`):
  - `fddp_baseline_stats` (`workers/baseline-stats-worker`): EXECUTE
    `list_baselines_pending_stats(limit)`; SELECT on the needed `baselines`
    and `model_versions` columns; UPDATE on `computed_stats`,
    `stats_status`, `stats_error`, `stats_skipped` only. Subject to RLS.
  - `fddp_archive_retention` (`workers/archival-worker` retention purge):
    EXECUTE `list_retention_policies()` and nothing else.
- **Two SECURITY DEFINER discovery functions** (the `0015` pattern; a
  background worker has no tenant yet when it looks for work):
  `list_baselines_pending_stats(limit)` returns (tenant, id, model
  version, pointer) of pending static baselines of active tenants, oldest
  first, at most 100; `list_retention_policies()` returns (tenant,
  `raw_archive_days`) of tenants with an explicit policy. Each is
  executable only by its role; neither accepts any filter.

No password is set by the migration. For local development, once, as the
owner:

```sql
ALTER ROLE fddp_baseline_stats    PASSWORD 'fddp_baseline_stats_local_only';
ALTER ROLE fddp_archive_retention PASSWORD 'fddp_archive_retention_local_only';
```

## Per-service logins (Task 22, `0024`)

`0024_per_service_roles.sql` ([ADR-0012](../../docs/architecture/ADR-0012-per-service-db-logins.md))
gives each service its own login with only the privileges its code uses,
instead of the shared `fddp_app`: `fddp_registry`, `fddp_ingestion`,
`fddp_baseline`, `fddp_query`, `fddp_alert_rules`, `fddp_notification`
(API and router), `fddp_alert_engine` (evaluator), `fddp_dispatch` and
`fddp_stream` (OLTP side). The roles are created without a password and
checked fail-closed (unsafe attribute, membership or owned table stops the
migration before any change). The three outbox insert policies and the two
quarantine policy pairs, which name `fddp_app`, get parallel policies for
the new logins. Services that only lock rows they never update
(`model_versions` for the baseline and alert-rule services, `alert_rules`
for the evaluator) get `UPDATE (tenant_id)` there, which the tenant policy turns into a no-op
change. `fddp_app` is unchanged and used only by the pinned verification
kits; deployments never give it a password. The full grant matrix is in
ADR-0012. It does **not** fix the caller-settable `app.tenant_id`
(ADR-0005 candidate A, after the API Gateway).

## Gateway login (Task 23, `0025`)

`0025_gateway_role.sql` ([ADR-0013](../../docs/architecture/ADR-0013-api-gateway.md))
creates `fddp_gateway`, the login of the API Gateway's auth service
(`apps/api-gateway`), with exactly what its frozen authenticators read:
EXECUTE on `lookup_api_key_by_hash(TEXT)` and SELECT on `tenants` (the
active-tenant guard, under the tenant policy). Nothing else: no other table,
no sequence, no write. Created without a password and checked fail-closed
as in `0024`; additive.

## Tenant assertions (Task 25, `0026`, `timeseries/0005`)

`0026_tenant_assertions.sql` and `timeseries/0005_tenant_assertions.sql`
([ADR-0015](../../docs/architecture/ADR-0015-tenant-assertions.md); ADR-0005
candidate A) add the same verifier to both databases: schema `fddp_auth`,
owned by the `NOLOGIN` role `fddp_auth_owner`, with the HMAC keys
(`keys`, loaded by an operator with `put_key`, never by a migration), the
use counts (`jti_uses`, at most 4 per assertion) and the per-transaction
bindings (`bindings`, `UNLOGGED`). `begin_tenant(assertion)` verifies a
gateway assertion and binds its tenant to the transaction;
`current_tenant()` returns it, else NULL.

- **OLTP (`0026`):** a restrictive policy `tenant_assertion` on every table
  with a tenant column (`tenant_id = current_tenant()`, `id` on `tenants`),
  for the six request-path logins `fddp_registry`, `fddp_ingestion`,
  `fddp_baseline`, `fddp_query`, `fddp_alert_rules`, `fddp_notification`.
  The existing policies are unchanged; both must agree. The new login
  `fddp_notification_router` gets the router's grants of `0024` and keeps
  `app.tenant_id`, as do the workers' logins and `fddp_app`.
- **Metrics (`timeseries/0005`):** `fddp_metrics_reader` loses every
  privilege on `drift_metrics` and on each existing chunk and reads only
  `drift_metrics_reader_v` (`security_barrier`, verified tenant only);
  `fddp_metrics_app` is unchanged.

Additive for every other login; fail-closed role checks as in `0024`.
Apply as a superuser, in the approved order (see "Deployment approval"):
the services and the gateway without `ASSERTION_KEYS` first, then these
migrations, then the key, then the gateway with its keys.

## Batch reconciliation (Task 26, `0027`, `timeseries/0006`)

`0027_batch_worker.sql` and `timeseries/0006_batch_rollups.sql`
([ADR-0016](../../docs/architecture/ADR-0016-batch-reconciliation.md)) serve
the nightly batch worker (`workers/batch-worker`).

- **OLTP (`0027`):** the login `fddp_batch` (fail-closed as in `0024`), with
  `SELECT` on `baselines (id, tenant_id, model_version_id, computed_stats,
  created_at)` under the tenant policy, and `list_batch_targets()`, a
  definer function returning the active tenants' model versions that have a
  ready baseline.
- **Metrics (`timeseries/0006`):** the login `fddp_metrics_batch` (no table
  privilege); the hypertable `drift_metrics_rollups` (`drift_metrics`
  columns plus `resolution` `1h` or `1d`, RLS as `drift_metrics`); the
  definer functions `metrics_batch_upsert` (`computed_by = batch` rows of
  `drift_metrics`), `metrics_rollup_upsert` (both tenant-checked against
  `app.tenant_id`) and `metrics_purge(5m days, 1h days)` (at least 7 and 30
  days); the reader reads rollups only through
  `drift_metrics_rollups_reader_v`, which admits the verified tenant
  (Task 25).

Additive; apply after `0026` and `timeseries/0005`.

## Ground truth and concept drift (Task 27, `0028`, `timeseries/0007`)

`0028_performance_spec.sql` and `timeseries/0007_concept_metrics.sql`
([ADR-0017](../../docs/architecture/ADR-0017-ground-truth-concept-drift.md)).

- **OLTP (`0028`):** `model_versions.performance_spec` (JSONB, NULL; a
  check keeps it a JSON object), written by the model registry (which
  validates and normalizes it), and `list_concept_targets()`, a definer
  function for `fddp_batch` only that lists active tenants' model versions
  with their spec. `fddp_batch` still has no table privilege.
- **Metrics (`timeseries/0007`):** no table change; the definer functions
  `metrics_concept_replace` (one tenant, version, label, UTC day and kind,
  `metrics` or `cusum`: replaces that day's rows of that kind,
  tenant-checked against `app.tenant_id`, names, values, counts and days
  bounded) and `metrics_concept_series` (reads one concept metric back,
  tenant-checked, at most 366 days), `EXECUTE` for `fddp_metrics_batch`
  only. Concept rows are daily rows of `drift_metrics_rollups`, read through
  `drift_metrics_rollups_reader_v`.

Additive; apply `0028` after `0027` and `timeseries/0007` after
`timeseries/0006`.

## Backfill and reprocessing (Task 28, `0029`, `timeseries/0008`)

`0029_backfill.sql` and `timeseries/0008_reprocess_metrics.sql`
([ADR-0018](../../docs/architecture/ADR-0018-backfill-reprocessing.md)).

- **OLTP (`0029`):** `reprocess_jobs` (one row per job: version, baseline,
  UTC days, status, progress, error code and day, expiry), with
  `tenant_isolation` and the restrictive `tenant_assertion` policy for the
  six cut-over logins (as `0026`). `fddp_registry` gets `SELECT` on
  `baselines`, `SELECT` and `INSERT` on `reprocess_jobs` and `UPDATE` of
  `status`, `cancel_requested`, `finished_at` and `expires_at` only;
  `fddp_query` reads `id`, `tenant_id` and `model_version_id`. The backfill
  pool's login `fddp_backfill` (fail-closed as in `0024`) has no table
  privilege: definer functions claim pending jobs (one running per active
  tenant, claims serialized), return a job's inputs (baseline statistics,
  retention), record progress and the outcome, and list and mark expired
  jobs.
- **Metrics (`timeseries/0008`):** `drift_metrics_reprocess` (the live
  columns plus `job_id` and `baseline_id`; `5m`, `1h`, `1d`; data-drift
  metric names only); login `fddp_metrics_backfill` with
  `metrics_reprocess_replace_day` (tenant-checked, one job-day replaced
  exactly, rows inside the day, bounded) and `metrics_reprocess_purge`; the
  reader reads only `drift_metrics_reprocess_reader_v` (verified tenant).

Additive; apply `0029` after `0026` and `0027`, and `timeseries/0008` after
`timeseries/0006`.

## Concept-drift alerting (Task 29, `0030`)

`0030_concept_alerting.sql`
([ADR-0019](../../docs/architecture/ADR-0019-concept-drift-alerting.md)):
`concept_evaluation_queue` (tenant, version, label, UTC day, the day's
concept values, a hash of them, enqueue/claim/processed times, attempts,
error code; RLS), written by the batch worker through `concept_enqueue`
(`fddp_batch`; concept metric names, finite numbers, a version of the
tenant, a day within 400 days; a repeated set of values is a no-op) and
consumed by the alert engine through `concept_queue_claim` and
`concept_queue_finish` (`fddp_alert_engine`). Neither login has a table
privilege on the queue. Additive; apply after `0024` and `0027`.

## Narrow worker logins (Task 30, `0031`)

`0031_worker_functions.sql`
([ADR-0020](../../docs/architecture/ADR-0020-narrow-worker-logins.md)):
five worker logins lose every table, column and sequence privilege and run
only `SECURITY DEFINER` functions that take the tenant from the stored
rows (none reads `app.tenant_id`):

| Login | Functions |
|---|---|
| `fddp_notification_router` | `router_alert_known`, `router_alert_channels`, `router_create_dispatch`, `notification_quarantine_add` |
| `fddp_dispatch` | `dispatch_lock`, `dispatch_channel`, `dispatch_fail_unsent`, `dispatch_claim`, `dispatch_record`, `dispatch_enqueue`, `notification_quarantine_add` |
| `fddp_stream` | `stream_latest_baseline` |
| `fddp_audit_writer` | `audit_pointer_add`, `audit_sink_quarantine_add` |
| `fddp_baseline_stats` | `baseline_stats_schema`, `baseline_stats_done`, `baseline_stats_failed` (and `list_baselines_pending_stats`, `0022`) |

`fddp_app` (test only) may execute all but the audit functions, so the
pinned kits run unchanged; `fddp_notification` may execute
`notification_quarantine_add`. No table, column or policy changes; the
migration checks at the end that the five logins hold no privilege, and is
fail-closed on an unsafe or missing login. Apply after `0024` and `0026`,
after the five services that call the functions are deployed.

## Narrow the alert engine login (Task 31, `0032`)

`0032_alert_engine_functions.sql`
([ADR-0021](../../docs/architecture/ADR-0021-narrow-alert-engine-login.md)):
`fddp_alert_engine` loses every table, column and sequence privilege
(including the rule-lock column grant and the `audit_outbox` insert) and
calls one `SECURITY DEFINER` function per evaluation step, each taking the
tenant from the stored rule or alert (none reads `app.tenant_id`):
`alert_engine_rules`, `alert_engine_states`, `alert_engine_lock_open`,
`alert_engine_alert_new`, `alert_engine_alert_evidence`,
`alert_engine_alert_reminder`, `alert_engine_state_upsert`,
`alert_engine_outbox_add`, `alert_engine_audit_add` (only `alert.created` /
`alert.reminder_issued` about the tenant's alert, actor fixed, digest
checked) and `alert_engine_quarantine_add`. `concept_queue_claim` /
`concept_queue_finish` (`0030`) are unchanged. `fddp_app` (test only) may
execute all ten, so the pinned kits run unchanged. No table, column or
policy changes; the migration checks at the end that the login holds no
privilege, and is fail-closed on an unsafe or missing login. Apply after
`0024` and `0030`, after the new alert engine is deployed and with no
previous engine running.

## Alerts inbox (Task 33, `0033`)

`0033_alerts_api.sql`
([ADR-0023](../../docs/architecture/ADR-0023-alerts-inbox.md)): the
alert-rule service's login, `fddp_alert_rules`, gets `SELECT` on `alerts`
and `UPDATE` of `status` and `resolved_at` only, for the alerts inbox
(`GET /v1/alerts`, `PATCH /v1/alerts/{id}`); plus the index
`idx_alerts_tenant_triggered (tenant_id, triggered_at DESC, id DESC)`.
`alerts` stays under row-level security and 0026's restrictive
tenant-assertion policy. Additive: no table, column, policy or function
change; no new login. It refuses to run, before any change, when
`fddp_alert_rules` is missing or unsafe, and checks that the login holds
exactly these privileges on `alerts`. Deploy: apply `0033` (after `0019`
and `0026`), then the alert-rule service and the gateway, then the
dashboard.

## Accounts (Task 34, `0034`)

`0034_rbac_service_users.sql`
([ADR-0024](../../docs/architecture/ADR-0024-accounts-and-sign-up.md)): a
new login, `fddp_rbac`, for the Tenant & RBAC service: `SELECT` on
`tenants`; `SELECT`, `INSERT`, `DELETE` and `UPDATE (role)` on `users`;
`INSERT` on `audit_outbox`; 0026's restrictive tenant-assertion policy on
those three tables for it (nothing without the gateway's verified tenant).
`users.last_sign_in_at` (the membership used last), two partial indexes,
and the definer function `rbac_sign_in(subject, email, email_verified,
tenant_name)`, `EXECUTE` for `fddp_rbac` only: a pending invite for the
verified e-mail is linked first, else the membership used last, else a new
tenant with the person as owner; an unverified e-mail is refused. It
refuses to run, before any change, on an unsafe pre-existing `fddp_rbac`,
and checks that the login holds exactly these rights. Deploy: apply `0034`
(after `0021` and `0026`), set the `fddp_rbac` password out of band, then
the RBAC service, then the gateway with the accounts lookup on.

## Workspace settings and API keys (Task 35, `0035`)

`0035_tenant_settings_api_keys.sql`
([ADR-0025](../../docs/architecture/ADR-0025-tenant-settings-and-api-keys.md)):
`fddp_rbac` may change a tenant's `name` and `retention_policy` only; read
and create `api_keys` and set `revoked_at` only (no `DELETE`: key rows stay
for the audit trail); `api_keys` gets 0026's restrictive tenant-assertion
policy for it. Additive: no table, column or function change; no new
login. It refuses to run, before any change, on a missing or unsafe
`fddp_rbac`, and checks its own result. Deploy: first the services that
check API keys (gateway, ingestion, query) with the Task 35 auth
middleware, then `0035` (after `0034`), then the RBAC service.

## Audit log API (Task 36, `0036`)

`0036_audit_log_api.sql`
([ADR-0026](../../docs/architecture/ADR-0026-audit-log-api.md)): two new
logins. `fddp_audit_reader` (the audit service's API) may read
`audit_log_pointers` and `tenants`, read and create `audit_exports`, and
write `audit_outbox`, all under 0026's restrictive tenant-assertion
policy. `fddp_audit_exporter` (the export worker) has no table privilege;
it may only call six definer functions (`audit_export_claim`,
`audit_export_rows`, `audit_export_finish`, `audit_export_fail`,
`audit_export_expired`, `audit_export_mark_expired`), each taking the
tenant from the stored job. New table `audit_exports` (row-level
security) and a newest-first index on the pointers. Fail-closed on an
unsafe login; self-checked. Deploy: apply `0036` (after `0017` and
`0026`), set the two passwords, then the audit service with the API and
the worker, then the gateway and Envoy.

## Usage metering (Task 37, `0037`)

`0037_usage_metering.sql`
([ADR-0027](../../docs/architecture/ADR-0027-usage-metering.md)): the first
writer of `usage_counters`, which gains `storage_measured_at`. New table
`usage_meter_offsets` (how far each Kafka partition has been counted; no
tenant data, row-level security with no policy). `fddp_usage` (the billing
service's API) may read `usage_counters` and `tenants` under a restrictive
tenant-assertion policy. `fddp_usage_meter` has no table privilege; it may
only call `usage_meter_offset`, `usage_meter_record` (counts and offset in
one transaction), `usage_storage_tenants` and `usage_storage_record`.
Fail-closed on an unsafe login; self-checked. Deploy: apply `0037` (after
`0013` and `0026`), set the two passwords, then the billing service, then
the gateway and Envoy.

## Batch upload (Task 38, `0038`)

`0038_batch_upload.sql`
([ADR-0028](../../docs/architecture/ADR-0028-batch-upload.md)): new table
`batch_upload_jobs`, one row per uploaded file (row-level security and the
restrictive tenant assertion; column names and reasons of the first 20
problems, never a value). `fddp_ingestion` may read its tenant's jobs and
insert the six columns that describe a file. The new login
`fddp_batch_upload` has no table privilege; it may only call
`batch_upload_claim`, `batch_upload_record`, `batch_upload_finish` and
`batch_upload_release`, which take the tenant from the stored job and refuse
an attempt that no longer owns it. Fail-closed on an unsafe login;
self-checked. Deploy: apply `0038` (after `0024` and `0026`), set the
password, then the ingestion service with the API and the worker, then the
gateway and Envoy.

## Alert escalation (Task 39A, `0039`)

`0039_alert_escalation.sql`
([ADR-0029](../../docs/architecture/ADR-0029-alert-escalation.md)):
`alert_rules.critical_threshold` (strictly beyond `threshold` in the rule's
direction) and `critical_after` (2–10000), both nullable; the
`alert_event_outbox` kind `escalated`; four definer functions for
`fddp_alert_engine` (and `fddp_app`, for the pinned kits), which escalate
only an open warning alert, once; `alert_engine_audit_add` also takes
`alert.escalated`. The other functions of `0032` stay, so an older engine
keeps working. No login or table grant changes; refused before `0032`;
self-checked. Deploy: apply `0039`, then the alert engine and the dispatch
worker, then the alert-rule service.

## Rolling baselines and regression metrics (Task 39B, `0040`, `timeseries/0009`)

`0040_rolling_baselines.sql` and `timeseries/0009_regression_metrics.sql`
([ADR-0030](../../docs/architecture/ADR-0030-rolling-baselines-and-regression-metrics.md)):

- **OLTP (`0040`):** `baselines` gains `rolling_days` (7–90, rolling only), the
  window in use (`window_from`, `window_to`, `window_data_days`,
  `refreshed_at`), `refresh_day` (the window end a refresh is due for) and
  `refresh_error`, with CHECKs. `rolling_baselines_due(day)` for `fddp_batch`
  marks active tenants' rolling baselines due, forward only and never for the
  day in progress. `rolling_baselines_pending`, `rolling_baseline_schema`,
  `rolling_baseline_done` and `rolling_baseline_failed` for
  `fddp_baseline_stats` act only on the window that is due. `concept_enqueue`
  also takes `mae`, `rmse`, `bias`, `cusum_mae` and `cusum_rmse`.
- **Metrics (`timeseries/0009`):** `metrics_concept_replace` and
  `metrics_concept_series` take the same names.

No login, table grant or policy changes; older workers keep working; refused
before `0031` and `timeseries/0007`; self-checked. Deploy: both migrations,
then the baseline-stats and batch workers, then the registry, alert-rule,
query and dispatch services, then the baseline service.

## Drift results export (Task 39C, `0041`, `timeseries/0010`)

`0041_drift_exports.sql` and `timeseries/0010_metrics_export.sql`
([ADR-0031](../../docs/architecture/ADR-0031-drift-results-export.md)):

- **OLTP (`0041`):** the table `drift_exports` (row-level security, tenant
  assertion). `fddp_query` reads it, creates jobs (request columns only) and
  writes audit events. `fddp_drift_exporter` (the export worker) has no table
  privilege; it may only call `drift_export_claim`, `drift_export_finish`,
  `drift_export_fail`, `drift_export_expired` and `drift_export_mark_expired`.
  The attempt number stops a worker that lost a job from finishing it.
- **Metrics (`timeseries/0010`):** `fddp_metrics_exporter` has no table
  privilege; it may only call `metrics_export_rows`, which reads one version
  of the transaction's tenant in ordered pages.

Both refuse an unsafe login and check themselves. Deploy: both migrations and
the two passwords, then the query service and its worker, then the gateway.

## Model repair (Task 43, `0042`)

`0042_model_repair.sql`
([ADR-0035](../../docs/architecture/ADR-0035-model-repair.md)): the tables
`training_settings` (no row means training is not allowed), `repair_jobs` and
`repair_model_files`, all with row-level security and the tenant assertion.
`fddp_registry` changes the setting, creates repairs (request columns only) and
records the decision (four columns); it cannot write a result or a file.
`fddp_repair` (the repair worker) has no table privilege; it may only call
`repair_claim`, `repair_inputs`, `repair_heartbeat`, `repair_finish`,
`repair_fail` and `repair_purge`. The attempt number stops a worker that lost a
repair from finishing it. It refuses an unsafe login and checks itself. Deploy:
the migration and the password, then the model registry and the repair worker,
then the gateway.

## Platform health (Task 42, `0043`)

`0043_platform_health.sql`
([ADR-0040](../../docs/architecture/ADR-0040-health-page.md)): the login `fddp_health`
of `workers/platform-health`. It has no table privilege and may only call
`health_waiting_jobs()` (for each kind of job, how long the oldest one that nobody has
started has waited; the jobs of a suspended workspace do not count) and
`health_workspaces()` (IDs and names). One partial index on `notification_dispatches`
for e-mails that are waiting. It refuses an unsafe login and checks itself. Deploy: the
migration and the password, then `platform-health`, then the gateway.

## Deployment approval

Approval records the owner's permission to apply a migration to a
non-disposable database; it deploys nothing. `migrate.sh` applies every
pending file in filename order, so a database can only receive a
migration together with every earlier one. The SQL files themselves are
not edited when approved (applied migrations stay byte-stable), so their
own headers keep their original status text; this list is authoritative.

| Migration | Status | Decision |
|---|---|---|
| `0001`–`0017` | no separate approval required (none is marked as awaiting one) | — |
| `0018_audit_quarantine.sql` | **Approved for deployment** | owner, 2026-12-10, review pack R-08 |
| `0019_alert_engine_state.sql` | **Approved for deployment** (set the `fddp_alert_relay` password out of band) | owner, 2026-12-10, review pack R-09 |
| `0020_notification_delivery.sql` | **Approved for deployment** (set the `fddp_notification_relay` password out of band); its header's "PROPOSED ONLY" text predates this approval | owner, 2026-12-10, review pack R-10 |
| `0021_tenant_consistency_and_active_tenants.sql` | **Approved for deployment**; it validates every existing row, so a database holding a cross-tenant row fails it and must be repaired first | owner, 2026-12-10 (added to the review, item B-21) |
| `0022_baseline_stats_and_retention.sql` | **Approved for deployment** (set the `fddp_baseline_stats` and `fddp_archive_retention` passwords out of band). Its retention-format check validates existing rows, so any `retention_policy` other than `{}` or the v1 format must be fixed first; existing baselines without statistics become `pending` and the stats worker will process each once (pointers outside the tenant's archive prefix end `failed`) | owner, 2026-12-10 (added to the review, item B-22) |
| `0023_notification_slack_pagerduty.sql` | **Approved for deployment**. Re-adding the `notification_dispatches` `channel_type` check validates every existing row (a brief lock on that table); the provider-secret check is `NOT VALID` (new and updated rows only); it needs only `0020`. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-12 (review pack T21-02) |
| `0024_per_service_roles.sql` | **Approved for deployment**. Additive (services still on `fddp_app` keep working); set the nine login passwords out of band before rolling out service versions that default to their own login; its seven new policies briefly lock their tables. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-12, Task 22 T22-13 |
| `timeseries/0004_metrics_write_function.sql` | **Approved for deployment**. Not additive for the old stream worker (its direct writes are revoked, on every existing chunk too): stop the stream worker, apply `0004` with `timeseries/migrate.sh`, then start the Task 22 version. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-12, Task 22 T22-13 |
| `0025_gateway_role.sql` | **Approved for deployment**. Additive; apply after `0024`; set the `fddp_gateway` password out of band before the gateway starts. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-13, Task 23 T23-15 |
| `0026_tenant_assertions.sql` | **Approved for deployment**. Order: (1) the r26/r27 services and the gateway **without** `ASSERTION_KEYS`; (2) this migration and `timeseries/0005`, as a superuser; (3) the key in both databases (`fddp_auth.put_key`); (4) the gateway with `ASSERTION_KEYS`. Requests to the six request-path services fail from (2) until (4); the workers are not affected. Set the `fddp_notification_router` password and give it to the notification service (`NOTIFICATION_ROUTER_POSTGRES_USER` / `_PASSWORD`) before (2). Its header's "NOT APPROVED" text and order sentence predate this approval | owner, 2026-12-15, Task 25 T25-15 |
| `timeseries/0005_tenant_assertions.sql` | **Approved for deployment**, in the same order as `0026` (step 2); it may create `pgcrypto`. Its header's "NOT APPROVED" text and order sentence predate this approval | owner, 2026-12-15, Task 25 T25-15 |
| `0027_batch_worker.sql` | **Approved for deployment**: apply as a superuser after `0026`; set the `fddp_batch` password out of band. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-15, Task 26 T26-15 |
| `timeseries/0006_batch_rollups.sql` | **Approved for deployment**: apply as a superuser after `timeseries/0005`; set the `fddp_metrics_batch` password out of band; then deploy the query service and the batch worker. The first purge deletes every 5-minute row older than 14 days for all tenants (no rollups for those days unless backfilled, Task 28). Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-15, Task 26 T26-15 |
| `0028_performance_spec.sql` | **Approved for deployment**: apply as a superuser after `0027` (it refuses otherwise); then deploy the model registry, ingestion service and batch worker. Additive: one nullable JSONB column (objects only) and `list_concept_targets()` for `fddp_batch`; no grant or policy change. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-19, Task 27 T27-18 |
| `timeseries/0007_concept_metrics.sql` | **Approved for deployment**: apply as a superuser after `timeseries/0006` (it refuses otherwise); then deploy the query service and the batch worker, and start a second archival-worker instance with `ARCHIVE_SOURCE=ground_truth`. No table change; two definer functions, `EXECUTE` for `fddp_metrics_batch` only. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-19, Task 27 T27-18 |
| `0029_backfill.sql` | **Approved for deployment**: apply as a superuser after `0026` and `0027` (it refuses otherwise, and refuses an unsafe pre-existing `fddp_backfill`); set the `fddp_backfill` password out of band; then deploy the model registry, query service and gateway. Additive: `reprocess_jobs` with RLS and the restrictive policy, the registry's and query service's narrow grants, definer functions for `fddp_backfill`. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-19, Task 28 T28-17 |
| `0030_concept_alerting.sql` | **Approved for deployment**: apply as a superuser after `0024` and `0027` (it refuses otherwise); then deploy the alert-rule service, the alert engine and the batch worker. Additive: `concept_evaluation_queue` with RLS and no table privilege for any login, `concept_enqueue` for `fddp_batch`, `concept_queue_claim` and `concept_queue_finish` for `fddp_alert_engine`; no new login or password. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-19, Task 29 T29-14 |
| `0031_worker_functions.sql` | **Approved for deployment**: deploy the notification service (with its router login), dispatch worker, stream worker, audit service and baseline-stats worker first (they fail their database calls until `0031` exists), then apply it as a superuser after `0024` and `0026` (it refuses a missing or unsafe login); the previous versions of those services stop working once it is applied, so both go out in one window. Removes every table, column and sequence privilege of the five logins and adds their definer functions; no table, column or policy change; no new login or password. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-20, Task 30 T30-12 |
| `0032_alert_engine_functions.sql` | **Approved for deployment**: deploy the new alert engine first (it retries its database calls until `0032` exists), stop every previous engine, then apply it as a superuser after `0030` and `0031` (it refuses a missing or unsafe `fddp_app` or engine login); a previous engine still running would quarantine every event it reads, so both go out in one window. Removes every table and sequence privilege of `fddp_alert_engine` and adds its ten definer functions; no table, column or policy change; no new login or password. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-20, Task 31 T31-12 |
| `0033_alerts_api.sql` | **Approved for deployment**: apply as a superuser after `0019` and `0026` (it refuses a missing or unsafe `fddp_alert_rules`); safe on its own, since nothing uses the new rights until the alert-rule service and the gateway are deployed next, then the dashboard (a service deployed before `0033` answers 500 on the two alert operations only). Grants `fddp_alert_rules` SELECT on `alerts` and UPDATE of `status` and `resolved_at`, adds one index; no table, column, policy or function change; no new login or password. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-21, Task 33 T33-14 |
| `0043_platform_health.sql` | **Approved for deployment**: apply as a superuser after `0042` (it refuses an unsafe `fddp_health`), set its password. Additive: one login, two definer functions that only read, one partial index. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-25, Task 42 T42-17 |
| `0042_model_repair.sql` | **Approved for deployment**: apply as a superuser after `0026` (it refuses an unsafe `fddp_repair`), set its password. Additive: three new tables, one login, six definer functions, and narrow rights for `fddp_registry` on the new tables. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-25, Task 43 T43-16 |
| `0041_drift_exports.sql` | **Approved for deployment**: apply as a superuser (it refuses an unsafe `fddp_drift_exporter`), set its password. Additive: one new table, one login, five definer functions, and new rights for `fddp_query` on `drift_exports` and `audit_outbox`. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-24, Task 39C T39C-13 |
| `timeseries/0010_metrics_export.sql` | **Approved for deployment**: apply as a superuser (it refuses an unsafe `fddp_metrics_exporter`), set its password. Additive: one login and one definer function. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-24, Task 39C T39C-13 |
| `0040_rolling_baselines.sql` | **Approved for deployment**: apply as a superuser after `0031` (it refuses otherwise). Adds nullable columns with CHECKs and one partial index to `baselines` (a brief lock; existing rows stay valid), five definer functions, and five metric names in `concept_enqueue`. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-24, Task 39B T39B-14 |
| `timeseries/0009_regression_metrics.sql` | **Approved for deployment**: apply as a superuser after `timeseries/0007` (it refuses otherwise). Replaces two functions with the same ones plus five metric names. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-24, Task 39B T39B-14 |
| `0039_alert_escalation.sql` | **Approved for deployment**: apply as a superuser after `0032` (it refuses otherwise), then the alert engine and the dispatch worker, then the alert-rule service. Adds two nullable columns with CHECKs to `alert_rules` (a brief lock; existing rows stay valid), one outbox kind, four definer functions and one audit action. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-23, Task 39A T39A-12 |
| `0038_batch_upload.sql` | **Approved for deployment**: apply as a superuser after `0024` and `0026` (it refuses an unsafe `fddp_batch_upload`), set its password, then the ingestion service with the batch API and worker, then the gateway and Envoy. Adds one login, table `batch_upload_jobs` with row-level security, two indexes, narrow SELECT and column INSERT for `fddp_ingestion` and four definer functions for the worker only. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-23, Task 38 T38-14 |
| `0037_usage_metering.sql` | **Approved for deployment**: apply as a superuser after `0013` and `0026` (it refuses an unsafe `fddp_usage` or `fddp_usage_meter`), set the two passwords, then the billing service, then the gateway and Envoy. Adds the two logins, one column, table `usage_meter_offsets` with row-level security and four definer functions for the meter only. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-23, Task 37 T37-12 |
| `0036_audit_log_api.sql` | **Approved for deployment**: apply as a superuser after `0017` and `0026` (it refuses an unsafe `fddp_audit_reader` or `fddp_audit_exporter`), set the two passwords, then the audit service with the API and the export worker, then the gateway and Envoy. Adds the two logins, table `audit_exports` with row-level security, six definer functions for the exporter only and one index. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-23, Task 36 T36-12 |
| `0035_tenant_settings_api_keys.sql` | **Approved for deployment**: first the services that check API keys (gateway, ingestion, query) with the Task 35 auth middleware (an older one treats a rotated key as revoked at once), then apply as a superuser after `0034` (it refuses a missing or unsafe `fddp_rbac`), then the RBAC service and Envoy's two routes. Grants `fddp_rbac` UPDATE of `tenants.name` and `retention_policy`, SELECT/INSERT and UPDATE of `revoked_at` on `api_keys` (no DELETE), and the restrictive tenant-assertion policy on `api_keys` for it; no table, column, function or login change. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-22, Task 35 T35-14 |
| `0034_rbac_service_users.sql` | **Approved for deployment**: apply as a superuser after `0021` and `0026` (it refuses an unsafe pre-existing `fddp_rbac`); set the `fddp_rbac` password out of band; then Keycloak's `fddp-accounts` client (client credentials, `view-users` and `manage-users` only, default client scope `kc-admin-api`), the RBAC service, the gateway with the accounts lookup on, then the dashboard. Adds the login `fddp_rbac` with its narrow grants and restrictive tenant-assertion policies, `users.last_sign_in_at`, two partial indexes and `rbac_sign_in`; no existing table, grant or login changed. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-22, Task 34 T34-14 |
| `timeseries/0008_reprocess_metrics.sql` | **Approved for deployment**: apply as a superuser after `timeseries/0006` (it refuses otherwise); set the `fddp_metrics_backfill` password out of band; then start a backfill-pool process (`python -m batch_worker backfill-worker`) with archive read access and the Temporal address. Additive: `drift_metrics_reprocess`, two definer functions for `fddp_metrics_backfill`, the reader view. Its header's "NOT APPROVED" text predates this approval | owner, 2026-12-19, Task 28 T28-17 |

## Validating locally

```bash
# Apply migrations against a running Postgres (defaults match
# tools/local-dev-stack's .env.example):
bash packages/db-schema/migrate.sh

# Re-running is safe — already-applied migrations are skipped:
bash packages/db-schema/migrate.sh
```

Point it elsewhere by setting `POSTGRES_HOST`/`POSTGRES_PORT`/
`POSTGRES_USER`/`POSTGRES_PASSWORD`/`POSTGRES_DB` before running.

No new `make` target was added: `make dev-up` (Task 3) already brings
Postgres up; running `migrate.sh` afterward is a single explicit step,
not folded into `dev-up`, so applying schema changes stays a deliberate
action rather than an implicit side effect of starting infrastructure.

## Time-series schema — `drift_metrics` (Task 16, `timeseries/`)

**Added by Task 16 (ADR-0003).** The OLTP migrations above are unchanged.
`drift_metrics` (EDD §15.3) lives in the separate TimescaleDB database
(`fddp_metrics`, provisioned by Task 3's `tools/local-dev-stack`), with its
own migration sequence and runner in `timeseries/`:

| File | What it does |
|---|---|
| `timeseries/0001_create_drift_metrics.sql` | Plain PostgreSQL: the table (exactly the §15.3 columns — no `baseline_id`, no p-value), constraints, the `fddp_metrics_app` runtime role, grants, RLS |
| `timeseries/0002_enable_hypertable.sql` | `CREATE EXTENSION timescaledb` and `create_hypertable('drift_metrics', 'window_start')` — **time partitioning only** (ADR-0003 R7); no space partitioning, compression or retention yet |
| `timeseries/0003_create_query_reader_role.sql` | The read-only query role `fddp_metrics_reader` (Task 17, below) |
| `timeseries/0004_metrics_write_function.sql` | Task 22 (ADR-0012): the stream worker's `SECURITY DEFINER` functions; `fddp_metrics_app` loses every table and chunk privilege |
| `timeseries/0005_tenant_assertions.sql` | Task 25 (ADR-0015): the tenant-assertion verifier; `fddp_metrics_reader` reads only `drift_metrics_reader_v` (no table or chunk privilege) |
| `timeseries/0007_concept_metrics.sql` | Task 27 (ADR-0017): `metrics_concept_replace` and `metrics_concept_series`, the batch worker's concept rows |
| `timeseries/0006_batch_rollups.sql` | Task 26 (ADR-0016): `drift_metrics_rollups` (1 h / 1 d), the batch worker's write and purge functions, the rollups reader view |
| `timeseries/0008_reprocess_metrics.sql` | Task 28 (ADR-0018): `drift_metrics_reprocess`, the backfill pool's write and purge functions, its reader view |
| `timeseries/0009_regression_metrics.sql` | Task 39B (ADR-0030): the concept functions also take `mae`, `rmse`, `bias`, `cusum_mae`, `cusum_rmse` |
| `timeseries/0010_metrics_export.sql` | Task 39C (ADR-0031): `metrics_export_rows` for `fddp_metrics_exporter` |
| `timeseries/migrate.sh` | Applies the files in order, recording them in that database's own `schema_migrations`; safe to re-run |

Columns: `tenant_id UUID`, `model_version_id UUID`, `feature_name TEXT`,
`metric_type TEXT`, `window_start TIMESTAMPTZ`, `window_end TIMESTAMPTZ`,
`value DOUBLE PRECISION`, `sample_count BIGINT`, `computed_by TEXT`, all
`NOT NULL`.

Constraints:

- `drift_metrics_window_key UNIQUE (tenant_id, model_version_id,
  feature_name, metric_type, window_start, computed_by)` — the upsert key;
  stream and batch rows of the same window coexist.
- `window_end > window_start`; non-empty `feature_name` and `metric_type`;
  `sample_count >= 0`; `computed_by IN ('stream','batch')`.
- `value` must be finite: `NaN`, `Infinity` and `-Infinity` are rejected
  (written as `value <> 'NaN'::double precision`, because PostgreSQL
  treats NaN as equal to itself).

Access and tenant isolation:

- `fddp_metrics_app` gets `SELECT, INSERT, UPDATE` — **no `DELETE`**. As
  with `fddp_app`, no password is set by the migration (a deployment
  secret). **Since Task 22 (`timeseries/0004_metrics_write_function.sql`,
  ADR-0012)** it has no privilege on `drift_metrics` or any chunk: it
  writes and reads only through the `SECURITY DEFINER` functions
  `metrics_stream_window_exists`, `metrics_stream_window_rows` and
  `metrics_stream_upsert`, which refuse a tenant other than the
  transaction's `app.tenant_id`.
- RLS is enabled with one `tenant_isolation` policy, `USING` and
  `WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true),
  '')::uuid)`. It is the same fail-closed, `SET LOCAL`-per-transaction
  model as the OLTP schema: no tenant context means no rows, and a row
  for another tenant cannot be written.

```bash
# Apply against the local TimescaleDB (defaults: localhost:5433,
# fddp_dev / fddp_metrics), as the database owner:
bash packages/db-schema/timeseries/migrate.sh
```

Point it elsewhere with `TIMESCALE_HOST`/`TIMESCALE_PORT`/`TIMESCALE_USER`/
`TIMESCALE_PASSWORD`/`TIMESCALE_DB`. On a server without the TimescaleDB
extension, 0001 applies and 0002 fails, so the runner exits non-zero.

### Read-only query role — `fddp_metrics_reader` (Task 17, `timeseries/0003`)

**Added by Task 17 (ADR-0004).** 0001 and 0002 are unchanged. **Since Task
25 (`timeseries/0005`, ADR-0015)** the role has no privilege on
`drift_metrics` or its chunks and reads only `drift_metrics_reader_v`, which
admits the transaction's verified tenant: the limitations below are closed
for it.
`timeseries/0003_create_query_reader_role.sql` creates the runtime role of
`apps/query-service`:

- `fddp_metrics_reader` — `LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE
  NOREPLICATION NOBYPASSRLS`, with exactly **`SELECT`** on `drift_metrics`
  (no INSERT, UPDATE, DELETE or TRUNCATE). The existing `tenant_isolation`
  policy applies to it when it reads through the `drift_metrics`
  hypertable: it then sees only rows of the tenant set in
  `app.tenant_id`, and nothing without it. **Limitations (open):** the
  role can set `app.tenant_id` itself, and on TimescaleDB it can read the
  hypertable's chunks directly — chunks carry its SELECT grant but have no
  RLS — and see other tenants' values in chunk `pg_stats`. The writer
  `fddp_metrics_app` could likewise write to chunks directly, bypassing the
  policy's `WITH CHECK` — closed by Task 22 (`timeseries/0004`: no direct
  privilege; the stream functions check the tenant). See ADR-0004 (Security limitations) and the
  ADR-0005 proposal. The header comment of `0003` predates these findings
  and describes the hypertable path only.
- **Safe to re-run.** The role is created only if missing. If a role of
  that name already exists with SUPERUSER, BYPASSRLS, CREATEROLE, CREATEDB
  or REPLICATION, as a member of any other role (which could inherit
  write privileges), or as the **owner of `drift_metrics`** (the owner is
  exempt from the non-FORCE RLS policy and holds every privilege), the
  migration **fails** before changing anything; it never silently accepts
  or normalizes such a role, never transfers ownership, and an operator
  must fix it first. Otherwise a missing LOGIN is added, and `REVOKE ALL` +
  `GRANT SELECT` leaves exactly SELECT on `drift_metrics`, whatever was
  granted before.
- **Runner privileges:** run it as the owner of `drift_metrics` (the role
  that applied 0001; `fddp_dev` locally), which also needs CREATEROLE (or
  superuser). Never as `fddp_metrics_app` or the reader itself.
- **Runner path:** `migrate.sh` applies 0001 → 0002 → 0003 and records
  each once in `schema_migrations`. Without the TimescaleDB extension the
  runner stops at 0002, so 0003 is never reached; on such a server 0003
  can be applied directly with
  `psql -v ON_ERROR_STOP=1 -f packages/db-schema/timeseries/0003_create_query_reader_role.sql`
  (direct execution records nothing in `schema_migrations`).

**Credentials.** The migration sets no password (EDD §28: secrets come from
the deployment/secrets-manager boundary). Set one out of band and give it
to the query-service as `TIMESCALE_PASSWORD` (with
`TIMESCALE_USER=fddp_metrics_reader`):

```bash
# Local development, once, as the TSDB owner (local-stack defaults):
PGPASSWORD=fddp_dev_local_only psql -h localhost -p 5433 -U fddp_dev -d fddp_metrics \
  -c "ALTER ROLE fddp_metrics_reader PASSWORD 'fddp_metrics_reader_local_only'"
```

The value above is a local-development placeholder like those in
`tools/local-dev-stack/.env.example`; never reuse it elsewhere.
