package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// newServer registers exactly the contract's three user operations behind
// the shared, unchanged auth-middleware (OIDC in production), and the
// gateway's internal sign-in behind the shared secret. Envoy routes only
// /v1/users to this service; /internal is never public.
func newServer(h *handlers, auth authmiddleware.Authenticator, internalToken string) http.Handler {
	api := http.NewServeMux()
	api.HandleFunc("POST /v1/users/invite", h.InviteUser)
	api.HandleFunc("PATCH /v1/users/{id}/role", h.UpdateUserRole)
	api.HandleFunc("DELETE /v1/users/{id}", h.DeleteUser)

	mux := http.NewServeMux()
	mux.Handle("/v1/", authmiddleware.Middleware(auth)(api))
	mux.Handle("POST /internal/v1/sign-in", requireInternalToken(internalToken, http.HandlerFunc(h.SignIn)))
	return mux
}

// requireInternalToken accepts exactly "Authorization: Bearer <token>",
// compared in constant time (of the SHA-256, so the length is not leaked).
func requireInternalToken(token string, next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vals := r.Header.Values("Authorization")
		got, ok := "", false
		if len(vals) == 1 {
			got, ok = strings.CutPrefix(vals[0], "Bearer ")
		}
		sum := sha256.Sum256([]byte(got))
		if !ok || token == "" || subtle.ConstantTimeCompare(sum[:], want[:]) != 1 {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}
