package main

// Task 34 (ADR-0024): the three user operations and the internal sign-in,
// through the real router, the real RBAC policy and fakes for the database
// and Keycloak.

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func owner(tenant string) string        { return tenant + ":owner" }
func asRole(tenant, role string) string { return tenant + ":" + role }

func TestR34_InviteCreatesAnInvitedUser(t *testing.T) {
	e := newAPI(t)
	r := e.do(t, http.MethodPost, "/v1/users/invite", owner(tenantA), map[string]any{"email": "  Pat@Example.TEST ", "role": "viewer"})
	if r.code != http.StatusCreated {
		t.Fatalf("invite: %d %s", r.code, r.body)
	}
	var u User
	if err := json.Unmarshal([]byte(r.body), &u); err != nil {
		t.Fatal(err)
	}
	if u.Email != "pat@example.test" || u.Role != "viewer" || u.Status != "invited" || u.TenantID != tenantA || !isValidUUID(u.ID) {
		t.Fatalf("user: %+v", u)
	}
	if len(e.repo.audits) != 1 || !strings.HasPrefix(e.repo.audits[0], "user.created:") {
		t.Fatalf("audits: %v", e.repo.audits)
	}
	if len(e.idp.calls) != 0 {
		t.Fatalf("an invite must not touch Keycloak: %v", e.idp.calls)
	}
	// the same e-mail again in the same tenant: 409; in another tenant: fine
	if r := e.do(t, http.MethodPost, "/v1/users/invite", owner(tenantA), map[string]any{"email": "pat@example.test", "role": "admin"}); r.code != http.StatusConflict {
		t.Fatalf("duplicate: %d %s", r.code, r.body)
	}
	if r := e.do(t, http.MethodPost, "/v1/users/invite", owner(tenantB), map[string]any{"email": "pat@example.test", "role": "admin"}); r.code != http.StatusCreated {
		t.Fatalf("other tenant: %d %s", r.code, r.body)
	}
}

func TestR34_InviteValidation(t *testing.T) {
	e := newAPI(t)
	for name, body := range map[string]any{
		"no email":      map[string]any{"role": "viewer"},
		"bad email":     map[string]any{"email": "not-an-email", "role": "viewer"},
		"two @":         map[string]any{"email": "a@b@c.test", "role": "viewer"},
		"space":         map[string]any{"email": "a b@c.test", "role": "viewer"},
		"too long":      map[string]any{"email": strings.Repeat("a", 320) + "@c.test", "role": "viewer"},
		"no role":       map[string]any{"email": "a@c.test"},
		"unknown role":  map[string]any{"email": "a@c.test", "role": "superuser"},
		"role case":     map[string]any{"email": "a@c.test", "role": "Owner"},
		"unknown field": map[string]any{"email": "a@c.test", "role": "viewer", "tenant_id": tenantB},
		"not json":      "email=a@c.test",
		"two objects":   `{"email":"a@c.test","role":"viewer"}{}`,
		"array":         `[]`,
	} {
		r := e.do(t, http.MethodPost, "/v1/users/invite", owner(tenantA), body)
		if r.code != http.StatusBadRequest || !strings.Contains(r.body, `"errors"`) {
			t.Errorf("%s: %d %s", name, r.code, r.body)
		}
	}
	big := `{"email":"a@c.test","role":"viewer","x":"` + strings.Repeat("x", 5000) + `"}`
	if r := e.do(t, http.MethodPost, "/v1/users/invite", owner(tenantA), big); r.code != http.StatusBadRequest {
		t.Errorf("oversized body: %d", r.code)
	}
	if len(e.repo.users) != 0 {
		t.Fatalf("a refused invite stored a user")
	}
}

func TestR34_OnlyTheOwnerManagesUsers(t *testing.T) {
	e := newAPI(t)
	id := e.repo.add(tenantA, "x@example.test", "viewer", "")
	for _, role := range []string{"admin", "ml_engineer", "viewer", "billing_admin", "unknown"} {
		tok := asRole(tenantA, role)
		if r := e.do(t, http.MethodPost, "/v1/users/invite", tok, map[string]any{"email": "y@example.test", "role": "viewer"}); r.code != http.StatusForbidden {
			t.Errorf("%s invite: %d", role, r.code)
		}
		if r := e.do(t, http.MethodPatch, "/v1/users/"+id+"/role", tok, map[string]any{"role": "admin"}); r.code != http.StatusForbidden {
			t.Errorf("%s role: %d", role, r.code)
		}
		if r := e.do(t, http.MethodDelete, "/v1/users/"+id, tok, nil); r.code != http.StatusForbidden {
			t.Errorf("%s delete: %d", role, r.code)
		}
	}
	// API keys never manage users (OIDC only), and no credential is 401.
	if r := e.do(t, http.MethodPost, "/v1/users/invite", tenantA+":apikey", map[string]any{"email": "y@example.test", "role": "viewer"}); r.code != http.StatusForbidden {
		t.Errorf("api key: %d", r.code)
	}
	if r := e.do(t, http.MethodDelete, "/v1/users/"+id, "", nil); r.code != http.StatusUnauthorized {
		t.Errorf("no credential: %d", r.code)
	}
	if u := e.repo.users[id]; u == nil || u.Role != "viewer" {
		t.Fatalf("the user changed: %+v", u)
	}
}

func TestR34_RoleChange(t *testing.T) {
	e := newAPI(t)
	boss := e.repo.add(tenantA, "boss@example.test", "owner", "kc-boss")
	pat := e.repo.add(tenantA, "pat@example.test", "viewer", "kc-pat")
	invited := e.repo.add(tenantA, "new@example.test", "viewer", "")

	r := e.do(t, http.MethodPatch, "/v1/users/"+pat+"/role", owner(tenantA), map[string]any{"role": "admin"})
	if r.code != http.StatusOK || !strings.Contains(r.body, `"role":"admin"`) || !strings.Contains(r.body, `"status":"active"`) {
		t.Fatalf("role change: %d %s", r.code, r.body)
	}
	if len(e.idp.calls) != 1 || e.idp.calls[0] != (idpCall{"role", "kc-pat", tenantA, "admin"}) {
		t.Fatalf("keycloak: %v", e.idp.calls)
	}
	// the same role again: 200, no audit, no Keycloak call
	n := len(e.repo.audits)
	if r := e.do(t, http.MethodPatch, "/v1/users/"+pat+"/role", owner(tenantA), map[string]any{"role": "admin"}); r.code != http.StatusOK || len(e.repo.audits) != n || len(e.idp.calls) != 1 {
		t.Fatalf("no-op: %d audits %d calls %d", r.code, len(e.repo.audits), len(e.idp.calls))
	}
	// an invited user: no Keycloak call
	if r := e.do(t, http.MethodPatch, "/v1/users/"+invited+"/role", owner(tenantA), map[string]any{"role": "admin"}); r.code != http.StatusOK || len(e.idp.calls) != 1 {
		t.Fatalf("invited: %d calls %d", r.code, len(e.idp.calls))
	}
	// the last owner cannot be demoted; with a second owner it can
	if r := e.do(t, http.MethodPatch, "/v1/users/"+boss+"/role", owner(tenantA), map[string]any{"role": "viewer"}); r.code != http.StatusConflict {
		t.Fatalf("last owner demoted: %d %s", r.code, r.body)
	}
	if r := e.do(t, http.MethodPatch, "/v1/users/"+pat+"/role", owner(tenantA), map[string]any{"role": "owner"}); r.code != http.StatusOK {
		t.Fatalf("promote: %d", r.code)
	}
	if r := e.do(t, http.MethodPatch, "/v1/users/"+boss+"/role", owner(tenantA), map[string]any{"role": "viewer"}); r.code != http.StatusOK {
		t.Fatalf("demote with a second owner: %d %s", r.code, r.body)
	}
	// another tenant's user and a missing user: one 404 body; bad id and body: 400
	for _, path := range []string{"/v1/users/" + pat + "/role", "/v1/users/00000000-0000-4000-8000-000000000777/role"} {
		if r := e.do(t, http.MethodPatch, path, owner(tenantB), map[string]any{"role": "admin"}); r.code != http.StatusNotFound || r.body != "{\"error\":\"user not found\"}\n" {
			t.Fatalf("%s from B: %d %q", path, r.code, r.body)
		}
	}
	if r := e.do(t, http.MethodPatch, "/v1/users/not-a-uuid/role", owner(tenantA), map[string]any{"role": "admin"}); r.code != http.StatusBadRequest {
		t.Fatalf("bad id: %d", r.code)
	}
	if r := e.do(t, http.MethodPatch, "/v1/users/"+pat+"/role", owner(tenantA), map[string]any{"role": "root"}); r.code != http.StatusBadRequest {
		t.Fatalf("bad role: %d", r.code)
	}
}

func TestR34_KeycloakFailureRollsBack(t *testing.T) {
	e := newAPI(t)
	e.repo.add(tenantA, "boss@example.test", "owner", "kc-boss")
	pat := e.repo.add(tenantA, "pat@example.test", "viewer", "kc-pat")
	e.idp.err = ErrIdentity
	if r := e.do(t, http.MethodPatch, "/v1/users/"+pat+"/role", owner(tenantA), map[string]any{"role": "admin"}); r.code != http.StatusServiceUnavailable {
		t.Fatalf("role change with Keycloak down: %d", r.code)
	}
	if r := e.do(t, http.MethodDelete, "/v1/users/"+pat, owner(tenantA), nil); r.code != http.StatusServiceUnavailable {
		t.Fatalf("delete with Keycloak down: %d", r.code)
	}
	if u := e.repo.users[pat]; u == nil || u.Role != "viewer" {
		t.Fatalf("change kept although Keycloak failed: %+v", u)
	}
	if strings.Contains(e.logs.String(), "kc-pat") || strings.Contains(e.logs.String(), "pat@example.test") {
		t.Fatalf("log holds personal data: %s", e.logs.String())
	}
}

func TestR34_Delete(t *testing.T) {
	e := newAPI(t)
	boss := e.repo.add(tenantA, "boss@example.test", "owner", "kc-boss")
	pat := e.repo.add(tenantA, "pat@example.test", "viewer", "kc-pat")
	if r := e.do(t, http.MethodDelete, "/v1/users/"+pat, owner(tenantB), nil); r.code != http.StatusNotFound {
		t.Fatalf("other tenant: %d", r.code)
	}
	if r := e.do(t, http.MethodDelete, "/v1/users/"+pat, owner(tenantA), nil); r.code != http.StatusNoContent || r.body != "" {
		t.Fatalf("delete: %d %q", r.code, r.body)
	}
	if _, ok := e.repo.users[pat]; ok {
		t.Fatal("still there")
	}
	if len(e.idp.calls) != 1 || e.idp.calls[0] != (idpCall{"revoke", "kc-pat", tenantA, ""}) {
		t.Fatalf("keycloak: %v", e.idp.calls)
	}
	if r := e.do(t, http.MethodDelete, "/v1/users/"+pat, owner(tenantA), nil); r.code != http.StatusNotFound {
		t.Fatalf("again: %d", r.code)
	}
	if r := e.do(t, http.MethodDelete, "/v1/users/"+boss, owner(tenantA), nil); r.code != http.StatusConflict {
		t.Fatalf("last owner removed: %d", r.code)
	}
}

func TestR34_InternalSignIn(t *testing.T) {
	e := newAPI(t)
	body := map[string]any{"subject": "kc-1", "email": "Pat@Example.test", "email_verified": true, "name": "Pat"}
	call := func(auth string, b any) response {
		return doRequest(t, e.srv, http.MethodPost, "/internal/v1/sign-in", auth, b)
	}
	// the shared secret: missing, wrong, a user token → 401, nothing done
	for _, auth := range []string{"", "wrong", testInternalToken + "x", owner(tenantA)} {
		if r := call(auth, body); r.code != http.StatusUnauthorized {
			t.Fatalf("auth %q: %d", auth, r.code)
		}
	}
	if len(e.idp.calls) != 0 {
		t.Fatal("refused call reached Keycloak")
	}
	r := call(testInternalToken, body)
	if r.code != http.StatusOK {
		t.Fatalf("sign-in: %d %s", r.code, r.body)
	}
	var res SignInResult
	_ = json.Unmarshal([]byte(r.body), &res)
	if res.TenantID != tenantA || res.Role != "owner" || !res.Created {
		t.Fatalf("result: %+v", res)
	}
	if len(e.idp.calls) != 1 || e.idp.calls[0] != (idpCall{"set", "kc-1", tenantA, "owner"}) {
		t.Fatalf("keycloak: %v", e.idp.calls)
	}
	// unverified or missing e-mail: 403 email_not_verified, nothing done
	for _, b := range []map[string]any{
		{"subject": "kc-2", "email": "x@example.test", "email_verified": false},
		{"subject": "kc-2", "email": "x@example.test"},
		{"subject": "kc-2", "email_verified": true},
	} {
		if r := call(testInternalToken, b); r.code != http.StatusForbidden || !strings.Contains(r.body, "email_not_verified") {
			t.Fatalf("%v: %d %s", b, r.code, r.body)
		}
	}
	// a malformed subject: 400
	if r := call(testInternalToken, map[string]any{"subject": "../admin", "email": "x@example.test", "email_verified": true}); r.code != http.StatusBadRequest {
		t.Fatalf("bad subject: %d", r.code)
	}
	// no active membership: 403 no_access; Keycloak down: 503
	e.repo.signIn = func(string, string) (*SignInResult, error) { return nil, ErrNoAccess }
	if r := call(testInternalToken, body); r.code != http.StatusForbidden || !strings.Contains(r.body, "no_access") {
		t.Fatalf("no access: %d %s", r.code, r.body)
	}
	e.repo.signIn = nil
	e.idp.err = ErrIdentity
	if r := call(testInternalToken, body); r.code != http.StatusServiceUnavailable {
		t.Fatalf("keycloak down: %d", r.code)
	}
	// /internal is not under the OIDC middleware and /v1 is not under the secret
	if r := e.do(t, http.MethodPost, "/v1/users/invite", testInternalToken, map[string]any{"email": "a@b.test", "role": "owner"}); r.code != http.StatusUnauthorized {
		t.Fatalf("internal token on /v1: %d", r.code)
	}
	if r := call(testInternalToken, nil); r.code != http.StatusBadRequest {
		t.Fatalf("empty body: %d", r.code)
	}
	if r := doRequest(t, e.srv, http.MethodGet, "/internal/v1/sign-in", testInternalToken, nil); r.code != http.StatusMethodNotAllowed {
		t.Fatalf("GET sign-in: %d", r.code)
	}
}

func TestR34_RepositoryErrorsAreGeneric(t *testing.T) {
	e := newAPI(t)
	e.repo.nextErr = errors.New(`pq: duplicate key value violates "users" (email)=(secret@example.test)`)
	r := e.do(t, http.MethodPost, "/v1/users/invite", owner(tenantA), map[string]any{"email": "secret@example.test", "role": "viewer"})
	if r.code != http.StatusInternalServerError || strings.Contains(r.body, "secret") || strings.Contains(e.logs.String(), "secret") {
		t.Fatalf("%d %s / log %s", r.code, r.body, e.logs.String())
	}
}

func TestR34_WorkspaceName(t *testing.T) {
	for _, c := range []struct{ name, email, want string }{
		{"Pat Lee", "pat@example.test", "Pat Lee's workspace"},
		{"", "pat@example.test", "pat's workspace"},
		{"  ", "", "My workspace"},
		{strings.Repeat("é", 100), "x@y.test", strings.Repeat("é", 80) + "'s workspace"},
	} {
		if got := workspaceName(c.name, c.email); got != c.want {
			t.Errorf("%q %q: %q", c.name, c.email, got)
		}
	}
}
