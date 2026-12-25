package main

// Task 42 (ADR-0040): the operator's Health page. Only a person whose
// verified e-mail address is on the server's list is told about it and gets
// it; the health service's answer and the shared secret go nowhere else.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const (
	testHealthToken = "health-shared-secret-0123456789abcdef"
	healthPath      = "/auth/operator/health"
	healthAnswer    = `{"warnings":[],"programs":[{"name":"Drift calculation"}]}`
)

type fakeHealth struct {
	srv    *httptest.Server
	status int
	auths  []string
}

func newOperatorEnv(t *testing.T) (*loginEnv, *fakeHealth) {
	t.Helper()
	e, fa := newAccountsEnv(t)
	fa.answer = map[string]any{"user_id": "u1", "tenant_id": testTenant, "role": "owner", "created": false}
	fh := &fakeHealth{status: http.StatusOK}
	fh.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fh.auths = append(fh.auths, r.Header.Get("Authorization"))
		if r.Method != http.MethodGet || r.URL.Path != "/internal/v1/health" || r.Header.Get("Cookie") != "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(fh.status)
		_, _ = w.Write([]byte(healthAnswer))
	}))
	t.Cleanup(fh.srv.Close)
	e.lf.operator = newOperatorPage(loginConfig{HealthURL: fh.srv.URL, HealthToken: testHealthToken, OperatorEmails: []string{"Op@example.test", "desk@example.test"}})
	return e, fh
}

// signInAs returns the session cookie of a person with this e-mail address.
func (e *loginEnv) signInAs(t *testing.T, sub string, claims map[string]interface{}) *http.Cookie {
	t.Helper()
	cb := e.callbackFor(t, sub, claims)
	if cb.Code != http.StatusSeeOther {
		t.Fatalf("sign-in: %d %s", cb.Code, cb.Body.String())
	}
	return cookieNamed(t, cb, sessionCookieName)
}

func (e *loginEnv) toldOperator(t *testing.T, sc *http.Cookie) bool {
	t.Helper()
	var info map[string]any
	if err := json.Unmarshal(send(t, e.h, "GET", "/auth/session", nil, sc).Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	return info["operator"] == true
}

func TestOperator_SeesThePage(t *testing.T) {
	e, fh := newOperatorEnv(t)
	for sub, mail := range map[string]string{"kc-a": "op@example.test", "kc-b": "Desk@Example.test"} {
		sc := e.signInAs(t, sub, map[string]interface{}{"email": mail, "email_verified": true})
		if !e.toldOperator(t, sc) {
			t.Errorf("%s is not told to be the operator", mail)
		}
		r := send(t, e.h, "GET", healthPath, nil, sc)
		if r.Code != 200 || r.Body.String() != healthAnswer || r.Header().Get("Content-Type") != "application/json" || r.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %v %s", mail, r.Code, r.Header(), r.Body.String())
		}
	}
	for _, a := range fh.auths {
		if a != "Bearer "+testHealthToken {
			t.Errorf("the health service got %q", a)
		}
	}
}

// Everybody else: no word of it in the session, 403, and no question to the
// health service. An owner of a workspace is no operator.
func TestOperator_NobodyElse(t *testing.T) {
	e, fh := newOperatorEnv(t)
	for sub, claims := range map[string]map[string]interface{}{
		"kc-owner":      {"email": "owner@example.test", "email_verified": true},
		"kc-unverified": {"email": "op@example.test", "email_verified": false},
		"kc-none":       {},
		"kc-longer":     {"email": "op@example.test.evil.test", "email_verified": true},
		"kc-kelvin":     {"email": "des\u212a@example.test", "email_verified": true},
	} {
		sc := e.signInAs(t, sub, claims)
		who := send(t, e.h, "GET", "/auth/session", nil, sc)
		if strings.Contains(who.Body.String(), "operator") {
			t.Errorf("%s: %s", sub, who.Body.String())
		}
		if r := send(t, e.h, "GET", healthPath, nil, sc); r.Code != http.StatusForbidden || strings.Contains(r.Body.String(), "Drift") {
			t.Errorf("%s: %d %s", sub, r.Code, r.Body.String())
		}
	}
	if r := send(t, e.h, "GET", healthPath, nil); r.Code != http.StatusUnauthorized {
		t.Errorf("not signed in: %d", r.Code)
	}
	if r := send(t, e.h, "GET", healthPath, map[string]string{"Authorization": "Bearer x", "X-Api-Key": "fddp_x"}); r.Code != http.StatusUnauthorized {
		t.Errorf("a key or a token instead of a session: %d", r.Code)
	}
	if len(fh.auths) != 0 {
		t.Errorf("the health service was asked %d times", len(fh.auths))
	}
	op := e.signInAs(t, "kc-op", map[string]interface{}{"email": "op@example.test", "email_verified": true})
	if r := send(t, e.h, "POST", healthPath, map[string]string{"Origin": testOrigin}, op); r.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", r.Code)
	}
}

// Whoever is taken off the list loses the page at once, and an address stays
// known when the session is refreshed.
func TestOperator_ListCountsNow(t *testing.T) {
	e, _ := newOperatorEnv(t)
	e.fp.loginTTL = 30 * time.Second // inside the refresh margin: every request refreshes
	e.fp.refreshTTL = 30 * time.Second
	sc := e.signInAs(t, "kc-op", map[string]interface{}{"email": "op@example.test", "email_verified": true})
	for i := 0; i < 2; i++ {
		if r := send(t, e.h, "GET", healthPath, nil, sc); r.Code != 200 {
			t.Fatalf("after %d refreshes: %d", e.fp.refreshCalls, r.Code)
		}
	}
	e.lf.operator.emails = map[string]bool{"desk@example.test": true}
	if r := send(t, e.h, "GET", healthPath, nil, sc); r.Code != http.StatusForbidden || e.toldOperator(t, sc) {
		t.Errorf("off the list: %d", r.Code)
	}
}

func TestOperator_HealthServiceSilent(t *testing.T) {
	e, fh := newOperatorEnv(t)
	sc := e.signInAs(t, "kc-op", map[string]interface{}{"email": "op@example.test", "email_verified": true})
	fh.status = http.StatusServiceUnavailable
	if r := send(t, e.h, "GET", healthPath, nil, sc); r.Code != http.StatusServiceUnavailable || strings.Contains(r.Body.String(), "Drift") {
		t.Errorf("not ready: %d %s", r.Code, r.Body.String())
	}
	fh.srv.Close()
	if r := send(t, e.h, "GET", healthPath, nil, sc); r.Code != http.StatusServiceUnavailable || strings.Contains(r.Body.String(), "127.0.0.1") {
		t.Errorf("gone: %d %s", r.Code, r.Body.String())
	}
}

// Without the settings there is no operator and no page.
func TestOperator_Off(t *testing.T) {
	e, _ := newOperatorEnv(t)
	e.lf.operator = newOperatorPage(loginConfig{})
	sc := e.signInAs(t, "kc-op", map[string]interface{}{"email": "op@example.test", "email_verified": true})
	if r := send(t, e.h, "GET", healthPath, nil, sc); r.Code != http.StatusNotFound || e.toldOperator(t, sc) {
		t.Errorf("off: %d", r.Code)
	}
}

func TestOperator_Config(t *testing.T) {
	good := map[string]string{"LOGIN_CLIENT_ID": "fddp-dashboard", "LOGIN_CLIENT_SECRET": "s", "SESSION_KEYS": "k1:" + strings.Repeat("A", 43) + "=",
		"PUBLIC_ORIGIN": "https://drift.example.test", "ACCOUNTS_URL": "http://rbac-service:8080", "ACCOUNTS_TOKEN": testAccountsToken,
		"HEALTH_URL": "http://platform-health:8080/", "HEALTH_TOKEN": testHealthToken, "OPERATOR_EMAILS": "op@example.test, desk@example.test"}
	load := func(t *testing.T, change map[string]string) (loginConfig, error) {
		for _, set := range []map[string]string{good, change} {
			for k, v := range set {
				t.Setenv(k, v)
			}
		}
		return loginFromEnv()
	}
	if l, err := load(t, nil); err != nil || l.HealthURL != "http://platform-health:8080" || strings.Join(l.OperatorEmails, "|") != "op@example.test|desk@example.test" {
		t.Errorf("%+v %v", l, err)
	}
	if l, err := load(t, map[string]string{"HEALTH_URL": "", "HEALTH_TOKEN": "", "OPERATOR_EMAILS": ""}); err != nil || newOperatorPage(l) != nil {
		t.Errorf("off: %+v %v", l, err)
	}
	for name, change := range map[string]map[string]string{
		"no address":       {"OPERATOR_EMAILS": " , "},
		"no e-mail":        {"OPERATOR_EMAILS": "operator"},
		"no service":       {"HEALTH_URL": ""},
		"a path":           {"HEALTH_URL": "http://platform-health:8080/x"},
		"a short token":    {"HEALTH_TOKEN": "short"},
		"accounts are off": {"ACCOUNTS_URL": "", "ACCOUNTS_TOKEN": ""},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := load(t, change); err == nil || strings.Contains(err.Error(), testHealthToken) {
				t.Errorf("accepted, or the error tells the token: %v", err)
			}
		})
	}
}
