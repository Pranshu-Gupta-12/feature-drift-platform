package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

// Task 39E (ADR-0033): who may call which operation of this service.
//
//	POST /v1/predictions, POST /v1/ground-truth → an API key with scope ingest, only
//	the three batch-upload operations           → the same key, or a signed-in person
//	                                              who may create model versions
//
// The person's rule is the existing packages/rbac-policy grant "create" on
// "model/model_version" (owner, admin, ml_engineer); policy.yaml is not
// changed. A person's token may carry a scope claim too: it grants nothing.
const (
	headerAPIKey        = "X-Api-Key"
	headerAuthorization = "Authorization"

	authMethodAPIKey = "api_key"
	authMethodOIDC   = "oidc"

	modelVersionResource = "model/model_version"
	actionCreate         = "create"
)

var errAmbiguousCredentials = errors.New("ingestion-service: ambiguous or missing credentials")

// compositeAuthenticator selects the authenticator by the one credential
// header present, as the query service does (ADR-0004): both, neither or a
// repeated header is an authentication failure.
type compositeAuthenticator struct {
	apiKey authmiddleware.Authenticator
	oidc   authmiddleware.Authenticator
}

func (c *compositeAuthenticator) Authenticate(r *http.Request) (*authmiddleware.Principal, error) {
	keyVals, hasKey := r.Header[headerAPIKey]
	authVals, hasAuth := r.Header[headerAuthorization]
	switch {
	case hasKey && hasAuth, len(keyVals) > 1, len(authVals) > 1:
		return nil, errAmbiguousCredentials
	case hasKey:
		return c.apiKey.Authenticate(r)
	case hasAuth:
		return c.oidc.Authenticate(r)
	}
	return nil, errAmbiguousCredentials
}

// withPeople adds signed-in people to the API keys when OIDC_ISSUER_URL is
// set, whether batch upload is switched on or not: a person who may upload is
// then told that it is off (503), not that they are signed out (401).
func withPeople(ctx context.Context, keys authmiddleware.Authenticator) (authmiddleware.Authenticator, authorizer, error) {
	issuer := os.Getenv("OIDC_ISSUER_URL")
	if issuer == "" {
		return keys, nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	oidc, err := authmiddleware.NewOIDCAuthenticator(ctx, authmiddleware.OIDCConfig{
		IssuerURL:   issuer,
		ClientID:    os.Getenv("OIDC_CLIENT_ID"),
		TenantClaim: getEnvDefault("OIDC_TENANT_CLAIM", "tenant_id"),
		RoleClaim:   getEnvDefault("OIDC_ROLE_CLAIM", "role"),
		ScopeClaim:  getEnvDefault("OIDC_SCOPE_CLAIM", "scope"),
	})
	if err != nil {
		return nil, nil, fmt.Errorf("construct OIDC authenticator: %w", err)
	}
	policy, err := rbacpolicy.Load()
	if err != nil {
		return nil, nil, fmt.Errorf("load RBAC policy: %w", err)
	}
	log.Printf("ingestion-service: signed-in people are recognised (batch upload only)")
	return &compositeAuthenticator{apiKey: keys, oidc: oidc}, policy, nil
}

// authorizer is satisfied by *rbacpolicy.Policy (and fakes in tests).
type authorizer interface {
	Authorize(role, resource, action string) bool
}

// refuseIngest is the rule for predictions and labels: 0, or the status and
// message to refuse with, the same as the gateway's (a person's token is the wrong kind of
// credential here: 401; a key without the scope: 403).
func refuseIngest(p *authmiddleware.Principal) (int, string) {
	switch {
	case p.AuthMethod != authMethodAPIKey:
		return http.StatusUnauthorized, "unauthorized"
	case !hasScope(p.Scopes, ingestScope):
		return http.StatusForbidden, "forbidden"
	}
	return 0, ""
}

// mayUpload is the rule for batch upload. Unknown authentication methods
// are denied, and so is every person while rbac is nil.
func mayUpload(rbac authorizer, p *authmiddleware.Principal) bool {
	if p.AuthMethod == authMethodOIDC {
		return rbac != nil && rbac.Authorize(p.Role, modelVersionResource, actionCreate)
	}
	code, _ := refuseIngest(p)
	return code == 0
}
