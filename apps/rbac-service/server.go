package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// newServer registers exactly the contract's four user operations and
// (Task 35) its two tenant and four API-key operations behind
// the shared, unchanged auth-middleware (OIDC in production), and the
// gateway's internal sign-in behind the shared secret. Envoy routes only
// /v1/users to this service; /internal is never public.
func newServer(h *handlers, auth authmiddleware.Authenticator, internalToken string) http.Handler {
	api := http.NewServeMux()
	api.HandleFunc("POST /v1/users/invite", h.InviteUser)
	api.HandleFunc("PATCH /v1/users/{id}/role", h.UpdateUserRole)
	api.HandleFunc("DELETE /v1/users/{id}", h.DeleteUser)
	// Task 35 (ADR-0025): workspace settings and API keys.
	api.HandleFunc("GET /v1/tenant", h.GetTenant)
	api.HandleFunc("PATCH /v1/tenant", h.UpdateTenant)
	api.HandleFunc("POST /v1/api-keys", h.CreateApiKey)
	api.HandleFunc("POST /v1/api-keys/{id}/rotate", h.RotateApiKey)
	api.HandleFunc("DELETE /v1/api-keys/{id}", h.DeleteApiKey)
	// Task 45 (ADR-0037): the lists of the Settings page.
	api.HandleFunc("GET /v1/users", h.ListUsers)
	api.HandleFunc("GET /v1/api-keys", h.ListApiKeys)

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
