package authmiddleware

import "net/http"

// Middleware returns an http middleware that authenticates every
// incoming request using auth, then either:
//   - on success: injects the resulting Principal into the request
//     context (via WithPrincipal) and calls next with that updated
//     context; or
//   - on failure: writes a 401 Unauthorized response and returns
//     without calling next.
//
// The downstream handler is never invoked for a request that fails
// authentication — there is no path through this function that reaches
// next.ServeHTTP after auth.Authenticate returns a non-nil error.
//
// Middleware itself does not know or care whether auth is validating an
// API key, a JWT, or anything else — that is the entire point of
// depending on the Authenticator interface rather than a concrete type
// (see authenticator.go). Task 9 and Task 10 are each expected to
// construct a Middleware with their own Authenticator implementation;
// this function does not change when they do.
//
// Task 25 (ADR-0015): when the request carries the gateway's
// X-Fddp-Tenant-Assertion header, its values are put into the request
// context before authenticating, so the tenant-status check and the
// handler's transactions (BeginTx) can present them to the database.
func Middleware(auth Authenticator) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if vals, ok := r.Header[http.CanonicalHeaderKey(TenantAssertionHeader)]; ok {
				r = r.WithContext(WithTenantAssertions(r.Context(), vals))
			}
			principal, err := auth.Authenticate(r)
			if err != nil {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}

			ctx := WithPrincipal(r.Context(), principal)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
