# ADR-0013: API Gateway — Envoy plus a Go auth service

**Status:** Accepted (owner, 2026-12-13, T23-01), after every automated
Task 23 check passed in run #22. Task 23 (API Gateway: G-P1 + G-P2) is
complete (owner, 2026-12-13, T23-16). The owner decided the scope on
2026-12-12 (decisions G1–G5, `FDDP_Next\GW_API_GATEWAY_SCOPE.md`).
**Date:** 2026-12-12
**Scope:** `apps/api-gateway` (the Go auth service and `envoy/envoy.yaml`),
OLTP migration `0025_gateway_role.sql`.
**Related:** EDD §11, §12, §13, §22, §23, §26, §27.4, §28; ADR-0004 (query
service authentication); ADR-0005 (tenant identity: candidate A, after the
gateway); ADR-0012 (one database login per service).

> **Amended by [ADR-0031](ADR-0031-drift-results-export.md)
> (Task 39C):** the query service has
> three export operations, making 44 built.

## Context

The EDD makes the API Gateway the only public ingress (§11, §28.1), the
place for authentication, rate limiting and routing (§12, §13), and asks for
a managed, Envoy- or Kong-class gateway rather than a hand-rolled one (§26).
Until Task 23 `apps/api-gateway` was an empty scaffold: each of the six
public services authenticates and authorizes on its own, nothing limits
request rates, and the dashboard's production build cannot log in.

## Decision

**G1 — Envoy plus a Go auth service.** Envoy (`envoyproxy/envoy:v1.39.6`,
pinned by digest) is the public listener and router. For every request it
calls the auth service through the HTTP `ext_authz` filter (path prefix
`/check`, original method and path, no body) and forwards the request only
on a 200 answer; any other answer goes back to the client unchanged. The
auth service is Go and reuses the frozen authenticators of
`packages/auth-middleware` and the policy of `packages/rbac-policy`. The
scaffold README's plan for a Go gateway is superseded; the auth service is
the EDD's "Auth Service" (§12, §13.1), not a proxy.

**G2 — scope.** G-P1 (routing, authentication, authorization) and G-P2 (rate
limits). Browser login (G-P3) followed as Task 24 (ADR-0014, complete
2026-12-14: it adds the session cookie as a third credential kind and
serves the dashboard on every path outside `/v1` and `/auth`); the
assertion issuer (G-P4) comes with ADR-0005 candidate A; API-key
management (G-P5) is separate.

**G3 — both checks.** The services keep their own authentication and
authorization unchanged; Envoy forwards the original credential. The
gateway adds a first check, it replaces nothing. The services are therefore
the reference for the gateway's rules.

**G4 — unbuilt paths.** Every request is authenticated first (401); the one
exception is a request body above 1 MiB, which Envoy refuses with 413
before authentication (r22, see Envoy configuration). Then: a
path of the contract with no service yet answers 501 "not implemented in
this phase" (the contract's `Error` body, as the distribution endpoint
already does); a contract path with another method answers 405; anything
else answers 404. Unauthenticated callers learn nothing about which paths
exist. **How the 501 is produced (r20):** Envoy treats any 5xx from the
`ext_authz` service as a failure of that service (`status_on_error`, 503),
so the auth service allows an authenticated contract-only operation (200,
no rate-limit token) and Envoy answers it with a direct 501 response (the
same JSON body). The auth service never answers 5xx. Found in run #19,
where the auth service's own 501 reached clients as 503.

**G5 — naming and evidence.** Task 23, this ADR, migration `0025`, package
revision r19; the Task 23 checklist; Envoy runs in CI only.

### Order of checks (auth service)

Before the auth service is called, Envoy refuses a request body above
1 MiB with 413 (r22).

| Step | Refusal |
|---|---|
| 1. Path safety (no `//`, dot segments, encoded `/`, `\` or `.`) and no `x-fddp-*` header | 400 |
| 2. Exactly one credential: `X-Api-Key` (API-key authenticator) or `Authorization: Bearer` (OIDC authenticator), with the tenant active (`RequireActiveTenant`) | 401 (text, as the services) |
| 3. Route: unknown 404, wrong method 405; contract-only allowed here, answered by Envoy's direct 501 | 404, 405 (501 from Envoy) |
| 4. The owning service's rule: credential kind it accepts (else 401), then RBAC `Authorize(role, resource, action)` for users or the API-key scope | 401, 403 |
| 5. Rate limit | 429 + `Retry-After` |
| 6. Allow | 200, empty body |

The one deliberate difference from the services: a request carrying both
credential headers is refused on every route (the query service's rule,
ADR-0004); the OIDC-only services would ignore `X-Api-Key`.

### Route table

17 built operations, each with its service's accepted credential kinds and
rule (`apps/api-gateway/routes.go`): model registry (5, OIDC,
`model/model_version`), baseline (2, OIDC, `baseline`), ingestion (1, API key,
scope `ingest`), alert rules (4, OIDC, `alert_rule`), query (2, OIDC read or
API-key scope `query:read`), notification channels (3, OIDC,
`notification_channel`). 20 contract-only operations answer 501. A test
keeps the table equal to `openapi.yaml`, a test keeps Envoy's routes equal to
the table, and the CI suite compares the gateway's decision with each
service's own for every operation and kind of principal.

### Envoy configuration

`normalize_path`, `merge_slashes`, `path_with_escaped_slashes_action:
REJECT_REQUEST`; `use_remote_address`, no trusted forwarding hops;
`ext_authz` with `failure_mode_allow: false` and `status_on_error: 503`
(fail closed); only `x-api-key` and `x-fddp-*` forwarded to the auth service
besides the defaults; direct-response routes answering the 20
contract-only operations 501 (JSON) and a direct 404 for anything else
(every route regex stays under Envoy's default RE2 program-size limit of
100, checked by a unit test);
request bodies above 1 MiB (the ingestion limit)
refused with 413 by the buffer filter, which runs before `ext_authz`
(r22: with `ext_authz` first, run #21's 1.5 MiB upload got no answer within
20 s, where run #19 got 413; the filter order is checked by a unit test);
headers with underscores refused; no admin interface;
access logs without credentials.

### Headers

`x-fddp-*` is the gateway's reserved namespace for future gateway-to-service
headers (the candidate-A assertion). A client request carrying any such
header is **refused (400)** rather than stripped: stricter, observable in
tests, and independent of Envoy's header-removal mechanisms. No identity
header is added to forwarded requests in this ticket.

### Rate limits

Token buckets in Redis, one per tenant and one per API key (users: tenant
bucket only), checked and taken atomically by one Lua script, so every
gateway replica shares them. A request needs a token in each of its buckets;
when one is empty nothing is taken and the answer is 429 with
`Retry-After` (whole seconds, at least 1). Requests refused earlier (400,
401, 403, 404, 405, 501) take no token. Defaults (configurable,
`RATE_LIMIT_TENANT_RPS/_BURST`, `RATE_LIMIT_KEY_RPS/_BURST`): tenant 400/s,
burst 800; API key 200/s, burst 400. One default for every tenant
(`tenants.tier` has no defined values yet). The owner chose these on
2026-12-25 from the load test's numbers (Task 42,
[`tools/load-test`](../../tools/load-test/README.md)); until then they were
100/s and 50/s, with bursts of 200 and 100.

**Redis unreachable: fail open.** The request is still authenticated and
authorized, then allowed; the failure is logged and counted (`/healthz`).
Rate limiting is a fairness control, and failing closed would stop all
traffic on a cache outage. The owner accepted fail open and the first
defaults (2026-12-13, T23-10); the alternative was 503.

### Database login (migration 0025)

The auth service logs in as `fddp_gateway` (ADR-0012: one login per
service) with EXECUTE on `lookup_api_key_by_hash(TEXT)` and SELECT on
`tenants` (the active-tenant guard, under the tenant policy) and nothing
else; created without a password and checked fail-closed as in `0024`.

## Consequences

- One public entry point with uniform 401/404/405/501 answers, a single
  place for rate limits, and path normalization before any service sees a
  path. The services stay reachable only on the internal network
  (deployment), and still check every request themselves.
- Each request is authenticated twice (gateway and service). API-key
  results are cached in Redis by both (same key scheme), token checks are
  local, so the added cost is small; not yet measured under load.
- **Not done here:** browser login and sessions (G-P3, Task 24, ADR-0014), signed tenant
  assertions (G-P4, candidate A), API-key management (G-P5), mTLS between
  services, per-tier limits, quotas, and Envoy's connection and overload
  limits (Envoy warns at start-up that no downstream connection limit is
  set; left for the Deployment ticket, owner 2026-12-13). The
  caller-settable `app.tenant_id` (ADR-0005 T2) is unchanged.
- Deployments need the `fddp_gateway` password (out of band) and the
  pinned Envoy image; the auth service runs next to Envoy
  (`127.0.0.1:8080`), the services under their own names (`<service>:8080`).

## Alternatives considered

- **Kong with plugins:** also EDD §26-conformant, but the API-key lookup,
  the services' rules and later the assertion signing would be custom
  plugins (Lua or Kong's Go plugin server), with less reuse and harder tests.
- **A Go gateway on `auth-middleware`:** simplest and fully testable
  locally, but a hand-rolled proxy, which EDD §26 rejects.
- **Trusting the gateway (services read an identity header):** forgeable by
  anything that reaches a service until assertions are signed (G-P4); and
  every service would change.
- **Stripping `x-fddp-*` instead of refusing it:** depends on Envoy's
  header-removal options and is not observable from outside; refusing is
  stricter.

## Verification

Task 23 checklist (`Task_23_API_gateway.md`, T23-01…T23-16): the route table
against the contract, Envoy's routes against the table, every outcome of the
auth service, the services' rules per operation, the CI suite through real
Envoy (decisions equal to the services', unbuilt and unknown paths, path and
header safety, both checks active, rate limits), fail-closed Envoy, the
`fddp_gateway` login, every existing suite, and the end-to-end chain through
the gateway.

**Run #22 (r22):** every automated Task 23 check passed (315 rows, 0 FAIL),
including 221 gateway decisions equal to the services', both 413 cases, and
the auth-service-down 503 check.

**Deployment:** `0025` is **approved for deployment** (owner, 2026-12-13,
T23-15; approval only): apply it after `0024`, and set the `fddp_gateway`
password out of band before the gateway starts (db-schema README,
"Deployment approval").
