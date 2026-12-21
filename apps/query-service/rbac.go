package main

import authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"

// modelVersionResource is the existing packages/rbac-policy resource
// ("Model / Model Version", EDD §23). Drift metrics are produced by a
// model version (EDD §16), so reading them is a read of this resource
// (ADR-0004). policy.yaml is not modified:
//
//	owner, admin, ml_engineer, viewer → read
//	billing_admin                     → denied
const modelVersionResource = "model/model_version"

const actionRead = "read"

// queryReadScope is the API-key scope introduced by Task 17 (ADR-0004):
// the canonical machine-credential scope for reading query-service
// metrics. API-key principals carry no RBAC role (Task 9), so this scope
// is their only authorization. OIDC scopes grant nothing here.
const queryReadScope = "query:read"

// AuthMethod values set by the frozen authenticators.
const (
	authMethodOIDC   = "oidc"
	authMethodAPIKey = "api_key"
)

// authorizer is satisfied by *rbacpolicy.Policy (and fakes in tests).
type authorizer interface {
	Authorize(role, resource, action string) bool
}

// mayQuery is the single authorization rule of both routes. Unknown
// authentication methods are denied (fail closed).
func mayQuery(rbac authorizer, p *authmiddleware.Principal) bool {
	switch p.AuthMethod {
	case authMethodOIDC:
		return rbac.Authorize(p.Role, modelVersionResource, actionRead)
	case authMethodAPIKey:
		for _, s := range p.Scopes {
			if s == queryReadScope {
				return true
			}
		}
	}
	return false
}
