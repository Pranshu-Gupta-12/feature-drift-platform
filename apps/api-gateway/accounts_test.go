package main

// Task 34 (ADR-0024): the sign-in lookup at /auth/callback against a fake
// accounts service and the fake provider: a new person gets the service's
// answer in the session after one refresh; matching claims need none; an
// unverified e-mail or no membership goes back to the sign-in screen with
// no session; the service down is 503 with no session; the shared secret
// travels only to the service; the settings are validated.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const testAccountsToken = "accounts-shared-secret-0123456789abcdef"

type fakeAccounts struct {
	mu     sync.Mutex
	srv    *httptest.Server
	calls  []map[string]any
	auths  []string
	status int
	answer map[string]any
}

// newAccountsEnv: the login environment with the lookup on. The fake
// service answers e.answer (and sets the provider's attributes for the
// subject, as the real one sets Keycloak's) or e.status.
func newAccountsEnv(t *testing.T) (*loginEnv, *fakeAccounts) {
	t.Helper()
	e := newLoginEnv(t, 60*time.Second)
	fa := &fakeAccounts{status: http.StatusOK}
	fa.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var in map[string]any
		_ = json.Unmarshal(b, &in)
		fa.mu.Lock()
		fa.calls = append(fa.calls, in)
		fa.auths = append(fa.auths, r.Header.Get("Authorization"))
		status, answer := fa.status, fa.answer
		fa.mu.Unlock()
		if r.URL.Path != "/internal/v1/sign-in" || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if status != http.StatusOK {
			w.WriteHeader(status)
			if status == http.StatusForbidden {
				_ = json.NewEncoder(w).Encode(answer)
			}
			return
		}
		e.fp.mu.Lock()
		if e.fp.override == nil {
			e.fp.override = map[string]fakeGrant{}
		}
		sub, _ := in["subject"].(string)
		e.fp.override[sub] = fakeGrant{sub: sub, tenant: answer["tenant_id"].(string), role: answer["role"].(string)}
		e.fp.mu.Unlock()
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(fa.srv.Close)
	e.lf.accounts = newAccountsClient(loginConfig{AccountsURL: fa.srv.URL, AccountsToken: testAccountsToken})
	return e, fa
}

// callback runs /auth/login → provider (no tenant or role claims) → /auth/callback.
func (e *loginEnv) callbackFor(t *testing.T, sub string, claims map[string]interface{}) *httptest.ResponseRecorder {
	t.Helper()
	e.fp.mu.Lock()
	if e.fp.idExtra == nil {
		e.fp.idExtra = map[string]map[string]interface{}{}
	}
	e.fp.idExtra[sub] = claims
	e.fp.mu.Unlock()
	rec := send(t, e.h, "GET", "/auth/login", nil)
	lc := cookieNamed(t, rec, loginCookieName)
	u, _ := url.Parse(rec.Header().Get("Location"))
	code, state := e.fp.authorize(t, u.String(), sub, "", "")
	return send(t, e.h, "GET", "/auth/callback?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(state), nil, lc)
}

func hasSessionCookie(rec *httptest.ResponseRecorder) bool {
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName && c.MaxAge > 0 {
			return true
		}
	}
	return false
}

func TestAccounts_NewWorkspaceAfterOneRefresh(t *testing.T) {
	e, fa := newAccountsEnv(t)
	fa.answer = map[string]any{"user_id": "u1", "tenant_id": testTenant, "role": "owner", "created": true}
	cb := e.callbackFor(t, "kc-new", map[string]interface{}{"email": "new@example.test", "email_verified": true, "name": "New Person"})
	if cb.Code != http.StatusSeeOther || cb.Header().Get("Location") != "/" || !hasSessionCookie(cb) {
		t.Fatalf("callback: %d %q %s", cb.Code, cb.Header().Get("Location"), cb.Body.String())
	}
	sc := cookieNamed(t, cb, sessionCookieName)
	who := send(t, e.h, "GET", "/auth/session", nil, sc)
	var info sessionInfo
	_ = json.Unmarshal(who.Body.Bytes(), &info)
	if who.Code != 200 || info.TenantID != testTenant || info.Role != "owner" || info.Subject != "kc-new" {
		t.Fatalf("session: %d %+v", who.Code, info)
	}
	if e.fp.refreshCalls != 1 {
		t.Fatalf("refreshes: %d, want 1", e.fp.refreshCalls)
	}
	if len(fa.calls) != 1 || fa.calls[0]["subject"] != "kc-new" || fa.calls[0]["email"] != "new@example.test" ||
		fa.calls[0]["email_verified"] != true || fa.calls[0]["name"] != "New Person" || fa.auths[0] != "Bearer "+testAccountsToken {
		t.Fatalf("lookup: %v %v", fa.calls, fa.auths)
	}
	// the session works on the API with the new membership
	if r := send(t, e.h, "GET", driftPath(), nil, sc); r.Code != 200 {
		t.Fatalf("API with the new session: %d", r.Code)
	}
}

func TestAccounts_MatchingClaimsNeedNoRefresh(t *testing.T) {
	e, fa := newAccountsEnv(t)
	fa.answer = map[string]any{"user_id": "u1", "tenant_id": testTenant, "role": "viewer", "created": false}
	e.fp.override = map[string]fakeGrant{"kc-old": {sub: "kc-old", tenant: testTenant, role: "viewer"}}
	cb := e.callbackFor(t, "kc-old", map[string]interface{}{"email": "old@example.test", "email_verified": true})
	if cb.Code != http.StatusSeeOther || !hasSessionCookie(cb) || e.fp.refreshCalls != 0 {
		t.Fatalf("callback %d session %v refreshes %d", cb.Code, hasSessionCookie(cb), e.fp.refreshCalls)
	}
}

func TestAccounts_RefusalsLeaveNoSession(t *testing.T) {
	for name, c := range map[string]struct {
		status   int
		answer   map[string]any
		code     int
		location string
	}{
		"unverified": {http.StatusForbidden, map[string]any{"error": "email_not_verified"}, http.StatusSeeOther, "/?signin=verify-email"},
		"no access":  {http.StatusForbidden, map[string]any{"error": "no_access"}, http.StatusSeeOther, "/?signin=no-access"},
		"down":       {http.StatusInternalServerError, nil, http.StatusServiceUnavailable, ""},
		"forbidden":  {http.StatusForbidden, map[string]any{"error": "other"}, http.StatusServiceUnavailable, ""},
		"bad secret": {http.StatusUnauthorized, nil, http.StatusServiceUnavailable, ""},
	} {
		t.Run(name, func(t *testing.T) {
			e, fa := newAccountsEnv(t)
			fa.status, fa.answer = c.status, c.answer
			cb := e.callbackFor(t, "kc-x", map[string]interface{}{"email": "x@example.test", "email_verified": name != "unverified"})
			if cb.Code != c.code || cb.Header().Get("Location") != c.location || hasSessionCookie(cb) {
				t.Fatalf("%d %q session %v", cb.Code, cb.Header().Get("Location"), hasSessionCookie(cb))
			}
			if n := e.mr.DB(0).Keys(); len(n) != 0 {
				t.Fatalf("a session was stored: %v", n)
			}
		})
	}
	// the service unreachable: 503, no session
	e, _ := newAccountsEnv(t)
	e.lf.accounts.url = "http://127.0.0.1:1"
	if cb := e.callbackFor(t, "kc-y", map[string]interface{}{"email": "y@example.test", "email_verified": true}); cb.Code != http.StatusServiceUnavailable || hasSessionCookie(cb) {
		t.Fatalf("unreachable: %d", cb.Code)
	}
}

func TestAccounts_OffKeepsTask24Behaviour(t *testing.T) {
	e := newLoginEnv(t, 60*time.Second)
	if e.lf.accounts != nil {
		t.Fatal("accounts on without ACCOUNTS_URL")
	}
	// a person without tenant or role claims is refused as before
	cb := e.callbackFor(t, "kc-none", map[string]interface{}{"email": "n@example.test", "email_verified": true})
	if cb.Code != http.StatusForbidden || hasSessionCookie(cb) {
		t.Fatalf("no claims, accounts off: %d", cb.Code)
	}
}

func TestAccounts_Config(t *testing.T) {
	base := map[string]string{"LOGIN_CLIENT_ID": "fddp-dashboard", "LOGIN_CLIENT_SECRET": "s", "SESSION_KEYS": "k1:" + strings.Repeat("A", 43) + "=",
		"PUBLIC_ORIGIN": "https://drift.example.test"}
	set := func(extra map[string]string) {
		for _, k := range []string{"LOGIN_CLIENT_ID", "LOGIN_CLIENT_SECRET", "SESSION_KEYS", "PUBLIC_ORIGIN", "ACCOUNTS_URL", "ACCOUNTS_TOKEN"} {
			t.Setenv(k, "")
		}
		for k, v := range base {
			t.Setenv(k, v)
		}
		for k, v := range extra {
			t.Setenv(k, v)
		}
	}
	for _, bad := range []map[string]string{
		{"ACCOUNTS_URL": "http://rbac-service:8080"},
		{"ACCOUNTS_TOKEN": testAccountsToken},
		{"ACCOUNTS_URL": "http://rbac-service:8080", "ACCOUNTS_TOKEN": "short"},
		{"ACCOUNTS_URL": "ftp://rbac-service", "ACCOUNTS_TOKEN": testAccountsToken},
		{"ACCOUNTS_URL": "http://rbac-service:8080/internal", "ACCOUNTS_TOKEN": testAccountsToken},
		{"ACCOUNTS_URL": "http://u:p@rbac-service:8080", "ACCOUNTS_TOKEN": testAccountsToken},
	} {
		set(bad)
		if _, err := loginFromEnv(); err == nil {
			t.Errorf("accepted %v", bad)
		} else if strings.Contains(err.Error(), testAccountsToken) {
			t.Errorf("error shows the token: %v", err)
		}
	}
	set(map[string]string{"ACCOUNTS_URL": "http://rbac-service:8080/", "ACCOUNTS_TOKEN": testAccountsToken})
	l, err := loginFromEnv()
	if err != nil || l.AccountsURL != "http://rbac-service:8080" {
		t.Fatalf("%v %q", err, l.AccountsURL)
	}
	set(nil)
	if l, err := loginFromEnv(); err != nil || l.AccountsURL != "" {
		t.Fatalf("off: %v %q", err, l.AccountsURL)
	}
}
