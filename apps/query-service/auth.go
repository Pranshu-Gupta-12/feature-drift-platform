package main

import (
	"errors"
	"net/http"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// Credential headers. Go canonicalizes header names, so "x-api-key" and
// "X-Api-Key" are the same key in http.Header.
const (
	headerAPIKey        = "X-Api-Key"
	headerAuthorization = "Authorization"
)

var errAmbiguousCredentials = errors.New("query-service: ambiguous or missing credentials")

// compositeAuthenticator selects exactly one of the two frozen
// authenticators (packages/auth-middleware, Tasks 9 and 10) by which
// credential header is present (ADR-0004):
//
//   - only X-Api-Key        → APIKeyAuthenticator (machine clients)
//   - only Authorization    → OIDCAuthenticator   (humans)
//   - both, or neither      → authentication failure (401)
//   - either header repeated → authentication failure (401)
//
// A header counts as present when its name appears in the request, even
// with an empty value, so the server never has to choose between two
// credentials. The frozen authenticators are used unchanged.
type compositeAuthenticator struct {
	apiKey authmiddleware.Authenticator
	oidc   authmiddleware.Authenticator
}

func (c *compositeAuthenticator) Authenticate(r *http.Request) (*authmiddleware.Principal, error) {
	keyVals, hasKey := r.Header[headerAPIKey]
	authVals, hasAuth := r.Header[headerAuthorization]
	switch {
	case hasKey && hasAuth:
		return nil, errAmbiguousCredentials
	case len(keyVals) > 1 || len(authVals) > 1:
		return nil, errAmbiguousCredentials
	case hasKey:
		return c.apiKey.Authenticate(r)
	case hasAuth:
		return c.oidc.Authenticate(r)
	}
	return nil, errAmbiguousCredentials
}
