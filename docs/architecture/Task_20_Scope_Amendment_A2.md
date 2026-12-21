# Task 20 Scope Amendment A2: generated dashboard client, alert-engine migration assertion, bounded live claims

> **Status: Proposed — Pending Owner Approval.** This amendment narrowly
> extends the approved Task 20 scope. It is **not** an authorization until
> the owner explicitly approves it by its SHA-256. Until then neither
> frozen-file change in §A2.1 or §A2.2 may be made. Task 20 remains
> **implemented; pending external verification**; NS-81 to NS-86 are not
> affected and are not claimed.

| Field | Value |
|---|---|
| Amends | `docs/architecture/Task_20_Final_Scope_Proposal_Notification_Service.md`, approved text SHA-256 `c4e74a3b6fc8d071b477ddc7fe81fbc3b187c54e4b38f7a08337a42390239a45` (§5, §7.4, §11.2, §12) |
| Resolves | Decision Addendum B-9 (OpenAPI change vs frozen dashboard client), B-11 (frozen alert-engine migration-count assertion), D-3 (live-claim behaviour) |
| Owner direction | 2026-10-18: proceed with the recommended resolutions; prepare narrowly scoped amendments; retain D-3 with bounded waiting and no aggressive polling; stop for approval before either frozen-file change |
| Checkpoint preserved | `feature-drift-platform-task20-implemented-pending-verification.zip`, SHA-256 `dee29c80325560fc3219e2dabf9dbe03b7d5106a7acbb7d3b534aa8ffd52c5a2`, unchanged |
| Exact changes | `Task_20_Amendment_A2_proposed_changes.patch` (SHA-256 `da5779f85933faa29eeaf00dc404c6dab9ebecba3dd2f30f59c12f72613f131e`), unified diffs against the current work tree |
| Prepared | 2026-10-18. The two frozen-file changes were made **only in a scratch candidate copy** to verify them; the work tree is unchanged for them. |

## A2.1 B-9 — regenerated dashboard client (generated output only)

**Problem.** §5 and §12.1 allow the notification-channel changes to
`packages/schema-contracts/openapi/openapi.yaml`, but `apps/web-dashboard`
commits a client generated from that file, and both the `web-dashboard`
CI job (`npm run generate:api && git diff --exit-code -- src/api/generated`)
and the W-17 test (`src/test/generated-sync.test.ts`) fail on any
difference while `apps/web-dashboard/**` is frozen (§12.2).

**Amendment.**

1. §12.1 gains exactly one path:
   `apps/web-dashboard/src/api/generated/**` — **generator output only.**
2. The only permitted way to change it is, in `apps/web-dashboard`:
   `npm ci --no-audit --no-fund` (lockfile) then `npm run generate:api`,
   with the pinned generator `@hey-api/openapi-ts` **0.99.0**
   (`package-lock.json`, unchanged), from the `openapi.yaml` that results
   from the Decision Addendum §4 change (the §5 contract).
3. **No hand edits** of generated files. Any other change under
   `apps/web-dashboard/**` — sources, tests, configuration
   (`openapi-ts.config.ts`), `package.json`, `package-lock.json` — remains
   **frozen**. If the regenerated client failed type-checking, tests or the
   build, the change would stop for a new owner decision rather than be
   patched by hand.
4. `openapi.yaml` and the regenerated client are applied **together** (one
   change set), so no committed state has a stale client.

**Effect.** `openapi.yaml` changes only in the notification-channel paths
and the `NotificationChannel*` / `VerificationError` schemas (§5). The
regenerated files are `index.ts`, `sdk.gen.ts` and `types.gen.ts`
(`client.gen.ts` and the `client/` and `core/` directories are byte-identical).

## A2.2 B-11 — alert-engine migration-count assertion

**Problem.** `workers/alert-engine/integration_test.go`
`TestMigration0019_UpgradeFromTask18Database` (frozen, §12.2) asserts
exactly one `[APPLY]` and 18 `[SKIP]` when the real `migrate.sh` upgrades a
Task 18 database. `0020` (§12.1) is a later pending file, so the runner
applies 0019 **and** 0020 — both cleanly — and the count fails (NS-70,
NS-71).

**Amendment.** §12.2 gains one exception: in
`workers/alert-engine/integration_test.go`, **only the migration-count
assertion of `TestMigration0019_UpgradeFromTask18Database`** may change, as
below. No other line of that file, and no other file under
`workers/alert-engine/**`, may change. (Tabs are shown as four spaces
below; the exact bytes are in the proposed-changes patch.)

```diff
--- a/workers/alert-engine/integration_test.go
+++ b/workers/alert-engine/integration_test.go
@@ -87,9 +87,23 @@
     if err != nil {
         t.Fatalf("upgrade: %v\n%s", err, out)
     }
-    if strings.Count(out, "[APPLY]") != 1 || !strings.Contains(out, "[APPLY] 0019_alert_engine_state.sql") || strings.Count(out, "[SKIP]") != 18 {
+    // 0001–0018 are skipped and 0019 is applied by this upgrade; any later
+    // migration in the directory (Task 20: 0020) must be applied too, after
+    // 0019, and nothing else may run.
+    var later []string
+    for _, f := range migrationFiles(t) {
+        if b := filepath.Base(f); b > "0019_alert_engine_state.sql" {
+            later = append(later, b)
+        }
+    }
+    if strings.Count(out, "[APPLY]") != 1+len(later) || !strings.Contains(out, "[APPLY] 0019_alert_engine_state.sql") || strings.Count(out, "[SKIP]") != 18 {
         t.Fatalf("upgrade output:\n%s", out)
     }
+    for _, b := range later {
+        if i := strings.Index(out, "[APPLY] "+b); i < 0 || i < strings.Index(out, "[APPLY] 0019_alert_engine_state.sql") {
+            t.Fatalf("later migration %s not applied after 0019:\n%s", b, out)
+        }
+    }
     var n, defaults int
     if err := owner.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE breach_count = 1 AND last_seen_at IS NULL AND suppressed_until IS NULL
         AND threshold_at_trigger IS NULL AND comparison_at_trigger IS NULL AND first_window_start IS NULL)
```

**Correctness is not weakened.** The assertion still requires 0001–0018 to
be skipped (exactly 18 `[SKIP]`) and 0019 to be applied by this upgrade.
It additionally requires every migration after 0019 present in the
directory to be applied, after 0019, and nothing else to run (the
`[APPLY]` count is exact: 1 + later files). On the Task 19 tree (no later
file) it reduces to the original assertion. The data checks that follow
(existing alerts intact, new columns defaulted) are unchanged. A mutation
check of the predicate rejects: 0019 skipped, 0020 present but not
applied, 0020 applied before 0019, an earlier migration re-applied, an
unexpected extra `[APPLY]`, and 17 skips.

## A2.3 D-3 — bounded live-claim behaviour (no frozen file)

§7.4 step 2, "No-op (commit, then commit the offset) when … a live claim
exists", is replaced by:

> **Live claim.** A dispatch row `in_flight` whose claim has not expired is
> never sent concurrently. The worker does **not** commit the offset; it
> re-evaluates Tx A after bounded, backing-off waits — first 1 s, doubling,
> capped at 15 s, and never sleeping past the claim's expiry (+ 250 ms).
> When the holder has recorded, the record is a stale or final no-op; when
> the claim has expired unrecorded, the worker re-sends once (§7.4 step 5).
> `NOTIFICATION_CLAIM_TTL` must lie between 35 s and **10 min**. A claim
> whose expiry lies beyond 10 min + 30 s skew (impossible for a compliant
> worker), or a total wait beyond 10.5 min for one record, is quarantined
> (`claim_anomaly`) with a `dispatch_claim_anomaly` log event — never
> waited on forever and never sent concurrently.

**Residual.** While it waits, the worker holds that record's partition
(records behind it wait, and the consumer's rebalance blocking delays group
changes) for at most the claim's remaining lifetime — normally under 60 s,
never more than the 10.5 min bound.

NS-49 is read as: "a live claim held elsewhere → no concurrent send; the
record completes as a no-op once the holder records, or re-sends once
after the claim expires". This is already implemented in
`workers/notification-dispatch-worker` (allowlisted) and covered by
`TestNS49_LiveClaimNoConcurrentSend`, `TestNS50_CrashBetweenSendAndRecord`,
`TestD3_NextClaimWaitSchedule`, `TestD3_LiveClaimWaitIsBoundedAndBacksOff`
(a 1.5 s claim costs at most 14 re-evaluations with the test cap; with
production settings a fresh 60 s claim costs 8 waits — 1, 2, 4, 8, 15, 15
and 15 s, then at most 0.25 s past the expiry) and `TestD3_ClaimAnomalyQuarantined`.

## A2.4 Updated allowlist and frozen exceptions

**§12.1 additions** (after approval only):

| Path | Change |
|---|---|
| `apps/web-dashboard/src/api/generated/**` | Pinned-generator output only (§A2.1); no hand edits |
| `workers/alert-engine/integration_test.go` | The migration-count assertion of `TestMigration0019_UpgradeFromTask18Database` only (§A2.2) |
| `docs/architecture/Task_20_Scope_Amendment_A2.md` | This document (added on approval) |

**§12.2 after the amendment.** `apps/**` except
`apps/notification-service/**` **and the generated output under
`apps/web-dashboard/src/api/generated/**`** stays frozen;
`workers/alert-engine/**` stays frozen **except that single assertion**.
Everything else in §12.2 is unchanged. **Conflict check:** no path is in
both lists; the two exceptions are the narrowest paths that resolve B-9
and B-11.

Already-allowlisted files that are updated to record the resolution:
`packages/schema-contracts/openapi/openapi.yaml` (the §5 change),
`packages/schema-contracts/README.md`, `docs/architecture/Task_20_Decision_Addendum.md`,
`docs/architecture/README.md` and the final proposal (status note only).

## A2.5 Exact proposed file changes and SHA-256

| File | Kind | Before (current work tree) | After (candidate) |
|---|---|---|---|
| `packages/schema-contracts/openapi/openapi.yaml` | allowlisted (§5 change) | `5322cd7b802c7f2be52bb1a6233f2fba8a54dc966bb98422cc65c8c0430952b7` | `375c22cfa1413895dd2a8c9a07fd5041d1fe44cc6fd898da056533e217999a09` |
| `apps/web-dashboard/src/api/generated/index.ts` | **frozen exception** — generated (§A2.1) | `c6e8ad5e1b6abe1b98f87ebbe37488cfd37b5f851fa69fb5dc974bb5e4b36264` | `e3aadcef9e79714c682a94bef6b14688a3b649ec30e8f082ae4786052f0ce1c6` |
| `apps/web-dashboard/src/api/generated/sdk.gen.ts` | **frozen exception** — generated (§A2.1) | `677a18bc660ae0aaf11533b8cf5597822be89c63d91011eb7eaa2f1f795f6958` | `d8f4eecdd9246cea6c7b8807729d6144652bb1d16adf4bede4b1efb931640b0a` |
| `apps/web-dashboard/src/api/generated/types.gen.ts` | **frozen exception** — generated (§A2.1) | `04f1606555011e52fca32db7cb6c8e05010bee7f7e8e8a237d94d141c372a11a` | `f86fdb3cefeb05a74f6b10a88d870fede6fb90d4300769e8c7716cda9db03290` |
| `workers/alert-engine/integration_test.go` | **frozen exception** — one assertion (§A2.2) | `bac81d261e6d4e7996b3a5d779ef2b1cebf579badd503bdfea39a948cb0ed57b` | `1e8235a09968a59b7e88bb4c99fd679cb0f71673099a5c524a42161e365e4da2` |
| `packages/schema-contracts/README.md` | allowlisted (records the resolution) | `ade76205cf750959c8e00603c3b49b88822e581eff8fa8c309b966d58f733168` | `8c2bc91db3d539981605d60f3f73b33bb644791245ff99cebba1144266c2ab01` |
| `docs/architecture/Task_20_Decision_Addendum.md` | allowlisted (B-9, B-11 resolved; D-3) | `a36248a8db45761bf0b9d8ab09364f9fda423db0a75cab99cc67e6db512aebc5` | `f3288051ee3fc46534653c2ed14ae90f9435522c272aa3141effb16d8e1e317f` |
| `docs/architecture/README.md` | allowlisted (index entry) | `b99f6d183a8d7255afda067bd4300cc015870dfa78634ee2c3a09c63ff9c74a9` | `7eb177719132fc439c4bac7919f7843bdbc6ebb05ba275d5894654bf74b31dd4` |
| `docs/architecture/Task_20_Final_Scope_Proposal_Notification_Service.md` | allowlisted (status note only) | `32ad6bbd1d628882909de1946b1f63fc55a40b3734292211320c11c0248dabc2` | `4a81ad36b653035237cda25882ee6d3e182bb6fc26d8690f0f5dce4050df24b9` |
| `docs/architecture/Task_20_Scope_Amendment_A2.md` | new (this document) | — | SHA-256 given in the approval request (a document cannot contain its own hash) |

## A2.6 Verification on the scratch candidate (work tree + every change above)

| Check | Result |
|---|---|
| `openapi-spec-validator` on the amended `openapi.yaml` | OK |
| Dashboard `npm ci` from the unchanged lockfile; `npm run generate:api` (pinned `@hey-api/openapi-ts` 0.99.0) | OK; only `index.ts`, `sdk.gen.ts`, `types.gen.ts` change |
| CI sync step (regenerate again, compare with the committed output) | Identical — deterministic, no diff |
| W-17 `generated-sync.test.ts` and all dashboard tests (`npm test`) | 6 files, 39 tests PASS |
| Negative control: amended contract with the **old** client | W-17 FAIL ("committed index.ts is stale") — the regeneration is required |
| Unchanged work tree (current contract): W-17 | PASS |
| `npm run typecheck` (strict), `npm run build`, production-bundle check | PASS, PASS, no development token UI |
| `workers/alert-engine` full suite with §A2.2 | 73 PASS, 0 FAIL (`TestMigration0019_UpgradeFromTask18Database` PASS; it fails on the current work tree) |
| Mutation check of the §A2.2 predicate (7 synthetic runner outputs and the Task 19 case) | All classified as expected |
| Full regression (every Go module, drift-engine pytest, ruff) | 0 FAIL: auth-middleware 90, rbac-policy 13, model-registry 32, ingestion 75, archival 44, baseline 67, stream-worker 147, query-service 131, audit 68, audit-service 77, alert-rule-service 68, **alert-engine 73**, notification-delivery 29, notification-service 79, dispatch-worker 31; pytest 155; ruff clean |
| `-race`: notification-delivery, notification-service, dispatch-worker, alert-engine, audit | ok, 0 data races |
| CI-equivalent run with no database (three new modules, alert-engine) | 0 FAIL |
| `verify-structure.sh`; `validate_policy.py`; YAML parse; protoc syntax | 104/0; 7 resources and 35 cells; OK; OK |
| `markdownlint-cli2@0.13.0` | No new findings versus the baseline (57 pre-existing) |
| Patch | Applies cleanly with `patch -p1` to the current work tree and reproduces the candidate exactly |

## A2.7 Effect on criteria and status

- NS-70 and NS-71 are expected to move from FAIL to PASS once the
  amendment is applied (shown on the candidate; re-run after application).
- NS-05 is unchanged: `verify-structure.sh` passes; the docs lint has 57
  pre-existing findings on the baseline (in frozen files and two
  pre-existing lines), none introduced by Task 20.
- NS-81 to NS-85 and NS-86 remain **NOT RUN**; nothing here is
  real-infrastructure evidence.
- Migrations: `0020` remains not approved for deployment; every migration
  test ran on disposable scratch databases only.

*Nothing in this amendment was applied to the work tree's frozen files,
committed, deployed, or applied to any shared database.*
