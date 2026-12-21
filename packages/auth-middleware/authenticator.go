package authmiddleware

import "net/http"

// Authenticator verifies a credential carried by an incoming HTTP
// request and, on success, returns the resulting Principal. It returns
// a non-nil error if and only if authentication fails (missing,
// malformed, or invalid credential) — Middleware (see middleware.go)
// treats any non-nil error as a hard authentication failure.
//
// This interface exists so that Middleware — and any future service
// using this package — can be written once against Authenticator,
// independent of which credential type is actually being verified.
// EDD §22 explicitly separates two authentication surfaces that "must
// not be conflated": human sessions (OIDC/JWT) and machine traffic
// (API keys). Task 8 defines this interface as the seam between them;
// it intentionally has exactly one method and asks nothing about how a
// credential is extracted, parsed, or verified, so that:
//
//   - Task 9 can provide an Authenticator that looks up an API key's
//     hash (packages/db-schema's api_keys table) and validates it.
//   - Task 10 can provide an Authenticator that validates a JWT against
//     an external OIDC provider.
//
// Task 8 does NOT provide either implementation, and does not assume
// anything about token formats, claim shapes, credential encodings, or
// provider-specific behavior beyond what this single method signature
// requires.
type Authenticator interface {
	// Authenticate inspects r (typically its headers — e.g. an
	// Authorization header or an API-key header, though this interface
	// does not mandate which) and returns the authenticated Principal,
	// or a non-nil error if the request could not be authenticated.
	Authenticate(r *http.Request) (*Principal, error)
}
