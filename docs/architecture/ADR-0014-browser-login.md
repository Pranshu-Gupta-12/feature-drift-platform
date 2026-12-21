# ADR-0014: Browser login — server-side sessions at the API Gateway

**Status:** Accepted (owner, 2026-12-14), after run #24 (all Task 24 checks
PASS). **Task 24 is complete** (owner, 2026-12-14). The owner decided the
scope on 2026-12-13 (decisions L1–L6, `FDDP_Next\GP3_BROWSER_LOGIN_SCOPE.md`)
and accepted the session defaults and the deployment needs below (T24-15).
**Date:** 2026-12-13 (accepted 2026-12-14)
**Scope:** `apps/api-gateway` (sign-in endpoints, session store, the
check's session path, `envoy/envoy.yaml`), `apps/web-dashboard` (sign-in in
the production build). No database migration.
**Related:** EDD §13.2, §22, §28; ADR-0004 (query service authentication,
dashboard); ADR-0013 (API Gateway); ADR-0005 (tenant identity: candidate A,
G-P4, later).

## Context

EDD §22 asks for OIDC/OAuth2 sign-in for people, through an identity broker
so each enterprise tenant can use its own SSO and MFA, with short-lived
tokens and refresh-token rotation. The API Gateway (ADR-0013) checks bearer
tokens and API keys but had no sign-in, and the dashboard's production build
made no API calls. The EDD does not say where the tokens live.

## Decision

**L1 — server-side session.** The tokens stay at the gateway, in Redis,
sealed with AES-256-GCM. The browser holds only an opaque, random session ID
in an `HttpOnly` cookie that scripts cannot read, so a script injected into
the page cannot take a token.

**L2 — in the gateway's auth service.** The same Go program serves
`/auth/*` (Envoy routes those paths to it), creates sessions, and turns a
session into a bearer token on every API request. One program holds the
session key; there is no new deployment unit and no new database login.

**L3 — Keycloak in CI.** The end-to-end suite signs in through a real
Keycloak, pinned by digest and started by the harness like Envoy, with a realm
set up per run: a confidential client with PKCE S256 required,
refresh-token rotation, an API audience, and tenant and role claims from
user attributes that only administrators can set. The harness's own OIDC stub
stays for the Task 23 suites.

**L4 — cookies, CSRF and timeouts** (all configurable):

- Session cookie `__Host-fddp_session`: a random 256-bit ID, `HttpOnly`,
  `Secure`, `SameSite=Lax`, `Path=/`, no `Domain`; Redis is keyed by its
  SHA-256, so Redis's data holds no usable cookie value.
- Sign-in cookie `__Host-fddp_login`: `state`, `nonce` and the PKCE verifier,
  sealed, for 10 minutes; cleared at the callback.
- CSRF: an unsafe method (POST, PUT, PATCH, DELETE) carrying the session
  cookie must come from the public origin (`Origin`; without it,
  `Sec-Fetch-Site: same-origin`), else 403. API-key and bearer callers are
  unaffected.
- Timeouts: 30 minutes idle, 12 hours absolute. The access token is
  refreshed when less than 60 s is left, by one request per session at a
  time (a Redis lock): with rotation, a second refresh with the old refresh
  token would make the provider end the session.
- Token key: `SESSION_KEYS` (key IDs; the first one seals, all open), like
  the notification keyring.

**L5 — same origin.** Envoy serves `/v1/*` (the services), `/auth/*` (the auth
service) and every other path from the dashboard's static files, with
security headers added by Envoy: a `Content-Security-Policy` that allows
only this origin's scripts, styles and connections and no framing,
`X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY` and
`Referrer-Policy: no-referrer`. The dashboard's production build signs in
(a link to `/auth/login`), shows the user, tenant and role, signs out, and
calls `/v1` with the cookie. Its styles moved from an inline `<style>` to a
stylesheet file, which the policy requires.

**L6 — naming and evidence.** Task 24, this ADR, package revision r24, the
Task 24 checklist; unit tests against an in-process fake provider, and the
`login-e2e` CI step against real Keycloak, Envoy and the services.

### The flow

| Endpoint | What happens |
|---|---|
| `GET /auth/login` | New `state`, `nonce` and PKCE verifier in the sealed sign-in cookie; 302 to the provider (authorization code, S256) |
| `GET /auth/callback` | Check the sign-in cookie and `state`; exchange the code with the verifier; verify the ID token (issuer, audience = the dashboard client, `nonce`) and the access token with the gateway's own bearer checks (API audience, tenant and role claims, active tenant); same subject in both; delete any session cookie the browser still had; create the session; set the cookie; 303 to `/` |
| `GET /auth/session` | Subject, tenant, role and the absolute expiry, or 401; never a token |
| `POST /auth/logout` | Same origin only; delete the session; revoke the refresh token (RFC 7009); clear the cookie; return the provider's end-session URL (`id_token_hint`, `post_logout_redirect_uri`) |

### The session on an API request

The auth service's check gains a third credential kind, the session cookie,
with the rule of ADR-0004 and ADR-0013: exactly one kind per request. For a
session it loads the session (idle and absolute limits), refreshes the
access token when needed, and runs the same checks as for a bearer token.
On 200 it returns `Authorization: Bearer <access token>` (Envoy copies it to
the upstream request, `allowed_upstream_headers`) and
`x-envoy-auth-headers-to-remove: cookie`. A service therefore sees exactly
what a bearer-token caller sends and keeps its own check (G3). `/auth/*` and
the dashboard's files (GET and HEAD outside `/v1`; other methods 405) need no
credential; G4 still holds for `/v1`.

### Logs

No token, code, `state`, session ID or cookie value is logged. Envoy's access
log records the path without its query string (`%PATH(NQ)%`), so the
callback's code and `state` never reach it.

## Consequences

- People sign in to the dashboard through the identity broker; the services
  are unchanged.
- Redis now holds sessions. Losing Redis signs everyone out (sessions are
  not persisted elsewhere) while API keys and bearer tokens keep working.
- One refresh per session at a time adds a short wait for parallel requests
  in the refresh window; the window is the last 60 s of a token.
- **Not done here:** signed tenant assertions (G-P4, ADR-0005 candidate A),
  API-key management (G-P5), per-tenant SSO and MFA policy (the broker's
  configuration), Envoy's connection limits (Deployment, N-4), TLS
  termination (Deployment: the `__Host-` cookies need HTTPS in a browser).

### What a deployment needs

- The OIDC provider (the broker): a confidential client for the gateway with
  PKCE S256 required, the redirect URI `<origin>/auth/callback`, the
  post-sign-out URI `<origin>/`, refresh-token rotation, tenant and role
  claims that **only administrators can set**, and an access-token audience
  that every service and the gateway accept (one API audience, the services'
  and the gateway's `OIDC_CLIENT_ID`).
- The gateway: `LOGIN_CLIENT_ID`, `LOGIN_CLIENT_SECRET`, `PUBLIC_ORIGIN`,
  `SESSION_KEYS` (secrets out of band), and the session timeouts.
- A static file server for the dashboard build behind the `web-dashboard`
  cluster, and HTTPS in front of Envoy.

## Alternatives considered

- **Tokens in the browser** (PKCE in JavaScript, tokens in memory): simpler
  for the gateway, but every token, refresh included, is exposed to any
  script on the page, and a reload loses the session unless the tokens are
  stored where scripts can read them.
- **A separate session service:** cleaner separation, but the session key and
  format would live in two programs, and one more deployment unit.
- **Extending the harness's OIDC stub instead of Keycloak:** fast, but we
  would write both sides of the protocol, so a shared misunderstanding of
  PKCE or rotation would go unnoticed.
- **Dex:** lighter, but cannot put custom tenant and role claims in tokens.

## Verification

Task 24 checklist (`Task_24_Browser_login.md`, T24-01…T24-16): the session
store, the sign-in flow and its refusals against a fake provider, the CSRF
and credential rules, refresh under concurrency, sign-out, the configuration,
Envoy's routes and headers, the dashboard's sign-in states, and the real run
through Keycloak (sign-in through its form, data through Envoy, refusals,
refresh rotation, sign-out, idle expiry, and no secret or JWT in any log).

**Run #24** (2026-12-14, r24): T24-02…T24-14 PASS, 331 rows with 0 FAIL and
0 NOT RUN, every earlier task's rows unchanged. The login suite against
Keycloak 26.8.2: 7 PASS, 0 FAIL, 0 SKIP; 30 secret values and every JWT
checked absent from the logs. CI shortened the timeouts to see them act
(idle 20 s, refresh margin 50 s, access tokens 60 s); the defaults are
covered by unit tests. CI runs over plain HTTP with a Go client, not a
browser: the `__Host-` cookies need HTTPS in a browser (Deployment).
