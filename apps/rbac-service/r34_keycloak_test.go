package main

// Task 34 (ADR-0024): the Keycloak admin client against a fake Keycloak:
// client-credentials token (cached), the attribute updates keep every
// other field and attribute, the "if current" rules, sign-out on removal,
// and errors without secrets.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type fakeKeycloak struct {
	mu       sync.Mutex
	srv      *httptest.Server
	users    map[string]map[string]any
	tokens   int
	logouts  []string
	puts     int
	failPut  bool
	lastAuth string
}

const kcSecret = "kc-client-secret-value"

func newFakeKeycloak(t *testing.T) *fakeKeycloak {
	t.Helper()
	k := &fakeKeycloak{users: map[string]map[string]any{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /realms/fddp/protocol/openid-connect/token", func(w http.ResponseWriter, r *http.Request) {
		id, secret, ok := r.BasicAuth()
		_ = r.ParseForm()
		if !ok || id != "fddp-accounts" || secret != kcSecret || r.Form.Get("grant_type") != "client_credentials" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		k.mu.Lock()
		k.tokens++
		k.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "svc-token", "expires_in": 300})
	})
	mux.HandleFunc("/admin/realms/fddp/users/{id}", func(w http.ResponseWriter, r *http.Request) {
		k.mu.Lock()
		defer k.mu.Unlock()
		k.lastAuth = r.Header.Get("Authorization")
		if k.lastAuth != "Bearer svc-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		u, ok := k.users[r.PathValue("id")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(u)
		case http.MethodPut:
			if k.failPut {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"errorMessage":"error-user-attribute-read-only <x@example.test>","field":"tenant_id"}`))
				return
			}
			var in map[string]any
			b, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(b, &in); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			k.users[r.PathValue("id")] = in
			k.puts++
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("POST /admin/realms/fddp/users/{id}/logout", func(w http.ResponseWriter, r *http.Request) {
		k.mu.Lock()
		defer k.mu.Unlock()
		k.logouts = append(k.logouts, r.PathValue("id"))
		w.WriteHeader(http.StatusNoContent)
	})
	k.srv = httptest.NewServer(mux)
	t.Cleanup(k.srv.Close)
	return k
}

func (k *fakeKeycloak) admin() *keycloakAdmin {
	return newKeycloakAdmin(k.srv.URL, "fddp", "fddp-accounts", kcSecret, k.srv.Client())
}

func (k *fakeKeycloak) attrs(id string) map[string]any {
	k.mu.Lock()
	defer k.mu.Unlock()
	a, _ := k.users[id]["attributes"].(map[string]any)
	return a
}

func TestR34_KeycloakSetMembershipKeepsEverythingElse(t *testing.T) {
	k := newFakeKeycloak(t)
	k.users["u1"] = map[string]any{"id": "u1", "username": "pat", "email": "pat@example.test", "emailVerified": true,
		"attributes": map[string]any{"locale": []any{"en"}}, "requiredActions": []any{}}
	a := k.admin()
	ctx := context.Background()
	if err := a.SetMembership(ctx, "u1", tenantA, "owner"); err != nil {
		t.Fatal(err)
	}
	at := k.attrs("u1")
	if at["tenant_id"].([]any)[0] != tenantA || at["role"].([]any)[0] != "owner" || at["locale"].([]any)[0] != "en" {
		t.Fatalf("attributes: %v", at)
	}
	if k.users["u1"]["username"] != "pat" || k.users["u1"]["emailVerified"] != true {
		t.Fatalf("other fields lost: %v", k.users["u1"])
	}
	// unchanged: no second PUT; the token is cached
	if err := a.SetMembership(ctx, "u1", tenantA, "owner"); err != nil || k.puts != 1 || k.tokens != 1 {
		t.Fatalf("puts %d tokens %d err %v", k.puts, k.tokens, err)
	}
	if err := a.SetMembership(ctx, "missing", tenantA, "owner"); !errors.Is(err, errKCNotFound) {
		t.Fatalf("missing user: %v", err)
	}
	if err := a.SetMembership(ctx, "../../x", tenantA, "owner"); !errors.Is(err, ErrIdentity) {
		t.Fatalf("malformed subject: %v", err)
	}
}

func TestR34_KeycloakIfCurrentRules(t *testing.T) {
	k := newFakeKeycloak(t)
	k.users["u1"] = map[string]any{"id": "u1", "attributes": map[string]any{"tenant_id": []any{tenantA}, "role": []any{"viewer"}}}
	k.users["u2"] = map[string]any{"id": "u2", "attributes": map[string]any{"tenant_id": []any{tenantB}, "role": []any{"viewer"}}}
	a := k.admin()
	ctx := context.Background()
	if err := a.UpdateRoleIfCurrent(ctx, "u1", tenantA, "admin"); err != nil || k.attrs("u1")["role"].([]any)[0] != "admin" {
		t.Fatalf("current tenant: %v %v", err, k.attrs("u1"))
	}
	if err := a.UpdateRoleIfCurrent(ctx, "u2", tenantA, "admin"); err != nil || k.attrs("u2")["role"].([]any)[0] != "viewer" {
		t.Fatalf("signed in elsewhere: changed: %v %v", err, k.attrs("u2"))
	}
	if err := a.RevokeIfCurrent(ctx, "u2", tenantA); err != nil || len(k.logouts) != 0 || k.attrs("u2")["tenant_id"] == nil {
		t.Fatalf("revoke elsewhere: %v %v %v", err, k.logouts, k.attrs("u2"))
	}
	if err := a.RevokeIfCurrent(ctx, "u1", tenantA); err != nil {
		t.Fatal(err)
	}
	if at := k.attrs("u1"); at["tenant_id"] != nil || at["role"] != nil || len(k.logouts) != 1 || k.logouts[0] != "u1" {
		t.Fatalf("revoke: %v %v", at, k.logouts)
	}
	// a login that no longer exists: nothing to do
	if err := a.RevokeIfCurrent(ctx, "gone", tenantA); err != nil {
		t.Fatal(err)
	}
	if err := a.UpdateRoleIfCurrent(ctx, "gone", tenantA, "admin"); err != nil {
		t.Fatal(err)
	}
}

func TestR34_KeycloakErrorsCarryNoSecret(t *testing.T) {
	k := newFakeKeycloak(t)
	k.users["u1"] = map[string]any{"id": "u1", "attributes": map[string]any{"tenant_id": []any{tenantA}}}
	k.failPut = true
	err := k.admin().UpdateRoleIfCurrent(context.Background(), "u1", tenantA, "admin")
	if !errors.Is(err, ErrIdentity) || strings.Contains(err.Error(), kcSecret) || strings.Contains(err.Error(), "svc-token") {
		t.Fatalf("err: %v", err)
	}
	// r55: the error names the step, the status and Keycloak's code, reduced
	// to safe characters (the <, > and @ of an address are dropped).
	if want := "update user: PUT answered 400 (error-user-attribute-read-only xexample.test)"; !strings.Contains(err.Error(), want) ||
		safeError(err) != err.Error() || strings.Contains(err.Error(), "u1") {
		t.Fatalf("err %q / safeError %q, want it to contain %q", err, safeError(err), want)
	}
	bad := newKeycloakAdmin(k.srv.URL, "fddp", "fddp-accounts", "wrong", k.srv.Client())
	err = bad.SetMembership(context.Background(), "u1", tenantA, "owner")
	if !errors.Is(err, ErrIdentity) || strings.Contains(err.Error(), "wrong") || !strings.Contains(err.Error(), "token request answered 401") {
		t.Fatalf("bad secret: %v", err)
	}
}

func TestR34_KeycloakConfig(t *testing.T) {
	for _, env := range []map[string]string{
		{},
		{"KEYCLOAK_URL": "ftp://kc", "KEYCLOAK_REALM": "fddp", "KEYCLOAK_CLIENT_ID": "a", "KEYCLOAK_CLIENT_SECRET": "b"},
		{"KEYCLOAK_URL": "http://kc?x=1", "KEYCLOAK_REALM": "fddp", "KEYCLOAK_CLIENT_ID": "a", "KEYCLOAK_CLIENT_SECRET": "b"},
		{"KEYCLOAK_URL": "http://kc", "KEYCLOAK_REALM": "fddp", "KEYCLOAK_CLIENT_ID": "a"},
	} {
		for _, n := range []string{"KEYCLOAK_URL", "KEYCLOAK_REALM", "KEYCLOAK_CLIENT_ID", "KEYCLOAK_CLIENT_SECRET"} {
			t.Setenv(n, env[n])
		}
		if _, err := keycloakFromEnv(); err == nil {
			t.Errorf("accepted %v", env)
		}
	}
	t.Setenv("KEYCLOAK_URL", "http://127.0.0.1:18180/")
	t.Setenv("KEYCLOAK_REALM", "fddp")
	t.Setenv("KEYCLOAK_CLIENT_ID", "fddp-accounts")
	t.Setenv("KEYCLOAK_CLIENT_SECRET", "s")
	k, err := keycloakFromEnv()
	if err != nil || k.base != "http://127.0.0.1:18180" {
		t.Fatalf("%v %+v", err, k)
	}
}
