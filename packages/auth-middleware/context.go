package authmiddleware

import "context"

// principalContextKey is an unexported type so that keys from this
// package can never collide with a context key defined by any other
// package (the standard Go idiom for context keys).
type principalContextKey struct{}

// WithPrincipal returns a new context carrying principal. Used by
// Middleware after a successful Authenticate call; exported so tests
// (and any future caller with its own reason to inject a Principal
// directly) do not need to go through an HTTP round trip to do so.
func WithPrincipal(ctx context.Context, principal *Principal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, principal)
}

// FromContext retrieves the Principal previously stored by
// WithPrincipal, if any. The second return value is false if the
// context carries no Principal — callers downstream of Middleware can
// treat that as "this request was never authenticated," which should
// not happen for any request that passed through Middleware
// successfully, but is a normal possibility for a handler invoked
// outside that path (e.g. a health-check route with no auth
// requirement).
func FromContext(ctx context.Context) (*Principal, bool) {
	principal, ok := ctx.Value(principalContextKey{}).(*Principal)
	return principal, ok
}
