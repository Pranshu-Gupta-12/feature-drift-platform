# packages/notification-delivery

**Status:** Task 20 — implemented and externally verified (ADR-0009,
Accepted 2026-12-10; NS-86 PASS). Not deployed.
Task 21 (ADR-0011, Accepted 2026-12-12) adds `slack.go`, `pagerduty.go`
and the provider egress section of `egress.go`: ported onto the verified
Task 20 code in r13; complete (owner, 2026-12-12; Tier L and Tier R PASS,
run #14); not provider-verified.

Shared delivery code for `apps/notification-service` and
`workers/notification-dispatch-worker` (ADR-0009 OD-16; an EDD §25
deviation with the `packages/audit` precedent). It is a pure library: no
`main`, no database or Kafka access, no dependency on any `apps/*` or
`workers/*`. Standard library only.

## Contents

| File | Purpose |
|---|---|
| `egress.go` | Webhook URL rules, connect-time IP check (`net.Dialer.Control`), the only egress HTTP client |
| `webhook.go` | Signed webhook client, `X-FDDP-Signature` signing and verification, result classification |
| `smtp.go` | SMTP configuration, message builder (CR/LF-safe headers, deterministic `Message-ID`), mailer |
| `secrets.go` | Keyring, AES-256-GCM secret sealing with AAD, signing-secret and verification-code generation, keyed code hash |
| `retry.go` | Retry delay (8 attempts, full jitter, 1 h cap) and `Retry-After` parsing |
| `ids.go` | UUID checks, `notification_id` and dispatch event ids (UUIDv5), Kafka record key |
| `smtptest/` | Minimal SMTP responder for **local tests only** (not real SMTP evidence) |

## Egress protection (approved scope §8.3)

- `https` only; port in `NOTIFICATION_WEBHOOK_ALLOWED_PORTS` (operator
  setting, default `443`, never tenant-configurable); no userinfo, no
  fragment, at most 2,048 characters; the host is a DNS name or a public IP
  literal.
- **Connect-time check:** every connection's actual address is checked in
  `net.Dialer.Control`, so DNS rebinding cannot reach a blocked address.
  Blocked: `0.0.0.0/8`, `10/8`, `100.64/10`, `127/8`, `169.254/16`,
  `172.16/12`, `192.0.0/24`, `192.0.2/24`, `192.168/16`, `198.18/15`,
  `198.51.100/24`, `203.0.113/24`, `224/4`, `240/4`, `255.255.255.255`,
  `::`, `::1`, `fc00::/7`, `fe80::/10`, `ff00::/8`, `2001:db8::/32`, and
  the IPv4-mapped, NAT64 (`64:ff9b::/96`) and 6to4 (`2002::/16`) forms of
  blocked IPv4 ranges.
- Client: `Transport.Proxy = nil` (proxy variables are ignored), redirects
  never followed (a 3xx is permanent), connect 5 s, TLS 5 s, total 10 s,
  response body read up to 64 KiB and never logged, certificates verified.
- **Test override:** `NOTIFICATION_EGRESS_TEST_OVERRIDE=true` (allows `http`
  and loopback) is accepted only when `FDDP_ENVIRONMENT=test`; otherwise
  `NewEgressPolicy` fails and the component does not start.

## Webhook format (§5.4)

`POST`, `Content-Type: application/json`, `User-Agent: FDDP-Notifications/1`,
`X-FDDP-Notification-Id` (stable across attempts — the receiver's
idempotency key), `X-FDDP-Event-Id` (the alert event id),
`X-FDDP-Delivery-Attempt`, `X-FDDP-Trace-Id`, and
`X-FDDP-Signature: t=<unix seconds>,v1=<hex HMAC-SHA-256(secret, t + "." + raw body)>`.
The HMAC key is the bytes of the whole `whsec_…` string. Receivers should
verify over the exact raw body and allow a 5-minute timestamp tolerance
(`VerifySignature`).

Classification: 2xx delivered; 408, 429, 5xx, timeout and connection
errors transient; other 4xx, 3xx, egress blocked and TLS failures
permanent.

## Email (§5.5)

One recipient (bare address, at most 254 characters, no display name, no
control characters), plain text UTF-8 (quoted-printable), `Auto-Submitted:
auto-generated`, `Message-ID: <{notification_id}@{SMTP_MESSAGE_ID_DOMAIN}>`.
Header values containing control characters are rejected
(`ErrHeaderInjection`); tenant text is never placed in headers. STARTTLS
is used when offered and **required** unless `SMTP_REQUIRE_STARTTLS=false`,
which is honoured only when `FDDP_ENVIRONMENT=test`. SMTP 4xx, connection
errors and timeouts are transient; 5xx is permanent. Results never carry
addresses or server text.

**Email delivery is at-least-once**: the deterministic `Message-ID` helps
receivers deduplicate, but a crash between SMTP acceptance and recording
can still produce a duplicate.

## Secrets (§8.2)

- Keyring: `NOTIFICATION_SECRET_KEYS` (`id:base64(32 bytes)`, comma
  separated) and `NOTIFICATION_SECRET_ACTIVE_KEY_ID`. Missing or malformed
  → `ErrKeyring` (callers fail startup without revealing values). Keys
  come from the runtime environment and are never committed.
- Ciphertext: `0x01 ‖ nonce(12) ‖ AES-256-GCM(secret)`, AAD
  `fddp/notification-channel-secret/v1|<tenant>|<channel>`; a ciphertext
  moved to another channel or tenant does not open. Unknown key id or
  authentication failure → `ErrSecretUnavailable` (fail closed). Non-active
  listed keys still decrypt (rotation).
- Verification codes: 8 base32 characters (40 bits, `crypto/rand`); only
  the keyed hash `0x01 ‖ key_id ‖ 0x00 ‖ HMAC-SHA-256(K_code, tenant ‖ 0x00 ‖ channel ‖ 0x00 ‖ code)`
  with `K_code = SHA-256("fddp/verification-code/v1" ‖ K)` is stored;
  comparison is constant time.

**Interim status:** configured-key encryption is an interim measure until
a KMS or secrets manager exists (EDD §28).

## Retry policy (§9)

`MaxAttempts = 8` (the first send included). After failed attempt *n*:
`random(0, min(1 h, 30 s × 2^(n−1)))`; a usable `Retry-After` (delta
seconds or HTTP date) raises the delay to at most 1 h; negative or
unparseable values are ignored.

## Configuration

The library reads these environment variables itself; the full service
configuration (Kafka, PostgreSQL, keyring, egress ports) is in the READMEs of
`apps/notification-service` and `workers/notification-dispatch-worker`.

| Variable | Default | Rule |
|---|---|---|
| `SMTP_HOST` | — **required** | no spaces, CR/LF or `/` |
| `SMTP_PORT` | `587` | 1–65535 |
| `SMTP_USERNAME` / `SMTP_PASSWORD` | empty | both set or both empty; never logged |
| `SMTP_FROM` | — **required** | one bare address |
| `SMTP_MESSAGE_ID_DOMAIN` | — **required** | a valid host name (`Message-ID: <id@domain>`) |
| `SMTP_REQUIRE_STARTTLS` | `true` | `false` is accepted **only** when `FDDP_ENVIRONMENT=test` |
| `FDDP_ENVIRONMENT` | unset | `test` permits the test-only relaxations: `SMTP_REQUIRE_STARTTLS=false`, and the services' `NOTIFICATION_EGRESS_TEST_OVERRIDE` (allows `http` and loopback); anything else is production behaviour |

Invalid values are reported by variable name only (`ErrSMTPConfig`), never
with the value.

## Guarantees and limits

A summary; the sections above give the detail.

- **Egress:** webhooks go only to `https` URLs on allowed ports (default
  443), never to private, loopback or link-local addresses (checked at
  connect time, so DNS rebinding cannot bypass it); redirects are never
  followed; connect and TLS 5 s each, 10 s total; at most 64 KiB of a
  response is read and never logged; certificates are verified.
- **Webhooks:** every request is signed (`X-FDDP-Signature`), carries a
  stable notification id and event id, and is classified as delivered,
  transient or permanent.
- **Email:** STARTTLS required outside tests; tenant text never reaches a
  header; CR/LF header injection is refused; the `Message-ID` is
  deterministic per notification.
- **Secrets:** AES-256-GCM with additional data bound to tenant and channel;
  configured-key encryption is interim until a KMS exists (EDD §28).
- **Retries:** at most 8 attempts with full-jitter backoff capped at 1 h.
- **Limits:** no database or Kafka access (callers own durability and
  idempotency); duplicate deliveries after a crash are possible and are
  de-duplicated by receivers through the notification id.

## Tests

`go test -race ./...` (unit tests; `smtptest` and `httptest` stand in for
real servers — never evidence for NS-84 or NS-85).

## Slack and PagerDuty clients (Task 21, ADR-0011)

| File | Contents |
|---|---|
| `slack.go` | `ValidateSlackURL` (OD-4: `https://hooks.slack.com/services/<a>/<b>/<c>` only), `SlackDeliveryText`, `SlackEscape`, `SlackClient.Send` |
| `pagerduty.go` | `ValidateRoutingKey` (32 printable ASCII), `ValidatePagerDutyEventsURL` (OD-7 host allowlist), `PagerDutyTriggerBody`, `PagerDutyClient.Send` |
| `egress.go` | `ProviderAddressAllowed`, the provider dial control and `ProviderDialCounts` (test-environment provider lock: loopback only) |

Both clients reuse the Task 20 HTTP settings (no proxy, no redirects,
TLS 1.2+, bounded body reads) and the Task 20 status classification. No
credential is logged or returned in an error. The tests use loopback TLS
contract receivers only; the synthetic credentials live in
`provider_testcreds_test.go`.
