# packages/audit

Producer library of the Platform Audit Capability
([ADR-0006](../../docs/architecture/ADR-0006-platform-audit-capability.md),
Accepted). It writes exactly one row to `audit_outbox` inside the
caller's tenant transaction, so an audit record is committed if and only
if the mutation it describes is committed (EDD FR-11).
`apps/audit-service` later publishes each row to object storage and the
`audit.events` topic, and stores an append-only pointer in
`audit_log_pointers`.

Module path: `github.com/feature-drift-platform/packages/audit`. Its only
third-party dependency is `github.com/jackc/pgx/v5`. It does **not** import
`packages/auth-middleware`.

## Public API

```go
type ActorType string // ActorOIDC "oidc", ActorAPIKey "api_key", ActorSystem "system"

type Principal struct {
    TenantID   string // UUID, from the authenticated principal only
    Subject    string // OIDC sub, or the API key id; 1–256 bytes
    AuthMethod string // "oidc" or "api_key"
}
func NewSystemPrincipal(tenantID, subject string) Principal // the only way to get actor_type "system"

type Event struct {
    Action       string          // "<resource>.<verb>", e.g. "model.created"
    ResourceType string          // e.g. "model", "model_version", "baseline", "alert_rule"
    ResourceID   string          // 1–128 bytes
    Summary      string          // 1–512 bytes, human-readable, no secrets
    Before       json.RawMessage // required for *.updated and *.deleted; forbidden for *.created
    After        json.RawMessage // required for *.created and *.updated; forbidden for *.deleted
}

type Writer interface {
    Record(ctx context.Context, tx pgx.Tx, p Principal, e Event) (eventID string, err error)
}
func NewRecorder(opts ...Option) *Recorder // *Recorder implements Writer
func WithIDGenerator(func() (string, error)) Option // tests only
func WithTraceID(ctx context.Context, id string) context.Context
func ValidateEvent(p Principal, e Event) error // every check Record makes before SQL; used by test doubles
func (r *Recorder) Prepare(ctx context.Context, p Principal, e Event) (Prepared, error) // Task 31: the same checks, no SQL; for a writer without INSERT on audit_outbox

var ErrInvalidEvent, ErrTenantMismatch, ErrWrite error
```

`Record` behaviour:

- Validates everything before issuing any SQL: action and resource formats,
  sizes, UTF-8 validity (`utf8.Valid` on the raw bytes), no NUL bytes, the
  required `Before`/`After` per verb, the tenant UUID, a non-empty subject,
  and `AuthMethod` ∈ {`oidc`, `api_key`}. A caller cannot claim `system`
  through the struct literal. Failures return `ErrInvalidEvent`.
- Rejects `Before`/`After` that are not exactly one JSON object, and then
  applies the **audit-safe field allowlist** (`schema.go`, see below).
- Reads `current_setting('app.tenant_id', true)` in `tx` and returns
  `ErrTenantMismatch` if it is not `p.TenantID`.
- Canonicalises the payload to `{"after":…,"before":…}` (sorted keys at
  every depth, numbers kept as written, no HTML escaping), rejects more
  than 64 KiB, and stores its SHA-256 as `payload_sha256`.
- Generates the `event_id` (UUIDv4, `crypto/rand`) and inserts with bind
  parameters, without `RETURNING` (producers cannot read the outbox).
  Database errors are wrapped as `ErrWrite`.
- Never logs anything. Error messages name the payload side and the action,
  never a field name or value taken from the payload.

## Audit-safe field allowlist (AUD-02)

`schema.go` registers every audited (resource type, action) pair with the
exact fields its payload may carry and the JSON kind of each:

| Action | Payload | Allowlisted fields |
|---|---|---|
| `model.created` | after | `id`, `tenant_id` (UUID), `name`, `description`, `owner_team` (string) |
| `model_version.created` | after | `id`, `model_id` (UUID), `version_label`, `status` (string), `feature_schema`, `prediction_schema` (nullable), `performance_spec` (nullable; Task 27) (schema map) |
| `model_version.status_updated` | before, after | `status` |
| `model_version.performance_spec_updated` | before, after | `performance_spec` (null when none; schema map; Task 27) |
| `reprocess_job.created` | after | `id`, `model_version_id`, `baseline_id` (UUID), `from`, `to` (UTC days), `detector_version` (nullable), `status` (string) (Task 28) |
| `reprocess_job.cancelled` | before, after | `status` (string; after = `cancelled`, or `cancelling` for a running job, which stops after its current day; Task 28) |
| `baseline.created` | after | `id`, `model_version_id` (UUID), `type`, `reference_pointer` (nullable string) |
| `alert_rule.created`, `alert_rule.deleted` | after / before | `id`, `model_version_id` (UUID), `feature_name`, `metric_type`, `comparison` (string), `threshold` (number), `suppression_window` (nullable string), `critical_threshold`, `critical_after` (nullable number; Task 39A), `enabled` (bool) |
| `alert_rule.updated` | before, after | `threshold`, `comparison`, `suppression_window`, `critical_threshold`, `critical_after`, `enabled` |
| `alert.created` | after | `id`, `alert_rule_id`, `model_version_id` (UUID), `status`, `severity`, `comparison_at_trigger`, `first_window_start`, `window_end`, `suppressed_until` (string, RFC 3339 for times), `threshold_at_trigger`, `observed_value` (number) |
| `alert.reminder_issued` | before, after | `suppressed_until`, `last_notified_at` (nullable string, RFC 3339) |
| `alert.escalated` | before, after | `status`, `severity` (string) (Task 39A, the alert engine) |
| `alert.acknowledged`, `alert.resolved` | before, after | `status` (string), `resolved_at` (nullable string, RFC 3339) (Task 33, the alert-rule service, the user as actor) |
| `user.created`, `user.deleted` | after / before (snapshot) | `id` (UUID), `role`, `status` (strings) — never the e-mail or the SSO subject (Task 34, the RBAC service, the owner as actor) |
| `user.role_changed` | before, after | `role` (string) (Task 34) |
| `repair.created` | after | `id`, `model_version_id` (UUID), `from`, `to` (UTC days), `target`, `status` (string) — never costs, results or the file (Task 43, the model registry) |
| `repair.approved`, `repair.rejected` | before, after | `decision`, `chosen` (nullable string), `created_version_id` (nullable UUID) (Task 43) |
| `training_setting.updated` | before, after | `enabled` (bool) (Task 43) |
| `tenant.updated` | before, after | the changed settings: `name` (string), `retention_policy` (object) (Task 35, the RBAC service) |
| `tenant.suspended`, `tenant.resumed` | before, after | `status` (string) (Task 40, the operator's command, a system principal as actor) |
| `api_key.created` | after (snapshot) | `id` (UUID), `scopes` (string, space-separated), `rotated_from` (nullable UUID) — never the key or its hash (Task 35) |
| `api_key.rotated`, `api_key.revoked` | before, after | `revoked_at` (nullable string, RFC 3339) (Task 35) |
| `audit_export.created` | after (snapshot) | `id` (UUID), `from`, `to` (strings, RFC 3339), `action`, `resource_type`, `resource_id` (nullable strings) (Task 36, the audit service's API, the owner as actor) |
| `drift_export.created` | after (snapshot) | `id`, `model_version_id` (UUID), `resolution`, `from`, `to` (strings, UTC days) (Task 39C, the query service; feature names are never included) |
| `notification_channel.created` | after | `id` (UUID), `type` (string), `verified`, `disabled` (bool), `created_at` (string, RFC 3339) |
| `notification_channel.verified` | before, after | `verified` (bool), `verified_at` (nullable string, RFC 3339) |
| `notification_channel.disabled` | before, after | `disabled_at` (nullable string, RFC 3339) |

The two `alert` actions (Task 19,
[ADR-0008](../../docs/architecture/ADR-0008-alert-engine.md)) are recorded
by `workers/alert-engine` with a system principal
(`NewSystemPrincipal(tenant, "alert-engine")`) in the same transaction as
the alert change. They deliberately carry **no tenant-defined text**: the
feature name is reachable through `alert_rule_id`, whose
`alert_rule.created` record carries it. Evidence-only updates inside a
suppression window are not audited (owner decision D12).

The three `notification_channel` actions (Task 20,
[ADR-0009](../../docs/architecture/ADR-0009-notification-service.md),
Accepted 2026-12-10) are recorded by `apps/notification-service` with the OIDC
principal in the same transaction as the channel change. They never carry
the channel configuration, URL or host, recipient (masked or not),
signing secret, ciphertext, verification code or hash, or any message
body — the allowlist above makes such a payload a rejected event. Failed
verifications, repeated no-op calls and deliveries are not audited.

`Record` (and `ValidateEvent`) **reject** the event — nothing is redacted,
so no audit record is ever silently incomplete — when:

1. the action is not registered for the resource type;
2. a payload field is not on the allowlist, in any letter case (this
   covers secret-bearing fields such as `password` or `credentials` and
   any field added to a resource later);
3. a field has the wrong kind; nested objects and arrays are accepted only
   inside a schema map;
4. inside a schema map, a key **nested in a feature's definition** is a
   sensitive name. Names are split into words, so `password`,
   `db_password`, `apiKey`, `API_KEY`, `x-api-key`, `client_secret`,
   `authToken`, `bearer_token` and a bare `token` or `bearer` all count.
   The **first-level keys are tenant feature names and are exempt**, so a
   feature called `token`, `password_strength` or `Authorization` is
   valid, and so are nested keys such as `tokenizer`, `token_count` and
   `max_tokens`;
5. any key or string value, at any depth (and the summary), contains
   credential-like content: a `Bearer` credential, `Authorization: …`, a
   JWT, a PEM private key, credentials in a URL (`scheme://user:pass@`),
   `password=…`-style pairs, or an AWS access key id. Values are checked
   after JSON decoding, so `\u`-escapes cannot hide them;
6. a created or deleted snapshot does not carry `id` equal to the event's
   `ResourceID`, or an update's `Before` and `After` do not hold the same,
   non-empty set of fields.

A rejection returns `ErrInvalidEvent` before any SQL, so the producer's
transaction rolls back and the request fails with 500. The mutation is
never committed without its audit record.

**Adding an audited resource or field** means adding it to `schema.go` (and
to the producer's audit DTO) in the same change, with a test. Producers
must serialize dedicated audit DTOs, never a resource struct directly, so a
new resource field cannot reach the audit payload by accident.

## Integration rules for every producer

1. Call `Record` **inside** the same `withTenantTx` transaction as the
   mutation, **after** the mutation succeeds and **before** commit.
2. If `Record` fails, return the error so the transaction rolls back, and
   respond `500 {"error":"internal error"}`. All three error types are
   server-side faults, never client errors.
3. Record only successful mutations. Rejected (4xx) requests, reads and
   lists are not recorded.
4. Actions in use: `model.created`, `model_version.created`,
   `model_version.status_updated`, `baseline.created`; Task 18:
   `alert_rule.created`, `alert_rule.updated`, `alert_rule.deleted`;
   Task 19 (system principal): `alert.created`, `alert.reminder_issued`;
   Task 20: `notification_channel.created`, `notification_channel.verified`,
   `notification_channel.disabled`; Task 28: `reprocess_job.created`,
   `reprocess_job.cancelled`; Task 33: `alert.acknowledged`,
   `alert.resolved`; Task 39A (system principal): `alert.escalated`; Task 34: `user.created`, `user.role_changed`,
   `user.deleted`; Task 35: `tenant.updated`, `api_key.created`,
   `api_key.rotated`, `api_key.revoked`; Task 36: `audit_export.created`;
   Task 39C: `drift_export.created`; Task 43: `repair.created`,
   `repair.approved`, `repair.rejected`, `training_setting.updated`;
   Task 40 (system principal): `tenant.suspended`, `tenant.resumed`.
5. Payload: created → `After` = the full resource as returned to the
   client; updated → `Before` and `After` of the changed fields; deleted →
   `Before` = the full resource — each built from an audit DTO whose
   fields match the allowlist above.
6. Tenant and actor come only from the authenticated principal, mapped in
   one line from `authmiddleware.Principal`:
   `audit.Principal{TenantID: p.TenantID, Subject: p.Subject, AuthMethod: p.AuthMethod}`.

To depend on it, add to the service's `go.mod`:

```text
require github.com/feature-drift-platform/packages/audit v0.0.0
replace github.com/feature-drift-platform/packages/audit => ../../packages/audit
```

## Worked example

```go
// modelAudit is the audit DTO: exactly the allowlisted fields.
type modelAudit struct {
    ID   string `json:"id"`
    Name string `json:"name"`
}

func (r *pgxRepository) CreateModel(ctx context.Context, p authmiddleware.Principal, in NewModel) (Model, error) {
    var m Model
    err := r.withTenantTx(ctx, p.TenantID, func(tx pgx.Tx) error {
        if err := tx.QueryRow(ctx, `INSERT INTO models (tenant_id, name) VALUES ($1, $2)
            RETURNING id::text, name`, p.TenantID, in.Name).Scan(&m.ID, &m.Name); err != nil {
            return err
        }
        // Rule 5: an audit DTO whose fields match the allowlist, never the
        // API response itself (a field added to the response later must not
        // reach audit records unless it is allowlisted).
        after, err := json.Marshal(modelAudit{ID: m.ID, Name: m.Name})
        if err != nil {
            return err
        }
        _, err = r.audit.Record(ctx, tx,
            audit.Principal{TenantID: p.TenantID, Subject: p.Subject, AuthMethod: p.AuthMethod},
            audit.Event{Action: "model.created", ResourceType: "model", ResourceID: m.ID,
                Summary: "Model created", After: after})
        return err // non-nil → rollback → handler responds 500
    })
    return m, err
}
```

## Test support (`audittest`)

- `FakeRecorder`: an in-memory `audit.Writer` for handler and unit tests.
  It applies `audit.ValidateEvent` (every check `Record` makes before SQL),
  so unit tests reject exactly what production rejects. It records valid
  calls; set `Err` to make every call fail.
- `ReadOutbox`, `OutboxForResource`, `CountOutboxForTenant`: read
  `audit_outbox` in integration tests. They need a table-owner or
  `fddp_audit_relay` connection; `fddp_app` has INSERT only.

## Tests

```bash
go test ./...   # unit tests; integration tests skip without PostgreSQL
```

Integration tests need PostgreSQL with every migration applied (they
were written against 0001–0017; the migration test applies all files in
`packages/db-schema/migrations/`, now up to 0023) and
the environment described at the top of `integration_test.go`
(`POSTGRES_*`, `POSTGRES_ADMIN_*`, `AUDIT_TEST_WRITER_PASSWORD`). They
create and drop scratch databases and temporary roles for the
append-only and migration tests.

## Limitations

- Any holder of the shared `fddp_app` credential can insert outbox rows
  for any tenant by setting `app.tenant_id` itself. Tenant attribution is
  enforced by the application, not by the database (see
  `packages/db-schema/README.md`).
- There is no hash chain across events; each payload digest is
  independent.
- Credential detection is pattern-based. A secret with no recognizable
  shape inside free text (a model description, say) is not detected; the
  allowlist limits which free-text fields exist.
