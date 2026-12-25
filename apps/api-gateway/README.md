# apps/api-gateway

**Status:** Complete (Task 23, owner 2026-12-13). Design and decisions:
[ADR-0013](../../docs/architecture/ADR-0013-api-gateway.md) (Accepted;
owner decisions G1–G5, 2026-12-12). Browser login: complete (Task 24,
owner 2026-12-14);
[ADR-0014](../../docs/architecture/ADR-0014-browser-login.md) (Accepted;
owner decisions L1–L6, 2026-12-13). Tenant assertions: complete (Task 25,
owner 2026-12-15); [ADR-0015](../../docs/architecture/ADR-0015-tenant-assertions.md)
(Accepted; owner decisions A1–A6, 2026-12-14).

**Purpose (EDD §11, §12, §13, §22, §27.4, §28):** the platform's only public
ingress. **Envoy** (`envoy/envoy.yaml`) listens and routes; for every request
it calls this module's **auth service** (Envoy HTTP `ext_authz`), which
authenticates, applies the owning service's own authorization rule, answers
the paths no service implements yet, and applies rate limits. Envoy forwards
the request only on the auth service's 200.

The services keep their own authentication and authorization (owner decision
G3): the gateway is a first check, not a replacement, and forwards the
original credential.

**Browser login (Task 24, ADR-0014):** the auth service also serves
`/auth/login`, `/auth/register` (Task 39E: the same sign-in, but with
`prompt=create` the provider opens its sign-up form; its realm must allow
sign-up), `/auth/callback`, `/auth/session` and `/auth/logout` (OIDC
authorization code with PKCE) and keeps each signed-in user's tokens in a
server-side session in Redis, sealed with AES-256-GCM; the browser holds only
an `HttpOnly` session cookie. For a request with that cookie the auth service
checks the session's access token like a bearer token and tells Envoy to
send it to the service as `Authorization: Bearer` and to drop the cookie, so
the services are unchanged. Envoy serves every path outside `/v1` and
`/auth` from the dashboard's static files, on the same origin.

## What the auth service answers

Envoy refuses a request body above 1 MiB with 413 before it calls the auth
service, with or without a credential (r22).

| Step | Answer |
|---|---|
| Unsafe path (`//`, dot segments, encoded `/`, `\`, `.`) or any `x-fddp-*` header | 400 |
| `/auth/*` (the sign-in endpoints check for themselves) | 200 |
| Outside `/v1` (the dashboard's files): GET or HEAD / other methods | 200 / 405 |
| A session cookie on POST, PUT, PATCH or DELETE from another origin (CSRF) | 403 |
| No credential, a bad one, two kinds (`X-Api-Key`, `Authorization`, the session cookie), an ended session, an inactive tenant | 401 (`unauthorized`, as the services) |
| Not a contract path / contract path, other method | 404 / 405 (contract `Error` body) |
| A contract operation no service implements yet | 200 here; Envoy answers **501** with the contract `Error` body (Envoy treats a 5xx from the auth service as its failure, so the auth service never answers 5xx) |
| A credential kind the owning service does not accept / refused by its rule | 401 / 403 |
| Tenant or API-key bucket empty | 429 with `Retry-After` |
| Otherwise | 200 (Envoy forwards); for a session, with the session's access token for Envoy to send upstream |

The route table (`routes.go`) lists the 56 built operations with each
service's rule: 23 after Task 32, more since (Task 28 added the model registry's four reprocess
operations, OIDC only, making 22 built; Task 32 added the baseline service's
`listBaselines`, OIDC only, read on baselines, making 23 built; Task 33 built
`listAlerts` and `updateAlert` on the alert-rule service, OIDC only, read
and update on `alert_rule`, making 25 built; Task 34 built the RBAC service's
`inviteUser`, `updateUserRole` and `deleteUser`, OIDC only, owner only on
`user/role_management`, making 28 built; Task 35 built the RBAC service's
`getTenant` and `updateTenant` (owner only, resource `tenant`) and
`createApiKey`, `rotateApiKey` and `deleteApiKey` (resource `api_key`),
OIDC only, making 33 built; Task 36 built the audit service's
`listAuditLog`, `exportAuditLog` and the two new `getAuditLogExport` and
`downloadAuditLogExport`, OIDC only, owner only on `audit_log`, making
37 built; Task 37 built the billing service's `getUsage`, OIDC only, read on
`billing/invoice` (owner, admin, billing admin), making 38 built; Task 38 built the
ingestion service's `registerBatchUpload` and the two new
`createBatchUploadFile` and `getBatchUpload`, API key only, scope `ingest`,
making 41 built; Task 39C built the query service's three new export
operations, `exportDriftResults`, `getDriftExport` and `downloadDriftExport`,
OIDC only, read on `model/model_version`, making 44 built; Task 39E built the
model registry's new `listModelVersions`, OIDC only, read on
`model/model_version`, making 45 built, and lets a signed-in person with
`create` on `model/model_version` use the three batch-upload operations as
well as an API key; Task 43 built the model registry's six new repair
operations (`model/model_version`; the model download needs update) and
`getTrainingSetting` and `updateTrainingSetting` (resource
`training_setting`), OIDC only, making 53 built; Task 44 built the
notification service's new `listNotificationChannels`, OIDC only, read on
`notification_channel` (owner, admin), making 54 built; Task 45 built the RBAC
service's new `listUsers` (read on `user/role_management`) and `listApiKeys` (read on
`api_key`), OIDC only, making 56 built), and the one contract-only operation, `GET /v1/invoices` (Task 40 removed the two
`/v1/internal/tenants` operations from the contract: they are commands of the RBAC
service); tests keep it equal to
`packages/schema-contracts/openapi/openapi.yaml` and to Envoy's routes.

## Configuration (auth service)

| Variable | Default | Meaning |
|---|---|---|
| `PORT` | `8080` | listen port (`/check/...` for Envoy, `GET /healthz`) |
| `POSTGRES_HOST` / `_PORT` / `_DB` / `_USER` / `_PASSWORD` | `localhost` / `5432` / `fddp` / `fddp_gateway` / — | its own login (migration `0025`: API-key lookup function and `tenants` SELECT only) |
| `REDIS_ADDR` / `REDIS_PASSWORD` / `REDIS_DB` | `localhost:6379` / — / `0` | API-key cache and rate-limit buckets |
| `API_KEY_CACHE_TTL` | `5m` | as the services |
| `OIDC_ISSUER_URL`, `OIDC_CLIENT_ID`, `OIDC_TENANT_CLAIM` / `_ROLE_CLAIM` / `_SCOPE_CLAIM` | — / — / `tenant_id` / `role` / `scope` | OIDC token validation, as the services |
| `RATE_LIMIT_TENANT_RPS` / `_BURST` | `400` / `800` | tenant bucket |
| `RATE_LIMIT_KEY_RPS` / `_BURST` | `200` / `400` | API-key bucket |
| `LOGIN_CLIENT_ID` | — | browser login off when unset; the provider's client for the dashboard |
| `LOGIN_CLIENT_SECRET` | — | required with `LOGIN_CLIENT_ID` (confidential client; out of band) |
| `PUBLIC_ORIGIN` | — | required with `LOGIN_CLIENT_ID`, e.g. `https://drift.example.com`: the redirect URI and the CSRF rule |
| `SESSION_KEYS` | — | required with `LOGIN_CLIENT_ID`: `kid:base64(32 bytes)[,...]`, the first one seals (out of band) |
| `LOGIN_SCOPES` | `openid` | requested scopes |
| `SESSION_IDLE_TIMEOUT` / `SESSION_ABSOLUTE_TIMEOUT` / `SESSION_REFRESH_MARGIN` | `30m` / `12h` / `60s` | session limits; refresh when less than the margin is left |
| `ASSERTION_KEYS` | — | tenant assertions off when unset (Task 25): `kid:base64(at least 32 bytes)[,...]`, the first one signs; the same key is loaded into both databases (out of band) |
| `ASSERTION_TTL` | `60s` | an assertion's lifetime, at most `120s` |
| `ASSERTION_LOGINS` | the `0024` logins, `rbac-service=fddp_rbac` (Task 34) , `audit-service=fddp_audit_reader` (Task 36) and `billing-service=fddp_usage` (Task 37) | `service=login[+login][;...]`: the database logins each service uses, one assertion each |
| `ACCOUNTS_URL` / `ACCOUNTS_TOKEN` | — (off) | Task 34 (ADR-0024): at `/auth/callback` ask the RBAC service (`POST /internal/v1/sign-in`, the token is its `INTERNAL_TOKEN`, at least 32 characters) which tenant and role this person has; it links an invite, picks the membership used last or creates a new workspace, and sets the Keycloak attributes; the token is refreshed once when its claims differ. An unverified e-mail goes back to `/?signin=verify-email`, no membership to `/?signin=no-access`, both without a session. Off: tenant and role only from the provider, as in Task 24 |
| `HEALTH_URL` / `HEALTH_TOKEN` | — (off) | Task 42 (ADR-0040): the operator's Health page. `GET /auth/operator/health` asks `workers/platform-health` (`GET /internal/v1/health`; the token is its `INTERNAL_TOKEN`, at least 32 characters) for the operator's own browser session; others get 403, and 404 while it is off |
| `OPERATOR_EMAILS` | — (nobody) | the operators' e-mail addresses, separated by commas; one counts only when the identity provider says it is verified |

**Tenant assertions (Task 25, ADR-0015).** With `ASSERTION_KEYS`, an allowed
`/v1` request to a built operation gets one signed assertion per database
login of the routed service (`v1.<kid>.<payload>.<mac>`, HMAC-SHA256, 60 s,
at most 4 uses in the database) in `X-Fddp-Tenant-Assertion`, which Envoy
copies upstream. The database verifies it (`fddp_auth.begin_tenant`); the
request-path logins see only the verified tenant. Nothing is signed on a
refusal or a 501 route, and no assertion or key material is logged.

When Redis cannot be reached the rate limit **fails open** (logged, counted
in `/healthz`); authentication and authorization still apply (ADR-0013).

## Envoy

`envoy/envoy.yaml`, for `envoyproxy/envoy:v1.39.6@sha256:1fde8efee875e4e4f6a39a90fe49d9338e1caacce5762034ef9fb4bbb9ad6aed`.
Path normalization and escaped-slash rejection, fail-closed `ext_authz`
(503 when the auth service is down), 1 MiB request bodies (413, checked
before the auth call), no admin
interface, access logs without credentials or query strings. `/auth/*` goes
to the auth service; every other path outside `/v1` goes to the
`web-dashboard` cluster (any static file server with the dashboard build)
with a strict `Content-Security-Policy`, `nosniff`, `X-Frame-Options: DENY`
and no referrer. The page may connect to its own origin and to the origin in
Envoy's environment variable `UPLOAD_STORAGE_ORIGIN` (Task 39E, ADR-0033), for
example `https://uploads.example.com`: the address the upload links point to
(`BATCH_UPLOAD_S3_PUBLIC_ENDPOINT` of the ingestion service). Unset, browsers
block file uploads from the page; the rest works. The auth service runs next to Envoy (`127.0.0.1:8080`);
the services are addressed by name (`<service>:8080`).

## Tests

- `go test ./...` here: the route table against the contract, Envoy's
  routes against the table, the size of every Envoy route regex (Envoy
  refuses an RE2 program above 100), every outcome of the auth service, each built
  operation against its service's rule, the Redis token buckets
  (miniredis), the session store, and the sign-in flow against an
  in-process fake OIDC provider (PKCE, state, nonce, cookies, CSRF, refresh
  under concurrency, sign-out, no secrets in the log).
- `gateway_e2e_test.go` runs only in the verification harness
  (`GATEWAY_E2E_URL` set), against real Envoy, this service, the six
  services, PostgreSQL and Redis; it skips otherwise.
- `login_e2e_test.go` runs only in the verification harness
  (`LOGIN_E2E_URL` set), against real Keycloak, Envoy, this service with
  browser login on, the dashboard build and two services; it skips
  otherwise.

## Not here yet

Tenant assertions for the workers (ADR-0015 leaves them on `app.tenant_id`),
per-tenant SSO and MFA policy (the identity broker's
configuration), Envoy's connection and overload limits and TLS termination
(Deployment), mTLS between services, per-tier limits and quotas.
