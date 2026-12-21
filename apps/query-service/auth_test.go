package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

// recordingAuth records whether it was asked to authenticate.
type recordingAuth struct {
	called int
	p      *authmiddleware.Principal
}

func (r *recordingAuth) Authenticate(*http.Request) (*authmiddleware.Principal, error) {
	r.called++
	if r.p == nil {
		return nil, authmiddleware.ErrAuthenticationFailed
	}
	return r.p, nil
}

// H-1…H-9 (R8, X4): credential-header ambiguity is always 401 and the
// frozen authenticators are never asked to choose.
func TestCompositeAuthenticator_HeaderRules(t *testing.T) {
	cases := []struct {
		name      string
		headers   map[string][]string
		wantOK    bool
		wantKey   int
		wantOIDC  int
		keyValid  bool
		oidcValid bool
	}{
		{"H-1 valid key + valid JWT", map[string][]string{"X-Api-Key": {"k"}, "Authorization": {"Bearer t"}}, false, 0, 0, true, true},
		{"H-2 valid key + invalid JWT", map[string][]string{"X-Api-Key": {"k"}, "Authorization": {"Bearer bad"}}, false, 0, 0, true, false},
		{"H-3 invalid key + valid JWT", map[string][]string{"X-Api-Key": {"bad"}, "Authorization": {"Bearer t"}}, false, 0, 0, false, true},
		{"H-4 empty key + valid Authorization", map[string][]string{"X-Api-Key": {""}, "Authorization": {"Bearer t"}}, false, 0, 0, true, true},
		{"H-5 valid key + empty Authorization", map[string][]string{"X-Api-Key": {"k"}, "Authorization": {""}}, false, 0, 0, true, true},
		{"H-6 both empty", map[string][]string{"X-Api-Key": {""}, "Authorization": {""}}, false, 0, 0, true, true},
		{"H-7 two X-Api-Key", map[string][]string{"X-Api-Key": {"k", "k2"}}, false, 0, 0, true, true},
		{"H-8 two Authorization", map[string][]string{"Authorization": {"Bearer t", "Bearer u"}}, false, 0, 0, true, true},
		{"H-9 Basic only → OIDC rejects", map[string][]string{"Authorization": {"Basic dXNlcjpwYXNz"}}, false, 0, 1, true, false},
		{"no credentials", map[string][]string{}, false, 0, 0, true, true},
		{"API key only", map[string][]string{"X-Api-Key": {"k"}}, true, 1, 0, true, true},
		{"Bearer only", map[string][]string{"Authorization": {"Bearer t"}}, true, 0, 1, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := &recordingAuth{}
			if tc.keyValid {
				key.p = keyPrincipal(queryReadScope)
			}
			oidc := &recordingAuth{}
			if tc.oidcValid {
				oidc.p = oidcPrincipal("viewer")
			}
			c := &compositeAuthenticator{apiKey: key, oidc: oidc}
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			for k, v := range tc.headers {
				req.Header[k] = v
			}
			p, err := c.Authenticate(req)
			if (err == nil) != tc.wantOK || (tc.wantOK && p == nil) {
				t.Fatalf("ok=%v err=%v", p != nil, err)
			}
			if key.called != tc.wantKey || oidc.called != tc.wantOIDC {
				t.Fatalf("api-key authenticator called %d, oidc %d; want %d, %d", key.called, oidc.called, tc.wantKey, tc.wantOIDC)
			}
		})
	}
}

// Lower-case header names are canonicalized by net/http, so they count
// as the same headers (no bypass of the both-headers rule).
func TestCompositeAuthenticator_CaseInsensitiveHeaders(t *testing.T) {
	key, oidc := &recordingAuth{p: keyPrincipal(queryReadScope)}, &recordingAuth{p: oidcPrincipal("viewer")}
	h := authmiddleware.Middleware(&compositeAuthenticator{apiKey: key, oidc: oidc})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv := httptest.NewServer(h)
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	req.Header.Set("x-api-key", "k")
	req.Header.Set("authorization", "Bearer t")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || key.called+oidc.called != 0 {
		t.Fatalf("status %d, authenticators called %d", resp.StatusCode, key.called+oidc.called)
	}
}

// R-1…R-6: the authorization rule.
func TestMayQuery(t *testing.T) {
	policy := rbacpolicy.MustLoad()
	cases := []struct {
		name string
		p    *authmiddleware.Principal
		want bool
	}{
		{"owner", oidcPrincipal("owner"), true},
		{"admin", oidcPrincipal("admin"), true},
		{"ml_engineer", oidcPrincipal("ml_engineer"), true},
		{"viewer", oidcPrincipal("viewer"), true},
		{"billing_admin", oidcPrincipal("billing_admin"), false},
		{"unknown role (injected)", oidcPrincipal("superuser"), false},
		{"empty role (injected)", oidcPrincipal(""), false},
		{"R-6 OIDC scope query:read does not grant", &authmiddleware.Principal{TenantID: tenantA, Role: "billing_admin", Scopes: []string{queryReadScope}, AuthMethod: authMethodOIDC}, false},
		{"API key with query:read", keyPrincipal(queryReadScope), true},
		{"API key with ingest and query", keyPrincipal("ingest:write", queryReadScope), true},
		{"API key empty scopes", keyPrincipal(), false},
		{"API key ingest-only", keyPrincipal("ingest:write"), false},
		{"API key with a role is still scope-checked", &authmiddleware.Principal{TenantID: tenantA, Role: "owner", AuthMethod: authMethodAPIKey}, false},
		{"API key scope case-sensitive", keyPrincipal("QUERY:READ"), false},
		{"R-5 unknown AuthMethod", &authmiddleware.Principal{TenantID: tenantA, Role: "owner", Scopes: []string{queryReadScope}, AuthMethod: "mtls"}, false},
		{"R-5 empty AuthMethod", &authmiddleware.Principal{TenantID: tenantA, Role: "owner"}, false},
	}
	for _, tc := range cases {
		if got := mayQuery(policy, tc.p); got != tc.want {
			t.Errorf("%s: mayQuery = %v, want %v", tc.name, got, tc.want)
		}
	}
}
