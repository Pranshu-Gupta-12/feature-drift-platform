# infra/ci-cd

**Status:** CI implemented (Task 2, extended by later tasks); the deployment
pipeline is not built yet.

**Purpose (EDD §30):** CI/CD pipeline configuration — lint, unit/contract
tests, image build, security scan, canary deploy, and progressive rollout
stages, using monorepo path-based change detection so only affected
services are rebuilt/redeployed per commit.

## Continuous integration (`.github/workflows/`)

Every workflow runs on a push or pull request to `main` that touches one of
its paths, and can also be started by hand (`workflow_dispatch`). Each file
begins with a comment block giving the details.

| Workflow | What it checks | Runs when these change |
|---|---|---|
| `go.yml` — Go Validation | finds every `go.mod` under `apps/`, `workers/`, `packages/`, `sdks/go-sdk`; `go vet`, `go build` and `go test` per module | every Go app, worker and package directory, `packages/db-schema/**`, `sdks/go-sdk/**` |
| `python.yml` — Python Validation | `ruff` and `pytest` for `packages/drift-engine`, `sdks/python-sdk` (Task 46: also on Python 3.11), `workers/baseline-stats-worker` and `workers/batch-worker` (the workers get the drift engine installed first) | those four directories |
| `db-schema.yml` — DB Schema and RBAC Policy Validation | OLTP and TimescaleDB migrations apply to empty PostgreSQL 16 / TimescaleDB service containers, and a re-run applies nothing; `validate_policy.py` checks the RBAC policy against EDD §23 and `users.role` | `packages/db-schema/**`, `packages/rbac-policy/**` |
| `schema-contracts.yml` — Schema Contracts Validation | the OpenAPI spec validates; every Protobuf file compiles | `packages/schema-contracts/**` |
| `web-dashboard.yml` — Web Dashboard Validation | `npm ci`; the generated API client matches the OpenAPI contract; strict type-check; tests; build; no development token input in the production bundle | `apps/web-dashboard/**`, `packages/schema-contracts/openapi/**` |
| `node-sdk.yml` — Node SDK Validation | lint and tests | `sdks/node-sdk/**` |
| `structure-verify.yml` — Structure Verification | `tools/verify-structure.sh`: the EDD §25 layout, the authorized `go.mod` / Python / Node manifests, and nothing else | every push and pull request |
| `docs-lint.yml` — Documentation Lint | `markdownlint-cli2` (config `.markdownlint-cli2.jsonc`; the EDD copies are excluded) | any `*.md` |
| `yaml-lint.yml` — YAML Config Validation | every YAML file parses | any `*.yml` / `*.yaml` |

A workflow whose project has no code yet (for example `sdks/node-sdk`)
detects that and skips its lint and test steps visibly
instead of passing on nothing.

Every workflow file also has its own path filter, so a change touching only
one module runs only the workflows that cover it. When a new module is
added, its directory must be added to the matching workflow's filters
(`go.yml` lists every Go module directory explicitly).

## Not built yet (EDD §30)

Container image builds, security scanning, deployment, canary releases and
progressive rollout. Nothing in this repository deploys anything.
