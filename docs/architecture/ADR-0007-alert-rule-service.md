# ADR-0007: Alert Rule Service

**Status:** Accepted (owner, 2026-12-10, review pack R-05, after run #10:
Task 18's AC rows pass or carry owner decisions)
**Date:** Task 18
**Scope:** `apps/alert-rule-service`, the four alert-rule operations and
three alert-rule schemas in `openapi.yaml`, and the regenerated dashboard
client.

## Context

EDD §12, §21 and §24 define CRUD for per-feature alert thresholds on a
model version. Migration `0007` already provides `alert_rules`; `0013`
grants `fddp_app` access under tenant RLS; `policy.yaml` already grants
the `alert_rule` resource. FR-11 requires every mutation to be audited.
The Platform Audit Capability
([ADR-0006](ADR-0006-platform-audit-capability.md)) provides that in the
caller's transaction.

## Decisions

| Id | Decision |
|---|---|
| D-0 | Baseline: `feature-drift-platform-audit-capability-complete.zip`, which descends from the Task 17 closeout checkpoint. This ADR takes the next free number, 0007. |
| D-1 | Audit is a prerequisite built separately (ADR-0006). This service only **integrates**: it calls `audit.Recorder.Record` inside the mutation's transaction, after the write and before commit. |
| D-2 | Authentication is the unchanged `OIDCAuthenticator` (issuer-signed bearer JWT). API keys are not accepted. |
| D-3 | No database migration. Consecutive-breach counts, per-model rules and dynamic thresholds are deferred. |
| D-4 | Validation vocabulary: metrics `psi`, `ks`, `chi_squared`, `js_divergence`; feature-type mapping (`number` → psi/ks; `string`, `boolean` → chi_squared/js_divergence); threshold domains (psi, chi_squared ≥ 0; ks, js_divergence in [0, 1]); comparisons `gt`, `gte`, `lt`, `lte`; a suppression-window grammar of `<n>m` (5–10080, multiple of 5) or `<n>h` (1–168). The raw body must be valid UTF-8 before decoding. |
| D-5 | No notification-channel references on rules. |
| D-6 | List is paginated with `page` / `page_size` (the `listAuditLog` convention), with an overflow-safe offset: `page - 1 > MaxInt64 / page_size` → `400 "page is too large"`. |
| D-7 | CRUD only; evaluation belongs to the future Alert Engine. |
| D-8 | Rules may be created on `deprecated` versions. |
| D-9 | Last write wins per field; no ETag, version column or optimistic locking. |
| D-10 | Deleting a rule referenced by `alerts` → `409`; never cascade. |
| O-1 | Whether the bearer is an ID token or a JWT access token is an open **platform** item. This service reuses the middleware unchanged and claims nothing stronger. |

## Audit integration

| Operation | Event | Payload | Where |
|---|---|---|---|
| create | `alert_rule.created` | `after` = the full rule as returned | after `INSERT … RETURNING`, before commit |
| update | `alert_rule.updated` | `before` / `after` of the supplied fields | after `UPDATE … RETURNING`, before commit |
| delete | `alert_rule.deleted` | `before` = the rule as it was (read `FOR UPDATE OF r`) | after `DELETE`, before commit |

Payloads are built from dedicated audit DTOs (`alertRuleAudit`, the eight
fields; `alertRuleChangeAudit`, the supplied fields of an update) and are
checked against `packages/audit`'s alert_rule allowlist (ADR-0006,
AUD-D16): credential-like content anywhere in the payload rejects the
event and rolls the mutation back with 500.

Tenant and actor (`sub`, `oidc`) come from the authenticated principal.
An audit failure returns from the transaction function, so the mutation
rolls back and the response is `500 {"error":"internal error"}`. Refused
deletes (`409`) roll back before any audit call. No new path beyond the
base allowlist was needed: `packages/audit` is added to this service's
`go.mod`, and `fddp_app` already has `INSERT` on `audit_outbox`.

Evidence: `TestIntegration_CRUDAndAudit` (one record per successful
mutation, with tenant, actor, rule id and payload) and
`TestIntegration_AuditAtomicity` (none for 4xx/5xx or lists; a forced
audit failure gives 500 and rolls the change back). Both run against
PostgreSQL with the real `audit.Recorder`.

## Tenant isolation

1. Application ownership (primary): every operation proves the parent
   chain under the caller's tenant in its own transaction. Before r7 the
   foreign key alone would have accepted another tenant's version id;
   since r7 the database also rejects it (item 5).
2. RLS (0013) guards against accidental query mistakes, fails closed when
   the tenant is unset, and `WITH CHECK` keeps `tenant_id` correct.
3. `app.tenant_id` is set only with `SET LOCAL` after the UUID check. The
   database trusts it but does not prove it.
4. Anyone holding the shared `fddp_app` credential can run arbitrary SQL as
   any tenant. Not mitigated here (see
   [ADR-0005](ADR-0005-tenant-identity-hardening-proposal.md)).
5. Tenant-consistent foreign keys: none when Task 18 was built. Since r7
   (migration `0021`) the database enforces `alert_rules (tenant_id,
   model_version_id)` → `model_versions (tenant_id, id)`, so a rule can no
   longer reference another tenant's model version. This service did not
   add them; application ownership (item 1) is still checked first.

## Consequences

- Alert rules can be managed through the public contract; the dashboard
  client exposes typed operations with `BearerAuth` security and typed
  errors.
- Regenerating the client changes three generated files: `types.gen.ts`,
  `sdk.gen.ts` and the barrel `index.ts`. **Approved exception
  (remediation):** `index.ts` is part of the Task 18 allowlist. Its only
  change is one re-export line gaining the eight types the new error
  responses produce — `CreateAlertRuleError(s)`, `ListAlertRulesError(s)`,
  `UpdateAlertRuleError(s)` and `DeleteAlertRuleError(s)`. No other symbol,
  export or line changes. The generator always re-exports every type of
  `types.gen.ts`, so the file cannot stay unchanged while the contract
  declares these errors; reverting it would break the `generated-sync`
  test and CI's generated-diff check.

## Limitations

- Isolation is application-level (above).
- Deferred: FR-6 dynamic thresholds, consecutive-breach counts, per-model
  rules and per-rule channel routing.
- The bearer-token type is open (O-1).
- No observability beyond failure logs. The integration tests need
  PostgreSQL: the repository's own `go.yml` has none, so they skip there;
  the external Tasks 0–18 verification job runs them against a real
  PostgreSQL (passing since run #7).
