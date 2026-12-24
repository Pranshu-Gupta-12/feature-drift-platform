#!/usr/bin/env python3
"""
packages/rbac-policy/validate_policy.py

Validates packages/rbac-policy/policy.yaml (Phase 0, Task 7). This is a
TEST/VALIDATION script only — it does not define authorization behavior
for any service to consume, and the small lookup helper below exists
solely so this script can check policy.yaml's own data; it is not a
service-consumable authorize() implementation (that is explicitly out
of scope for Task 7, deferred to when apps/rbac-service is actually
built).

What this checks:
  1. policy.yaml parses as valid YAML with the expected top-level shape.
  2. Exactly the 5 roles EDD §23 names exist (no more, no fewer).
  3. Exactly the 10 resource types exist (no more, no fewer): the 6 EDD §23
     names, plus notification_channel (Task 20, ADR-0009, OD-4 = C — a
     recorded deviation; Owner and Admin only), tenant (Task 35,
     ADR-0025 — workspace settings; Owner read and update only),
     audit_log (Task 36, ADR-0026 — Owner read and create only) and
     training_setting (Task 43, ADR-0035 — Owner and Admin update).
  4. The full grant matrix matches an independent transcription of EDD
     §23's diagram (see EXPECTED_MATRIX below) — this is a second,
     independent restatement used ONLY to verify policy.yaml is correct
     (standard "check the implementation against an independently
     re-derived spec" test practice), not a second artifact any service
     would ever load instead of policy.yaml.
  5. Every (role, resource) pair NOT in EXPECTED_MATRIX is confirmed
     absent from policy.yaml's grants for that role — i.e. default-deny
     holds for all 50 (5 roles x 10 resources) cells, not just the
     granted ones.
  6. policy.yaml's `roles` list matches, exactly, the role values
     allowed by the `users.role` CHECK constraint added in
     packages/db-schema/migrations/0003_create_users.sql — read from
     that actual file, not hand-copied, so this check breaks loudly if
     the two ever drift apart.

Usage:
    pip install pyyaml   # not checked in as a dependency manifest,
                          # same ad hoc pattern Task 4 used for
                          # openapi-spec-validator
    python3 packages/rbac-policy/validate_policy.py

Exit code 0 on success, non-zero (with a message identifying the exact
failing check) otherwise.
"""

import re
import sys
from pathlib import Path

try:
    import yaml
except ImportError:
    print("ERROR: PyYAML is required. Install with: pip install pyyaml", file=sys.stderr)
    sys.exit(2)

REPO_ROOT = Path(__file__).resolve().parents[2]
POLICY_PATH = Path(__file__).resolve().parent / "policy.yaml"
USERS_MIGRATION_PATH = REPO_ROOT / "packages" / "db-schema" / "migrations" / "0003_create_users.sql"

EXPECTED_ROLES = ["owner", "admin", "ml_engineer", "viewer", "billing_admin"]

EXPECTED_RESOURCES = [
    "model/model_version",
    "baseline",
    "alert_rule",
    "api_key",
    "billing/invoice",
    "user/role_management",
    # Task 20 (ADR-0009, OD-4 = C): not drawn in EDD §23; recorded deviation.
    "notification_channel",
    # Task 35 (ADR-0025): workspace settings; Owner read and update only.
    "tenant",
    # Task 36 (ADR-0026): the audit log; Owner read and create (export) only.
    "audit_log",
    # Task 43 (ADR-0035): Owner and Admin update; ml_engineer and viewer read.
    "training_setting",
]

CRUD = ["create", "read", "update", "delete"]
READ_ONLY = ["read"]

# Independent transcription of EDD §23's role -> resource -> action
# diagram, used only to verify policy.yaml — see module docstring.
# A (role, resource) pair absent here means "must be absent (deny) in
# policy.yaml too."
EXPECTED_MATRIX = {
    "owner": {
        "model/model_version": CRUD,
        "baseline": CRUD,
        "alert_rule": CRUD,
        "api_key": CRUD,
        "billing/invoice": CRUD,
        "user/role_management": CRUD,
        "notification_channel": CRUD,
        "tenant": ["read", "update"],
        "audit_log": ["create", "read"],
        "training_setting": ["read", "update"],
    },
    "admin": {
        "model/model_version": CRUD,
        "baseline": CRUD,
        "alert_rule": CRUD,
        "api_key": CRUD,
        "billing/invoice": READ_ONLY,
        "notification_channel": CRUD,
        "training_setting": ["read", "update"],
    },
    "ml_engineer": {
        "model/model_version": CRUD,
        "baseline": CRUD,
        "alert_rule": CRUD,
        "api_key": READ_ONLY,
        "training_setting": READ_ONLY,
    },
    "viewer": {
        "model/model_version": READ_ONLY,
        "baseline": READ_ONLY,
        "alert_rule": READ_ONLY,
        "training_setting": READ_ONLY,
    },
    "billing_admin": {
        "billing/invoice": CRUD,
    },
}


def check(condition: bool, message: str, failures: list):
    if not condition:
        failures.append(message)


def grants_for(policy: dict, role: str, resource: str):
    """Test-only lookup helper — reads policy.yaml's own data structure
    for assertions in this script. Not an authorize() implementation:
    it has no caller outside this validation script and makes no
    allow/deny decision beyond "what does the file literally say."
    """
    return policy.get("grants", {}).get(role, {}).get(resource)


def main() -> int:
    failures: list = []

    # --- 1. Parses as valid YAML with expected top-level shape ---
    raw = POLICY_PATH.read_text()
    policy = yaml.safe_load(raw)
    check(isinstance(policy, dict), "policy.yaml did not parse to a mapping", failures)
    for key in ("version", "roles", "resources", "grants"):
        check(key in policy, f"policy.yaml missing top-level key: {key}", failures)
    if failures:
        _report(failures)
        return 1

    # --- 2. Exactly the 5 expected roles ---
    actual_roles = policy["roles"]
    check(
        sorted(actual_roles) == sorted(EXPECTED_ROLES),
        f"roles mismatch: policy.yaml has {sorted(actual_roles)}, expected {sorted(EXPECTED_ROLES)}",
        failures,
    )

    # --- 3. Exactly the 9 expected resource types ---
    actual_resources = policy["resources"]
    check(
        sorted(actual_resources) == sorted(EXPECTED_RESOURCES),
        f"resources mismatch: policy.yaml has {sorted(actual_resources)}, expected {sorted(EXPECTED_RESOURCES)}",
        failures,
    )

    # --- 4 & 5. Full 5x9 matrix matches EDD §23 (plus the recorded Task 20, 35 and 36 resources), including default-deny
    #            for every unlisted cell ---
    for role in EXPECTED_ROLES:
        for resource in EXPECTED_RESOURCES:
            expected_actions = EXPECTED_MATRIX.get(role, {}).get(resource)
            actual_actions = grants_for(policy, role, resource)

            if expected_actions is None:
                check(
                    actual_actions is None,
                    f"expected DENY (no grant) for role={role!r} resource={resource!r}, "
                    f"but policy.yaml grants: {actual_actions!r}",
                    failures,
                )
            else:
                check(
                    actual_actions == expected_actions,
                    f"grant mismatch for role={role!r} resource={resource!r}: "
                    f"policy.yaml has {actual_actions!r}, expected {expected_actions!r}",
                    failures,
                )

    # --- 6. Role names consistent with users.role CHECK constraint ---
    if not USERS_MIGRATION_PATH.exists():
        failures.append(f"cannot cross-check roles: {USERS_MIGRATION_PATH} not found")
    else:
        sql = USERS_MIGRATION_PATH.read_text()
        match = re.search(r"role\s+TEXT\s+NOT\s+NULL\s+CHECK\s*\(role\s+IN\s*\(([^)]+)\)\)", sql)
        check(match is not None, "could not find users.role CHECK constraint in 0003_create_users.sql", failures)
        if match:
            db_roles = [r.strip().strip("'") for r in match.group(1).split(",")]
            check(
                sorted(db_roles) == sorted(EXPECTED_ROLES),
                f"users.role CHECK constraint values {sorted(db_roles)} do not match "
                f"policy.yaml roles {sorted(EXPECTED_ROLES)}",
                failures,
            )

    _report(failures)
    return 1 if failures else 0


def _report(failures: list) -> None:
    if failures:
        print(f"FAILED — {len(failures)} check(s) did not pass:\n")
        for f in failures:
            print(f"  - {f}")
    else:
        print("All RBAC policy checks passed:")
        print(f"  - policy.yaml parses correctly")
        print(f"  - exactly the {len(EXPECTED_ROLES)} expected roles present")
        print(f"  - exactly the {len(EXPECTED_RESOURCES)} expected resource types present")
        print(f"  - all {len(EXPECTED_ROLES) * len(EXPECTED_RESOURCES)} (role, resource) cells match EDD §23, including default-deny")
        print(f"  - policy.yaml roles consistent with users.role CHECK constraint (packages/db-schema)")


if __name__ == "__main__":
    sys.exit(main())
