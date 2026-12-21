package main

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// checkPrefix is Envoy's ext_authz path_prefix: Envoy calls
// <auth service>/check<original path> with the original method and the
// allowed headers, and no body (envoy/envoy.yaml).
const checkPrefix = "/check"

// internalHeaderPrefix is the gateway's reserved header namespace. Clients
// may never send such a header (ADR-0013): a request carrying one is
// refused before anything else, so no future gateway-to-service header can
// be forged from outside.
const internalHeaderPrefix = "X-Fddp-"

const (
	headerAPIKey        = "X-Api-Key"
	headerAuthorization = "Authorization"
)

// authorizer is satisfied by *rbacpolicy.Policy (and fakes in tests).
type authorizer interface {
	Authorize(role, resource, action string) bool
}

// checker answers Envoy's authorization calls. Order of checks (ADR-0013,
// ADR-0014):
//
//  1. path safety and reserved headers           → 400
//     /auth/* (the login endpoints, which check for themselves) and the
//     public dashboard (GET/HEAD outside /v1; other methods 405) need no
//     credential; everything below applies to /v1
//  2. authentication (exactly one credential: API key, bearer token or
//     session cookie)                             → 401; first, a session
//     cookie on an unsafe method from another origin → 403 (CSRF)
//  3. route: unknown 404, wrong method 405; a contract-only operation is
//     allowed here (200, no rate-limit token) and Envoy answers it 501 with
//     a direct response: Envoy treats any 5xx from ext_authz as a failure
//     of the auth service (503), so this service never answers 5xx
//  4. the owning service's own rule               → 401 (credential kind
//     the service does not accept) or 403
//  5. rate limit (tenant, API key)                → 429 + Retry-After
//  6. allow                                       → 200, empty body; for a
//     session, the session's access token for Envoy to send upstream
//     (Authorization) and the cookie to drop, so a service sees exactly
//     what a bearer-token caller sends (owner decision G3 unchanged)
type checker struct {
	apiKey  authmiddleware.Authenticator
	oidc    authmiddleware.Authenticator
	rbac    authorizer
	limiter rateLimiter
	// login serves /auth/* and resolves session cookies; nil when browser
	// login is not configured (a session cookie is then not a credential).
	login *loginFlow
	// assertions signs the tenant assertions sent to the services (Task 25,
	// ADR-0015); nil when ASSERTION_KEYS is not set.
	assertions *assertionSigner
	// limiterErrors counts rate-limit checks that failed open (Redis
	// unreachable); reported by /healthz.
	limiterErrors atomic.Int64
}

func (c *checker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path, ok := originalPath(r)
	if !ok || !safePath(path) {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	if hasInternalHeader(r.Header) {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	if strings.HasPrefix(path, "/auth/") {
		w.WriteHeader(http.StatusOK) // the login endpoints check for themselves
		return
	}
	if path != "/v1" && !strings.HasPrefix(path, "/v1/") {
		// The public dashboard (static files; data needs /v1).
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
		} else {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return
	}
	sessID, hasSession := "", false
	if c.login != nil {
		sessID, hasSession = sessionCookie(r)
	}
	if hasSession && unsafeMethod(r.Method) && !sameOrigin(r, c.login.publicOrigin) {
		writeError(w, http.StatusForbidden, "forbidden") // CSRF (owner decision L4)
		return
	}

	p, sessionAccess, err := c.authenticate(r, sessID, hasSession)
	if err != nil || p == nil || p.TenantID == "" {
		writeUnauthorized(w)
		return
	}

	kind, op := matchRoute(r.Method, path)
	switch kind {
	case routeNotFound:
		writeError(w, http.StatusNotFound, "not found")
		return
	case routeMethodNotAllowed:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	case routeNotImplemented:
		// Envoy's direct-response route answers 501 (envoy/envoy.yaml).
		w.WriteHeader(http.StatusOK)
		return
	}

	switch c.decide(op, p) {
	case http.StatusUnauthorized:
		writeUnauthorized(w)
		return
	case http.StatusForbidden:
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}

	apiKeyID := ""
	if p.AuthMethod == authMethodAPIKey {
		apiKeyID = p.Subject
	}
	d, err := c.limiter.Allow(r.Context(), p.TenantID, apiKeyID)
	if err != nil {
		// Fail open (ADR-0013): rate limiting is a fairness control;
		// authentication and authorization above still applied.
		c.limiterErrors.Add(1)
		log.Printf("api-gateway: rate limit unavailable, request allowed (fail open)")
	} else if !d.Allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(d.RetryAfter)))
		writeError(w, http.StatusTooManyRequests, "rate limit exceeded")
		return
	}
	if c.assertions != nil {
		v, err := c.assertions.header(op.Service, p)
		if err != nil {
			log.Printf("api-gateway: tenant assertion could not be signed")
			writeError(w, http.StatusServiceUnavailable, "service unavailable")
			return
		}
		if v != "" {
			// Envoy copies it to the upstream request (allowed_upstream_headers).
			w.Header().Set(authmiddleware.TenantAssertionHeader, v)
		}
	}
	if sessionAccess != "" {
		// Envoy copies Authorization to the upstream request
		// (allowed_upstream_headers) and removes the cookie.
		w.Header().Set(headerAuthorization, "Bearer "+sessionAccess)
		w.Header().Set("X-Envoy-Auth-Headers-To-Remove", "cookie")
	}
	w.WriteHeader(http.StatusOK)
}

// authenticate picks exactly one authenticator by the credential present,
// with the query service's rule (ADR-0004) extended to the session cookie:
// two kinds, none, or a repeated header fails. For a session it also
// returns the session's access token.
func (c *checker) authenticate(r *http.Request, sessID string, hasSession bool) (*authmiddleware.Principal, string, error) {
	keyVals, hasKey := r.Header[headerAPIKey]
	authVals, hasAuth := r.Header[headerAuthorization]
	kinds := 0
	for _, has := range []bool{hasKey, hasAuth, hasSession} {
		if has {
			kinds++
		}
	}
	switch {
	case kinds != 1, len(keyVals) > 1, len(authVals) > 1:
		return nil, "", errAmbiguousCredentials
	case hasKey:
		p, err := c.apiKey.Authenticate(r)
		return p, "", err
	case hasAuth:
		p, err := c.oidc.Authenticate(r)
		return p, "", err
	}
	d, err := c.login.current(c.login.ctx(r), sessID)
	if err != nil {
		return nil, "", err
	}
	p, err := c.login.checkAccess(r.Context(), d.Access)
	if err != nil {
		return nil, "", err
	}
	return p, d.Access, nil
}

var errAmbiguousCredentials = errors.New("api-gateway: exactly one credential required")

// decide applies the owning service's rule: 0 = allowed, else the status
// the service itself would answer.
func (c *checker) decide(op *operation, p *authmiddleware.Principal) int {
	switch p.AuthMethod {
	case authMethodOIDC:
		if op.Accept&acceptOIDC == 0 {
			return http.StatusUnauthorized
		}
		if !c.rbac.Authorize(p.Role, op.Resource, op.Action) {
			return http.StatusForbidden
		}
		return 0
	case authMethodAPIKey:
		if op.Accept&acceptAPIKey == 0 {
			return http.StatusUnauthorized
		}
		for _, s := range p.Scopes {
			if s == op.Scope {
				return 0
			}
		}
		return http.StatusForbidden
	}
	return http.StatusUnauthorized // unknown method: fail closed
}

// originalPath is the client's path (without the query string), taken from
// the escaped form so an encoded slash is never decoded into a separator.
func originalPath(r *http.Request) (string, bool) {
	p := r.URL.EscapedPath()
	if !strings.HasPrefix(p, checkPrefix+"/") {
		return "", false
	}
	return strings.TrimPrefix(p, checkPrefix), true
}

// safePath refuses what Envoy's normalization (normalize_path,
// merge_slashes, escaped slashes rejected) should already have removed;
// the auth service does not rely on it.
func safePath(p string) bool {
	if !strings.HasPrefix(p, "/") || strings.Contains(p, "//") || strings.Contains(p, "\\") {
		return false
	}
	lower := strings.ToLower(p)
	if strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") || strings.Contains(lower, "%2e") {
		return false
	}
	for _, s := range strings.Split(p, "/") {
		if s == "." || s == ".." {
			return false
		}
	}
	return true
}

func hasInternalHeader(h http.Header) bool {
	for name := range h {
		if strings.HasPrefix(http.CanonicalHeaderKey(name), internalHeaderPrefix) {
			return true
		}
	}
	return false
}

type errorBody struct {
	Error string `json:"error"`
}

// writeError writes the contract's Error body (openapi.yaml #/components/
// schemas/Error). Messages are fixed and never reveal whether a resource
// exists in another tenant (EDD §28).
func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorBody{Error: message})
}

// writeUnauthorized matches the services' 401 (auth-middleware Middleware:
// text/plain "unauthorized").
func writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}
