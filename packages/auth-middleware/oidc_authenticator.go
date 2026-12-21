package authmiddleware

import (
	"net/http"
	"strings"
)

// bearerPrefix is matched case-insensitively, per common real-world
// HTTP Authorization header practice (RFC 7235's auth-scheme token is
// case-insensitive), even though most providers emit exactly "Bearer".
const bearerPrefix = "bearer "

// Authenticate implements Authenticator (authenticator.go). It:
//
//  1. reads the Authorization header and requires the Bearer scheme —
//     never any other header, query parameter, body field, or URL
//     parameter (EDD §28: never trust a client-supplied tenant
//     identifier; more generally, never trust identity from anything
//     but the verified credential itself);
//  2. verifies the token's signature (against the provider's JWKS,
//     obtained via discovery at construction time), issuer, audience,
//     and standard time validity (exp/nbf/iat) — entirely via
//     github.com/coreos/go-oidc/v3, not hand-rolled cryptography;
//  3. only AFTER that verification succeeds, reads claims out of the
//     now-trusted token to populate a Principal.
//
// Every failure path returns the exact same ErrAuthenticationFailed
// value already defined by apikey_authenticator.go (Task 9) — reused,
// not duplicated — so that, consistent with the API-key path, no
// caller can distinguish "missing header" from "bad signature" from
// "wrong tenant" by inspecting the returned error.
func (a *OIDCAuthenticator) Authenticate(r *http.Request) (*Principal, error) {
	header := r.Header.Get("Authorization")
	if header == "" {
		return nil, ErrAuthenticationFailed
	}

	if len(header) <= len(bearerPrefix) || !strings.EqualFold(header[:len(bearerPrefix)], bearerPrefix) {
		return nil, ErrAuthenticationFailed
	}
	rawToken := strings.TrimSpace(header[len(bearerPrefix):])
	if rawToken == "" {
		return nil, ErrAuthenticationFailed
	}

	ctx := r.Context()

	// Signature, issuer, audience, and exp/nbf/iat are all checked
	// here, inside go-oidc — this call is the entire cryptographic
	// verification step. Nothing below this line is a security check;
	// it is only reading claims out of a token already proven valid.
	idToken, err := a.verifier.Verify(ctx, rawToken)
	if err != nil {
		return nil, ErrAuthenticationFailed
	}

	subject := idToken.Subject
	if subject == "" {
		return nil, ErrAuthenticationFailed
	}

	var claims map[string]interface{}
	if err := idToken.Claims(&claims); err != nil {
		return nil, ErrAuthenticationFailed
	}

	// Tenant identity is REQUIRED — EDD §28 requires tenant_id to come
	// exclusively from the authenticated principal, and a token that
	// cannot supply one gives this package no safe way to proceed.
	// Failing authentication here (rather than, say, defaulting to an
	// empty tenant) is a hard requirement, not a convenience: an empty
	// TenantID would make every downstream RLS `SET LOCAL
	// app.tenant_id` call meaningless or, worse, ambiguous.
	tenantID, ok := stringClaim(claims, a.cfg.TenantClaim)
	if !ok || tenantID == "" {
		return nil, ErrAuthenticationFailed
	}

	// Role identity is ALSO REQUIRED, and just as strictly: a missing
	// or unrecognized role claim fails authentication outright rather
	// than producing a Principal with an empty Role. See
	// mapRoleClaim's doc comment for why this fail-closed AUTHENTICATION
	// boundary (not merely a no-access Principal) is the approved
	// design for Task 10, in contrast to Task 9's API-key path, which
	// never carries a role at all and is unaffected by this.
	role, ok := mapRoleClaim(claims, a.cfg.RoleClaim)
	if !ok {
		return nil, ErrAuthenticationFailed
	}

	scopes := scopeClaim(claims, a.cfg.ScopeClaim)

	return &Principal{
		TenantID:   tenantID,
		Subject:    subject,
		Role:       role,
		Scopes:     scopes,
		AuthMethod: "oidc",
	}, nil
}

// stringClaim reads a string-valued claim by name. Returns ok=false if
// the claim is absent or not a string.
func stringClaim(claims map[string]interface{}, name string) (string, bool) {
	v, present := claims[name]
	if !present {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

// mapRoleClaim reads the configured role claim and maps it to one of
// the 5 EDD §23 roles. The second return value is false — meaning
// Authenticate must fail authentication entirely, not merely produce a
// no-access Principal — whenever the claim is absent, empty, or does
// not EXACTLY match one of the 5 valid role strings (no
// case-insensitive or partial matching).
//
// This is a deliberate fail-CLOSED AUTHENTICATION boundary: an
// unrecognized role claim can never silently become an elevated role,
// and — per the approved Task 10 design — it can also never silently
// authenticate with no role at all. The only two possible outcomes are
// "one of the 5 exact roles" or authentication failure. (This is a
// stricter rule than Task 9's API-key path, which never carries a role
// at all and is unaffected — see apikey_authenticator.go.)
func mapRoleClaim(claims map[string]interface{}, name string) (string, bool) {
	s, ok := stringClaim(claims, name)
	if !ok || s == "" {
		return "", false
	}
	if validOIDCRoles[s] {
		return s, true
	}
	return "", false
}

// scopeClaim reads the configured scope claim, supporting both common
// encodings since the EDD does not fix one: a single space-delimited
// string (the OAuth2/OIDC convention for a "scope" claim, e.g.
// "ingest:read ingest:write"), or a JSON array of strings. Any other
// shape, or an absent claim, yields nil (no scopes) rather than an
// error — an OIDC principal with no scopes is not itself an
// authentication failure, matching how a role claim is handled above.
func scopeClaim(claims map[string]interface{}, name string) []string {
	v, present := claims[name]
	if !present {
		return nil
	}

	switch val := v.(type) {
	case string:
		if val == "" {
			return nil
		}
		return strings.Fields(val)
	case []interface{}:
		scopes := make([]string, 0, len(val))
		for _, item := range val {
			if s, ok := item.(string); ok && s != "" {
				scopes = append(scopes, s)
			}
		}
		if len(scopes) == 0 {
			return nil
		}
		return scopes
	default:
		return nil
	}
}
