package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
)

// newHandler answers GET /internal/v1/health to the API gateway, which knows
// the token, and nothing else. The gateway lets only the operator ask.
func newHandler(token string, latest func() *report) http.Handler {
	want := sha256.Sum256([]byte(token))
	answer := func(w http.ResponseWriter, status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/v1/health", func(w http.ResponseWriter, r *http.Request) {
		given, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		got := sha256.Sum256([]byte(given))
		if !ok || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			answer(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		if last := latest(); last != nil {
			answer(w, http.StatusOK, last)
			return
		}
		answer(w, http.StatusServiceUnavailable, map[string]string{"error": "not checked yet"})
	})
	return mux
}
