# ADR-0027: Usage metering

**Status:** **Accepted** (owner, 2026-12-23, Task 37 T37-01); Task 37 is
**complete** (owner, 2026-12-23, T37-13). Migration `0037` is approved for
deployment (T37-12). Evidence: run #62 (526 rows, 0 FAIL). The owner decided U1 ("Space used now") on 2026-12-23; the
rest follows what is already decided (EDD, ADR-0012, ADR-0013, ADR-0015,
ADR-0020); scope note `FDDP_Next\USAGE_METERING_SCOPE.md`.
**Date:** 2026-12-23
**Scope:** `apps/billing-service` (its first code); the contract
(`getUsage`); migration `0037`; the API Gateway's route table and Envoy
routes.
**Amends:** ADR-0012 (two logins), ADR-0013 (38 built operations).
**Related:** EDD §12 (Billing/Usage Service), §15.2 (`usage_counters`),
§17.2 (`predictions.raw`), §23; ADR-0002 (the raw archive); ADR-0017
(archived labels); ADR-0020 (worker definer functions).

## Context

The contract has had `GET /v1/usage` and the schema `usage_counters` since
the first tasks, but nothing counted anything: the table had no writer and
the operation answered 501.

## Decision

**U1 — storage is the space used now** (owner): the size of the
workspace's raw archive in object storage, predictions and labels, measured
once a day (at 02:00 UTC, and when the service starts). It goes down when
retention deletes old files. `storage_measured_at` is added to the
response, so a day-old number is not mistaken for a live one. A workspace
that cannot be measured keeps its last value.

**U2 — the billing service** (EDD §12) runs three loops, each enabled
separately: the meter, the storage measurement and the API. It is never on
the ingestion path; an outage delays the numbers and loses none.

**U3 — the period** is the current UTC calendar month, by the event's
`occurred_at` (the ingestion service's clock). A workspace without usage
gets zeros, not 404.

**U4 — each event is counted once.** The meter (consumer group
`billing-usage`) stores, per Kafka partition, the next offset to count, in
the **same transaction** as the counts. A batch is accepted only if it
starts at the stored offset, so a crash, a redelivery or two meters on one
partition cannot count an event twice. The Kafka commit is only a
shortcut after a restart. A record that is not a valid event, or whose
workspace does not exist, is skipped and logged by its coordinates, never
its content.

**U5 — who may read it:** `read` on the existing policy resource
`billing/invoice` (owner, admin, billing admin). The policy file is
unchanged. OIDC only.

**U6 — migration `0037`:** `usage_counters.storage_measured_at`; the table
`usage_meter_offsets`; the login `fddp_usage` (the API: reads
`usage_counters` and `tenants` under the tenant-assertion policy); the login
`fddp_usage_meter` (the meter and the measurement: no table privilege, four
definer functions). It fails closed on an unsafe login and checks itself.

**U7 — tests and records:** Task 37, checklist `Task_37_Usage.md`,
database check `db-0037-usage`, CI step `usage-e2e`.

## Consequences

- An event sent twice by a client is two events: ingestion gives each its
  own id, and both are stored and counted.
- The stored offsets belong to one topic. If `predictions.raw` is ever
  deleted and recreated, its rows in `usage_meter_offsets` must be deleted
  too; otherwise the meter waits until the new offsets pass the old ones.
- If Kafka expires events before the meter has read them (a very long
  outage), they are not counted.
- Not included: invoices, prices, quotas, past months, a dashboard screen.

## Deployment order

1. Apply `0037` as a superuser (after `0013` and `0026`) and set the two
   passwords.
2. Deploy the billing service (object-storage credentials with list access
   to the raw archive only).
3. Deploy the gateway and Envoy (route, assertion login `fddp_usage`).

On its first start the meter counts everything still in the topic.
