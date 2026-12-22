# packages/auth-middleware

**Status:** Authentication framework (Task 8), API-key authentication
(Task 9), and OIDC authentication (Task 10) are all implemented, and used
by the six API services and, since Task 23, the API Gateway's auth service.
This package has no authorization-code login flow or session/refresh-token
management; since Task 24 the API Gateway's auth service has them
(ADR-0014) and checks a session's access token with this package's
`OIDCAuthenticator` — see "What's deferred" below.

**Purpose (EDD §22, §25):** Shared middleware for validating credentials
(JWTs for human-user sessions, API keys for machine-to-machine
ingestion) and resolving the authenticated principal's tenant/scopes for
downstream handlers, so no service re-implements authentication
independently. Used by `apps/api-gateway` and any service that accepts
direct external traffic (still unbuilt — see "What's deferred").

## What's here

| File | Task | Provides |
|---|---|---|
| `principal.go` | 8 | `Principal` — the authenticated identity: `TenantID`, `Subject`, `Role`, `Scopes`, `AuthMethod` |
| `authenticator.go` | 8 | `Authenticator` — a one-method interface (`Authenticate(*http.Request) (*Principal, error)`) that any credential-verification mechanism implements |
| `middleware.go` | 8 | `Middleware(Authenticator) func(http.Handler) http.Handler` — generic `net/http` middleware: calls the given `Authenticator`, injects the resulting `Principal` into the request context on success, writes 401 and never calls the downstream handler on failure |
| `context.go` | 8 | `WithPrincipal` / `FromContext` — carry a `Principal` through `context.Context` |
| `apikey_hash.go` | 9 | `GenerateKey()`, `HashKey()` — credential format (32 random bytes, base64url) and deterministic SHA-256 hashing |
| `apikey_lookup.go` | 9 | `apiKeyLookup` interface + `pgxAPIKeyLookup`, the real PostgreSQL-backed lookup via the SECURITY DEFINER function |
| `apikey_cache.go` | 9 | `apiKeyCache` — Redis cache layer, 5-minute default TTL, `apikey:<sha256>` key scheme |
| `apikey_authenticator.go` | 9 | `APIKeyAuthenticator` — concrete `Authenticator` for `X-Api-Key` header credentials |
| `oidc_config.go` | 10 | `OIDCConfig`, `NewOIDCAuthenticator` — OIDC discovery against a configured issuer |
| `oidc_authenticator.go` | 10 | `OIDCAuthenticator` — concrete `Authenticator` for `Authorization: Bearer <JWT>` credentials |

## Principal and context

`Principal` is the trusted result of authentication — every field on it
must come from a verified credential, never from anything
client-supplied:

```go
type Principal struct {
    TenantID   string   // the ONLY trusted source of tenant context
    Subject    string   // user ID (human) or API key ID (machine)
    Role       string   // one of the 5 EDD §23 roles (API keys: always empty)
    Scopes     []string // fine-grained per-credential permissions
    AuthMethod string   // "api_key" or "oidc"
}
```

**`TenantID` must come from the authenticated principal, never from a
client-supplied tenant ID.** This is EDD §28's explicit tenant-spoofing
mitigation: *"deriving tenant_id exclusively from the authenticated
principal (API key/JWT claim), never trusting a client-supplied tenant
identifier in the request body/path."* Neither `Authenticator`
implementation in this package accepts a tenant ID from a request
parameter, header, query string, or body — only from the verified
credential itself (API key row's `tenant_id` column, or a verified JWT
claim).

A handler downstream of `Middleware` retrieves the principal with:

```go
principal, ok := authmiddleware.FromContext(r.Context())
```

## Task 9 — API-key authentication

`APIKeyAuthenticator` implements the flow: `X-Api-Key` header → SHA-256
hash → Redis lookup (cache-first) → on miss, PostgreSQL lookup via
`packages/db-schema/migrations/0015_add_api_key_lookup_function.sql`'s
narrowly-scoped `SECURITY DEFINER` function → constant-time verification
(`crypto/subtle.ConstantTimeCompare`) → `revoked_at IS NULL` check →
`Principal` construction.

- **Credential format:** 32 cryptographically random bytes
  (`crypto/rand`), base64url-encoded without padding, no prefix (EDD
  does not specify one).
- **Hashing:** deterministic SHA-256 — required because
  `api_keys.hashed_key` (Task 5) is a `UNIQUE` column looked up by
  equality; a salted hash (bcrypt/argon2/scrypt) cannot support that
  lookup pattern.
- **The RLS chicken-and-egg problem:** `api_keys` has Row-Level Security
  enabled, but authenticating a request means discovering `tenant_id`
  *from* the key — before any `app.tenant_id` session variable can be
  set. Migration `0015`'s `SECURITY DEFINER` function is the one
  deliberate, narrowly-scoped exception to RLS: it accepts only a hash,
  returns only the 5 columns needed to authenticate, performs exactly
  one query, and is granted `EXECUTE` only to the restricted `fddp_app`
  runtime role — never `PUBLIC`. See that migration file's header
  comment for the full security model.
- **Redis caching:** cache-first, 5-minute default TTL, key
  `apikey:<sha256>`. PostgreSQL remains the source of truth. Both
  *valid* and *revoked* results are cached — a key revoked after being
  cached as valid remains authenticatable until its cache entry's TTL
  naturally expires (EDD §22: "TTL-based invalidation on revoke" — a
  deliberate, bounded staleness window, not a bug).
- **Rotation window (Task 35,
  [ADR-0025](../../docs/architecture/ADR-0025-tenant-settings-and-api-keys.md)):**
  a key is revoked only once its `revoked_at` has passed. A rotated key has
  `revoked_at` = the end of its rotation window (24 hours by default) and
  keeps working until then; a cached valid result carries that time
  (`revoke_at`) and is refused from that instant, so the cache never
  extends a window. A key revoked "now" is refused at once (from the cache
  after its TTL, as above).
- **Negative cache (r7):** a key hash that matches no row is remembered as
  unknown for 30 s (`DefaultAPIKeyNegativeCacheTTL`, never longer than the
  main TTL), so a client retrying a bad key does not cost a PostgreSQL
  lookup per request. A key created after a failed attempt with the same
  value would be refused for up to 30 s; keys are 32 random bytes, so that
  is theoretical.
- **Active-tenant check (r7):** `RequireActiveTenant(inner, pool)` wraps any
  authenticator and refuses (401) a principal whose tenant is missing or
  `suspended`. The status is cached in process for 30 s
  (`DefaultTenantStatusCacheTTL`); a lookup error fails closed and is not
  cached. Every API service wires it (all six since r8). So a suspended
  tenant is refused within 30 s on every instance, even while its API key
  is still in the 5-minute key cache; independently, `0021` stops
  `lookup_api_key_by_hash` from returning keys of suspended tenants.
- **`Principal.Role` is always empty** for API-key authentication —
  scopes (`api_keys.scopes`, e.g. `ingest` for ingestion, `query:read` for
  the query service) are a separate,
  narrower mechanism from RBAC roles. RBAC's role matrix
  (`packages/rbac-policy/policy.yaml`) governs the human/management
  plane; API-key scopes govern the machine/data plane. Nothing in this
  package turns a scope into a role.
- **Uniform failure:** missing header, unknown key, and revoked key all
  return the exact same `ErrAuthenticationFailed` — EDD requirement not
  to "expose whether a supplied key exists through different error
  messages."

## Task 10 — OIDC authentication

`OIDCAuthenticator` implements the flow: `Authorization: Bearer <JWT>`
header → `github.com/coreos/go-oidc/v3` signature/issuer/audience/
expiry verification against the provider's JWKS (obtained via OIDC
discovery) → claim extraction from the now-verified token → `Principal`
construction.

### Configuration

```go
auth, err := authmiddleware.NewOIDCAuthenticator(ctx, authmiddleware.OIDCConfig{
    IssuerURL:   "https://your-idp.example.com/",
    ClientID:    "your-registered-client-id",
    TenantClaim: "tenant_id", // explicit — no default is assumed
    RoleClaim:   "role",
    ScopeClaim:  "scope",
})
```

All five fields are required; there is no default claim name for
`TenantClaim`/`RoleClaim`/`ScopeClaim` and no hard-coded provider (no
Google/Microsoft/Okta/Auth0/Keycloak-specific logic anywhere) — the EDD
does not name a specific claim or vendor, so none is assumed.
`NewOIDCAuthenticator` performs discovery **once, at construction
time** (fetching `<IssuerURL>/.well-known/openid-configuration` and,
from that, the provider's JWKS) — not on every request.

### JWT validation

Handled entirely by `go-oidc`'s `IDTokenVerifier.Verify` — this package
implements no JWT cryptography itself:

- signature, verified against the provider's JWKS (including rejecting
  an unresolvable/unknown key ID, and rejecting unsigned `alg: none`
  tokens);
- issuer, matched against the discovered provider;
- audience, matched against the configured `ClientID`;
- standard time validity — `exp` (expiration) and `nbf` (not-before),
  where the token includes one.

Claims are read **only after** `Verify` succeeds — nothing is trusted
from an unverified token.

### Tenant mapping — claim-based (Design A)

The configured `TenantClaim`'s value becomes `Principal.TenantID`
directly. **If the claim is missing or empty, authentication fails
outright** — there is no fallback tenant, and no other source (query
parameter, header, request body, URL path segment) is ever consulted
for tenant identity, by design (verified by dedicated tenant-spoofing
tests covering all four of those vectors).

This is an explicit design decision, not the only one the EDD would
support: EDD §28 names the mechanism generically as *"API key/JWT
claim,"* and the existing `users.sso_subject` column (Task 5; globally
unique until r7, unique per tenant since migration `0021`) could alternatively support a database-lookup design instead of
a claim-based one. Claim-based mapping was chosen for Task 10; a
database-lookup alternative was considered and explicitly not used.

### Role mapping — fail-closed authentication boundary

The configured `RoleClaim`'s value must match **exactly** one of the 5
EDD §23 roles (`owner`, `admin`, `ml_engineer`, `viewer`,
`billing_admin`) — no case-insensitive or partial matching. **A
missing, empty, or unrecognized role claim fails authentication
entirely** (this package never constructs a Principal with
`Role == ""` for OIDC — that is stricter than the API-key path, which
never carries a role at all and is unaffected). This is a deliberately
stricter rule than "fail open to no access": an invalid role can never
even reach a `Principal`, let alone an elevated one.

`packages/rbac-policy/policy.yaml` is not modified by this package and
defines no new roles — `Principal.Role` is designed to be used directly
as that file's role key, nothing more.

### Scope mapping

`ScopeClaim`'s value populates `Principal.Scopes`, supporting both a
single space-delimited string (the common OAuth2/OIDC convention, e.g.
`"ingest:read ingest:write"`) and a JSON array of strings, since the EDD
does not fix which encoding a given provider will use. Scopes never
influence `Role`, and `Role` never influences scopes — they remain two
independent fields.

### `AuthMethod`

Always exactly `"oidc"` for a successfully authenticated OIDC
`Principal` (never `"oauth"`, `"jwt"`, or `"OIDC"`).

## Relationship to Task 7 (RBAC) and Task 5 (PostgreSQL RLS)

Authentication (this package), authorization (`packages/rbac-policy`),
and tenant isolation (`packages/db-schema`'s Row-Level Security) are
three separate layers — EDD §28 calls this "defense in depth" — and
this package does not implement or duplicate the other two:

- **RBAC (Task 7):** `Principal.Role` is designed to be used directly as
  the role key into `packages/rbac-policy/policy.yaml`'s grant matrix.
  This package does not evaluate that policy itself.
- **RLS (Task 5):** `Principal.TenantID` is designed to be the value a
  future service passes into `SET LOCAL app.tenant_id = '<TenantID>'`
  per transaction, exactly as documented in
  `packages/db-schema/README.md`'s security model. This package does
  not issue that `SET LOCAL` itself.

A real request needs all three layers correctly wired together to be
safe; this package is responsible for exactly one of them (producing a
trusted `Principal`).

## Tenant assertions (Task 25, ADR-0015)

`tenant_assertion.go` holds the one assertion format the gateway signs and
the database verifies (`v1.<kid>.<payload>.<mac>`, HMAC-SHA256, with a
shared test vector), and the services' side:

- `Middleware` puts the gateway's `X-Fddp-Tenant-Assertion` header into the
  request context before authenticating.
- `BeginTx(ctx, pool, tenantID, opts)` opens a tenant transaction: with an
  assertion for the pool's login it calls `fddp_auth.begin_tenant` first
  (and only then makes a read-only transaction read-only); an assertion for
  another tenant, or a header without one for this login, is refused;
  without the header it is `pool.BeginTx` as before. The active-tenant check
  uses it too.
- `EnableTestAssertionMinting` is for tests only: it mints an assertion for
  every transaction of a request that carried none, with a test key. A
  service never holds the key (ADR-0005).

## What's deferred

- **`apps/api-gateway`** — since **Task 23** (ADR-0013) the gateway's auth
  service uses this package unchanged (`APIKeyAuthenticator`,
  `OIDCAuthenticator`, `RequireActiveTenant`) in front of the services, which
  keep using it themselves. Since **Task 24** (ADR-0014) the gateway's browser
  login checks every session access token with the same `OIDCAuthenticator`.
- **API-key issuance/rotation/management endpoints** (`POST
  /v1/api-keys`, etc.) — this package validates already-issued keys; it
  does not implement the management API. `GenerateKey()`/`HashKey()`
  are reusable utilities for a future issuance endpoint, not endpoints
  themselves.
- **OIDC authorization-code flow** — authorization URL generation,
  login UI, callback handling, state/nonce/CSRF, token exchange,
  access-token handling. This package validates already-issued ID
  tokens; it does not initiate a login flow or exchange codes for
  tokens (the API Gateway does, Task 24, ADR-0014). EDD §33 (Phase 0) explicitly scopes this task to "**basic**
  OIDC," consistent with a validation-only foundation.
- **Refresh tokens / refresh-token rotation / session persistence** —
  not handled anywhere in this package; JWTs are validated statelessly
  per request.
- **Passwords and login endpoints** — neither exists anywhere in this
  architecture; EDD §22 delegates human identity entirely to an
  external IdP.
- **Any database schema change by Task 10.** Task 10 changed no schema;
  Task 9's only migration is `0015` (its `SECURITY DEFINER` lookup
  function). Later tasks added migrations up to `0023` — see
  [`packages/db-schema/README.md`](../db-schema/README.md).
- **Any new wire/API contract.** `Principal` is an internal Go type, not
  a wire format — no public REST/Kafka contract for authentication
  exists in EDD §24, so nothing was added to `packages/schema-contracts`.

## Dependencies

- `github.com/jackc/pgx/v5` — Task 9's PostgreSQL client.
- `github.com/redis/go-redis/v9` — Task 9's Redis cache client.
- `github.com/coreos/go-oidc/v3` — Task 10's OIDC discovery + JWT
  verification (a mature, widely-used library — used by Kubernetes and
  many production systems — so this package implements no JWT
  cryptography itself). Its own transitive dependencies include
  `github.com/go-jose/go-jose/v4` (JWS/JWT primitives) and
  `golang.org/x/oauth2`.
- Several `replace` directives in `go.mod` route a handful of
  transitive dependencies through their canonical GitHub mirrors
  instead of their original hosts (`gopkg.in`, `golang.org`,
  `google.golang.org`) — a workaround for building this package in a
  network-restricted sandbox, documented inline in `go.mod`. A normal
  internet-connected environment likely does not need them.

## Testing

```bash
cd packages/auth-middleware
gofmt -l .        # should print nothing (already formatted)
go vet ./...
go build ./...
go test ./... -v
```

The API-key tests (`apikey_*_test.go`) require a real local PostgreSQL
and Redis (see `tools/local-dev-stack`) — they connect to real running
instances, not mocks, for the security-critical paths (constant-time
comparison, RLS/`SECURITY DEFINER` behavior, cache TTL). The OIDC tests
(`oidc_authenticator_test.go`) use a fully local, deterministic fake
OIDC provider (`oidc_test_provider_test.go` — a real HTTP server serving
real discovery/JWKS metadata backed by a locally generated RSA key) and
require no external IdP or network access beyond `localhost`.

Covered, across all three tasks: successful/failed authentication for
both credential types; 401 on failure via the shared `Middleware`;
failure never reaches the downstream handler; full `Principal`
field-by-field propagation; tenant-spoofing rejection (query parameter,
header, request body, and URL path, for OIDC); fail-closed role handling
(missing/unrecognized/case-mismatched roles); scope extraction (both
encodings, for OIDC); Redis cache hit/miss and the documented bounded
staleness window after revocation (API keys); the `SECURITY DEFINER`
function's abuse-resistance (SQL-injection-shaped input, unrelated
tables remaining RLS-protected, unauthorized-role denial); and a
cross-check that both `Principal.Role`'s valid-value set and the OIDC
role list stay consistent with the live `users.role` `CHECK` constraint
in `packages/db-schema/migrations/0003_create_users.sql` (read from that
file directly, not hand-copied, so it breaks loudly if the two ever
drift apart).

**Planned language:** Go (unchanged from the original scaffold).
