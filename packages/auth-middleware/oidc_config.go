package authmiddleware

import (
	"context"
	"fmt"

	"github.com/coreos/go-oidc/v3/oidc"
)

// The 5 roles EDD §23 defines, matching packages/db-schema's
// users.role CHECK constraint (packages/db-schema/migrations/
// 0003_create_users.sql) and packages/rbac-policy/policy.yaml's role
// keys exactly. Unlike the API-key path (Task 9), which trusts
// whatever role value the database already constrains via that CHECK
// constraint, an OIDC role claim comes from an external, unconstrained
// JWT — so THIS package must validate it against the fixed set itself
// (see mapRoleClaim in oidc_authenticator.go). This list is
// cross-checked against the live database constraint by
// oidc_authenticator_test.go's TestOIDCRoles_CompatibleWithRBAC, the
// same pattern middleware_test.go already uses.
var validOIDCRoles = map[string]bool{
	"owner":         true,
	"admin":         true,
	"ml_engineer":   true,
	"viewer":        true,
	"billing_admin": true,
}

// OIDCConfig configures an OIDCAuthenticator. The EDD (§22) requires
// OIDC discovery against an external issuer but does not specify a
// concrete provider, client ID, or the exact claim names a tenant/role/
// scope would be carried under (no such claim is named anywhere in the
// EDD). Rather than inventing a hard-coded default drawn from a
// specific vendor's convention (e.g. an Auth0-style namespaced custom
// claim), every claim name is an explicit, required configuration
// value — there is no silent fallback to an arbitrary field.
type OIDCConfig struct {
	// IssuerURL is the OIDC provider's issuer identifier, e.g.
	// "https://tenant.example-idp.com/". Used for OIDC discovery
	// (fetching "<IssuerURL>/.well-known/openid-configuration") to
	// obtain the provider's JWKS URI and other metadata — no
	// provider-specific URL is ever hard-coded in this package.
	IssuerURL string

	// ClientID is this deployment's registered OIDC client identifier.
	// Used as the expected audience when validating a token's `aud`
	// claim (EDD requirement: audience must be validated).
	ClientID string

	// TenantClaim is the JWT claim name whose value becomes
	// Principal.TenantID. Required — EDD §28 requires tenant_id to
	// come exclusively from the authenticated principal, and since the
	// EDD does not name a specific claim, the deployer must say which
	// verified claim carries it. There is no default; a Principal is
	// never constructed with a client-controlled fallback for this
	// field.
	TenantClaim string

	// RoleClaim is the JWT claim name whose value is mapped to
	// Principal.Role. Required. The claim is fail-closed: it must be
	// present and must match EXACTLY one of the 5 EDD §23 roles
	// (owner, admin, ml_engineer, viewer, billing_admin). A missing
	// claim, an empty value, or any unrecognized/invalid value causes
	// AUTHENTICATION TO FAIL — see mapRoleClaim's doc comment in
	// oidc_authenticator.go — rather than producing a Principal with
	// an empty Role.
	RoleClaim string

	// ScopeClaim is the JWT claim name read into Principal.Scopes.
	// Required. Supports the OIDC/OAuth2 convention of a single
	// space-delimited string (e.g. "ingest:read ingest:write") as well
	// as a JSON array of strings, since the EDD does not fix which of
	// these an issuer will use.
	ScopeClaim string
}

func (c OIDCConfig) validate() error {
	if c.IssuerURL == "" {
		return fmt.Errorf("authmiddleware: OIDCConfig.IssuerURL is required")
	}
	if c.ClientID == "" {
		return fmt.Errorf("authmiddleware: OIDCConfig.ClientID is required")
	}
	if c.TenantClaim == "" {
		return fmt.Errorf("authmiddleware: OIDCConfig.TenantClaim is required (no default is assumed — see OIDCConfig's doc comment)")
	}
	if c.RoleClaim == "" {
		return fmt.Errorf("authmiddleware: OIDCConfig.RoleClaim is required (no default is assumed — see OIDCConfig's doc comment)")
	}
	if c.ScopeClaim == "" {
		return fmt.Errorf("authmiddleware: OIDCConfig.ScopeClaim is required (no default is assumed — see OIDCConfig's doc comment)")
	}
	return nil
}

// OIDCAuthenticator is the concrete Authenticator (see
// authenticator.go) for human/session credentials (EDD §22): bearer
// JWTs issued by an external OIDC provider, discovered and verified via
// github.com/coreos/go-oidc/v3 — this package implements no JWT
// cryptography itself (per the approved scope's requirement to use an
// established library rather than hand-rolled protocol code).
type OIDCAuthenticator struct {
	cfg      OIDCConfig
	verifier *oidc.IDTokenVerifier
}

// NewOIDCAuthenticator performs OIDC discovery against cfg.IssuerURL
// (fetching its ".well-known/openid-configuration" and, from that, its
// JWKS) and returns a ready-to-use OIDCAuthenticator. Discovery happens
// once, here, at construction time — not per-request; the returned
// verifier caches and refreshes JWKS keys internally as go-oidc's
// KeySet implementation already does.
func NewOIDCAuthenticator(ctx context.Context, cfg OIDCConfig) (*OIDCAuthenticator, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}

	provider, err := oidc.NewProvider(ctx, cfg.IssuerURL)
	if err != nil {
		return nil, fmt.Errorf("authmiddleware: OIDC discovery against %q failed: %w", cfg.IssuerURL, err)
	}

	verifier := provider.Verifier(&oidc.Config{ClientID: cfg.ClientID})

	return &OIDCAuthenticator{cfg: cfg, verifier: verifier}, nil
}
