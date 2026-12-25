#!/usr/bin/env bash
#
# tools/verify-structure.sh
#
# Task 1 + Task 2 + Task 3 + Task 8 + Task 11 + Task 12 + Task 13 + Task 14 + Task 15 + Task 16 + Task 17 verification test.
# Confirms the monorepo directory structure matches EDD §25 exactly:
# every required directory exists, every leaf directory that should
# have been documented in Task 1 has a README.md, and the required
# root-level files exist. It also confirms Task 2's CI/CD workflows
# are present, Task 3's local dev stack docker-compose.yml exists at
# its expected path (and nowhere else), and that go.mod exists at
# exactly the paths authorized so far — packages/auth-middleware
# (Task 8), and, as of Task 11, packages/rbac-policy and
# apps/model-registry-service, as of Task 12, apps/ingestion-service,
# as of Task 13, workers/archival-worker (ADR-0002), and, as of
# Task 14, apps/baseline-service, and, as of Task 16,
# workers/stream-worker (ADR-0003), and, as of Task 17,
# apps/query-service (ADR-0004) — and nowhere else. Python/Node
# dependency manifests remain forbidden everywhere, with these
# exceptions: as of Task 15, packages/drift-engine/pyproject.toml (the
# EDD §20/§26 Python drift-engine library), and, as of Task 17,
# apps/web-dashboard/package.json (the EDD §26 React + TypeScript SPA,
# ADR-0004), and, as of r8, workers/baseline-stats-worker/pyproject.toml
# (ADR-0010), workers/batch-worker/pyproject.toml (ADR-0016) and
# sdks/python-sdk/pyproject.toml (ADR-0038). No other pyproject.toml, setup.py, setup.cfg, Pipfile,
# package.json or requirements.txt is allowed. Every search ignores
# node_modules/ (installed dependencies, never committed).
#
# Usage: bash tools/verify-structure.sh
# Exit code: 0 if all checks pass, 1 if any check fails.

set -uo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

PASS=0
FAIL=0

check_dir() {
  local dir="$1"
  if [ -d "$dir" ]; then
    echo "  [OK]   directory exists: $dir"
    PASS=$((PASS + 1))
  else
    echo "  [FAIL] missing directory: $dir"
    FAIL=$((FAIL + 1))
  fi
}

check_file() {
  local file="$1"
  if [ -f "$file" ]; then
    echo "  [OK]   file exists: $file"
    PASS=$((PASS + 1))
  else
    echo "  [FAIL] missing file: $file"
    FAIL=$((FAIL + 1))
  fi
}

echo "=== Verifying root-level files ==="
check_file "README.md"
check_file ".gitignore"
check_file "Makefile"

echo ""
echo "=== Verifying top-level category directories (EDD §25) ==="
TOP_LEVEL_DIRS=(apps workers packages sdks infra docs tools)
for d in "${TOP_LEVEL_DIRS[@]}"; do
  check_dir "$d"
done

echo ""
echo "=== Verifying leaf directories and their README.md (EDD §25) ==="
LEAF_DIRS=(
  "apps/api-gateway"
  "apps/ingestion-service"
  "apps/model-registry-service"
  "apps/baseline-service"
  "apps/alert-rule-service"
  "apps/notification-service"
  "apps/query-service"
  "apps/rbac-service"
  "apps/audit-service"
  "apps/billing-service"
  "apps/web-dashboard"
  "workers/stream-worker"
  "workers/batch-worker"
  "workers/backfill-worker"
  "workers/notification-dispatch-worker"
  "workers/archival-worker"
  "workers/baseline-stats-worker"
  "packages/drift-engine"
  "packages/schema-contracts"
  "packages/rbac-policy"
  "packages/observability-sdk"
  "packages/auth-middleware"
  "packages/common-types"
  "packages/audit"
  "packages/notification-delivery"
  "sdks/python-sdk"
  "sdks/node-sdk"
  "sdks/go-sdk"
  "infra/terraform"
  "infra/kubernetes"
  "infra/ci-cd"
  "docs/architecture"
  "docs/runbooks"
  "tools/schema-codegen"
  "tools/local-dev-stack"
  "tools/load-test"
)

for d in "${LEAF_DIRS[@]}"; do
  check_dir "$d"
  check_file "$d/README.md"
done

echo ""
echo "=== Verifying EDD and ADR are present in docs/architecture ==="
check_file "docs/architecture/Feature_Drift_Detection_Platform_EDD.md"
check_file "docs/architecture/ADR-0001-stack-authority.md"
check_file "docs/architecture/ADR-0002-archival-worker.md"
check_file "docs/architecture/ADR-0010-baseline-stats-worker.md"

echo ""
echo "=== Verifying no premature Task 2+ artifacts exist ==="
FORBIDDEN_PATTERNS_FOUND=0
# Task 34: tools/local-dev-stack/keycloak/docker-compose.keycloak.yml (local
# sign-in and sign-up) and Task 41: docker-compose.demo.yml (the one-command demo,
# ADR-0034) are the compose files allowed besides the Task 3 stack.
EXTRA_COMPOSE_FILES="$(find . -iname "docker-compose*.yml" -not -path "*/node_modules/*" -not -path "./tools/local-dev-stack/docker-compose.yml" -not -path "./tools/local-dev-stack/keycloak/docker-compose.keycloak.yml" -not -path "./tools/local-dev-stack/docker-compose.demo.yml")"
if [ -f "tools/local-dev-stack/docker-compose.yml" ]; then
  echo "  [OK]   local dev stack docker-compose.yml present (correct — Task 3 is complete)"
  PASS=$((PASS + 1))
else
  echo "  [FAIL] missing tools/local-dev-stack/docker-compose.yml — expected now that Task 3 is complete"
  FORBIDDEN_PATTERNS_FOUND=1
  FAIL=$((FAIL + 1))
fi

if [ -n "$EXTRA_COMPOSE_FILES" ]; then
  echo "  [FAIL] found docker-compose file(s) outside tools/local-dev-stack — out of scope until later tasks"
  FORBIDDEN_PATTERNS_FOUND=1
  FAIL=$((FAIL + 1))
else
  echo "  [OK]   no docker-compose files outside tools/local-dev-stack (correct)"
  PASS=$((PASS + 1))
fi

if [ -d ".github/workflows" ] && [ -n "$(ls -A .github/workflows 2>/dev/null)" ]; then
  echo "  [OK]   CI/CD workflow files present (correct — Task 2 is complete)"
  PASS=$((PASS + 1))
else
  echo "  [FAIL] missing CI/CD workflow files — expected now that Task 2 is complete"
  FORBIDDEN_PATTERNS_FOUND=1
  FAIL=$((FAIL + 1))
fi

ALLOWED_GO_MODULES="./packages/auth-middleware/go.mod
./packages/rbac-policy/go.mod
./apps/model-registry-service/go.mod
./apps/ingestion-service/go.mod
./workers/archival-worker/go.mod
./apps/baseline-service/go.mod
./workers/stream-worker/go.mod
./apps/query-service/go.mod
./packages/audit/go.mod
./apps/audit-service/go.mod
./apps/alert-rule-service/go.mod
./workers/alert-engine/go.mod
./packages/notification-delivery/go.mod
./apps/notification-service/go.mod
./workers/notification-dispatch-worker/go.mod
./apps/api-gateway/go.mod
./apps/rbac-service/go.mod
./apps/billing-service/go.mod
./tools/local-dev-stack/demo/seeder/go.mod
./workers/platform-health/go.mod
./tools/load-test/go.mod"
EXTRA_GO_MODULES="$(find . -iname "go.mod" -not -path "*/node_modules/*" | grep -vFx "$ALLOWED_GO_MODULES")"

for expected in $ALLOWED_GO_MODULES; do
  if [ -f "$expected" ]; then
    echo "  [OK]   $expected present (correct)"
    PASS=$((PASS + 1))
  else
    echo "  [FAIL] missing $expected — expected now that Task 8/Task 11/Task 12/Task 13/Task 14/Task 16/Task 17/Platform Audit Capability/Task 18/Task 19/Task 20/Task 23/Task 41 is complete"
    FORBIDDEN_PATTERNS_FOUND=1
    FAIL=$((FAIL + 1))
  fi
done

if [ -n "$EXTRA_GO_MODULES" ]; then
  echo "  [FAIL] found go.mod file(s) outside the allowed Task 8/Task 11/Task 12/Task 13/Task 14/Task 16/Task 17/Platform Audit Capability/Task 18/Task 19/Task 20/Task 23/Task 34/Task 37/Task 41/Task 42 paths — out of scope until later tasks"
  echo "$EXTRA_GO_MODULES" | sed 's/^/         /'
  FORBIDDEN_PATTERNS_FOUND=1
  FAIL=$((FAIL + 1))
else
  echo "  [OK]   no go.mod files outside packages/auth-middleware, packages/rbac-policy, apps/model-registry-service, apps/ingestion-service, workers/archival-worker, apps/baseline-service, workers/stream-worker, apps/query-service, packages/audit, apps/audit-service, apps/alert-rule-service, workers/alert-engine, packages/notification-delivery, apps/notification-service, workers/notification-dispatch-worker, apps/api-gateway, apps/rbac-service, apps/billing-service, tools/local-dev-stack/demo/seeder, workers/platform-health (correct)"
  PASS=$((PASS + 1))
fi

# Task 17: the web dashboard (React + TypeScript, EDD §26) is the only
# authorized Node manifest; requirements.txt remains forbidden everywhere.
ALLOWED_NODE_MANIFEST="./apps/web-dashboard/package.json"
if [ -f "$ALLOWED_NODE_MANIFEST" ]; then
  echo "  [OK]   $ALLOWED_NODE_MANIFEST present (correct — Task 17 is complete)"
  PASS=$((PASS + 1))
else
  echo "  [FAIL] missing $ALLOWED_NODE_MANIFEST — expected now that Task 17 is complete"
  FORBIDDEN_PATTERNS_FOUND=1
  FAIL=$((FAIL + 1))
fi

EXTRA_NODE_PY_MANIFESTS="$(find . \( -iname "requirements.txt" -o -iname "package.json" \) -not -path "*/node_modules/*" | grep -vFx "$ALLOWED_NODE_MANIFEST" || true)"
if [ -n "$EXTRA_NODE_PY_MANIFESTS" ]; then
  echo "  [FAIL] found Python/Node dependency manifests outside apps/web-dashboard — out of scope until later tasks"
  echo "$EXTRA_NODE_PY_MANIFESTS" | sed 's/^/         /'
  FORBIDDEN_PATTERNS_FOUND=1
  FAIL=$((FAIL + 1))
else
  echo "  [OK]   no requirements.txt and no package.json outside apps/web-dashboard (correct)"
  PASS=$((PASS + 1))
fi

# Task 15: the drift-engine Python library, (r8, ADR-0010) the baseline
# statistics worker and (Task 26, ADR-0016) the batch worker are the only
# authorized Python project manifests.
ALLOWED_PY_MANIFEST="./packages/drift-engine/pyproject.toml
./workers/baseline-stats-worker/pyproject.toml
./workers/batch-worker/pyproject.toml
./sdks/python-sdk/pyproject.toml"
for expected in $ALLOWED_PY_MANIFEST; do
  if [ -f "$expected" ]; then
    echo "  [OK]   $expected present (correct — Task 15 / r8 ADR-0010 / Task 26 ADR-0016)"
    PASS=$((PASS + 1))
  else
    echo "  [FAIL] missing $expected — expected now that Task 15 / r8 ADR-0010 / Task 26 ADR-0016 is in place"
    FORBIDDEN_PATTERNS_FOUND=1
    FAIL=$((FAIL + 1))
  fi
done

EXTRA_PY_MANIFESTS="$(find . \( -iname "pyproject.toml" -o -iname "setup.py" -o -iname "setup.cfg" -o -iname "Pipfile" \) -not -path "*/node_modules/*" | grep -vFx "$ALLOWED_PY_MANIFEST" || true)"
if [ -n "$EXTRA_PY_MANIFESTS" ]; then
  echo "  [FAIL] found Python project manifest(s) outside packages/drift-engine, workers/baseline-stats-worker, workers/batch-worker and sdks/python-sdk — out of scope until later tasks"
  echo "$EXTRA_PY_MANIFESTS" | sed 's/^/         /'
  FORBIDDEN_PATTERNS_FOUND=1
  FAIL=$((FAIL + 1))
else
  echo "  [OK]   no Python project manifests outside packages/drift-engine, workers/baseline-stats-worker, workers/batch-worker and sdks/python-sdk (correct)"
  PASS=$((PASS + 1))
fi

echo ""
echo "=================================================="
echo "Structure verification complete: $PASS passed, $FAIL failed"
echo "=================================================="

if [ "$FAIL" -ne 0 ]; then
  exit 1
fi

exit 0
