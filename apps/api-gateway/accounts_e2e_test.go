package main

// Accounts end-to-end suite (Task 34, ADR-0024): real Envoy, this auth
// service with browser login and the accounts lookup on, the real RBAC
// service, a real Keycloak (pinned by digest in the harness, realm set up by
// tools/local-dev-stack/keycloak/setup_realm.py with e-mail verification off
// at Keycloak, so the gateway's own check is exercised), PostgreSQL and
// Redis. People sign up through Keycloak's own sign-up form like a browser.
// It runs only when the harness has started everything (ACCOUNTS_E2E_URL
// set); otherwise every test skips. Environment:
//
//	ACCOUNTS_E2E_URL             Envoy's listener = the PUBLIC_ORIGIN
//	ACCOUNTS_E2E_KEYCLOAK        Keycloak's base URL; ACCOUNTS_E2E_REALM its realm
//	ACCOUNTS_E2E_ADMIN_PASSWORD  Keycloak's throw-away admin (user "admin")
//	ACCOUNTS_E2E_ROLE_WAIT       how long a role change or removal may take to
//	                             reach a session (one access-token refresh)
//	ACCOUNTS_E2E_SECRETS_OUT     file the suite lists every secret value in
//	TEST_POSTGRES_OWNER_DSN      checks of the users and tenants tables

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"html"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type accountsE2E struct {
	*loginE2E
	wait time.Duration
	db   *pgxpool.Pool
	run  string
}

func setupAccountsE2E(t *testing.T) *accountsE2E {
	t.Helper()
	u := os.Getenv("ACCOUNTS_E2E_URL")
	if u == "" {
		t.Skip("ACCOUNTS_E2E_URL not set: the accounts end-to-end suite runs in the harness only")
	}
	wait, err := time.ParseDuration(os.Getenv("ACCOUNTS_E2E_ROLE_WAIT"))
	if err != nil {
		t.Fatalf("ACCOUNTS_E2E_ROLE_WAIT: %v", err)
	}
	db, err := pgxpool.New(context.Background(), os.Getenv("TEST_POSTGRES_OWNER_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	b := make([]byte, 5)
	_, _ = rand.Read(b)
	return &accountsE2E{
		loginE2E: &loginE2E{url: strings.TrimRight(u, "/"), kc: strings.TrimRight(os.Getenv("ACCOUNTS_E2E_KEYCLOAK"), "/"),
			realm: os.Getenv("ACCOUNTS_E2E_REALM"), adminPW: os.Getenv("ACCOUNTS_E2E_ADMIN_PASSWORD"),
			secretsOut: os.Getenv("ACCOUNTS_E2E_SECRETS_OUT"),
			client:     &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}},
		wait: wait, db: db, run: hex.EncodeToString(b),
	}
}

type person struct {
	email, password string
	jar             kcSession
}

func (e *accountsE2E) newPerson(name string) *person {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	p := &person{email: name + "-" + e.run + "@example.test", password: "Pw-" + hex.EncodeToString(b), jar: kcSession{}}
	e.secret(p.password)
	return p
}

var (
	registrationAction = regexp.MustCompile(`(?s)<form[^>]*\baction="([^"]*login-actions/registration[^"]*)"`)
	pageTitle          = regexp.MustCompile(`(?s)<title>(.*?)</title>`)
)

// start runs /auth/login and returns the sign-in cookie and Keycloak's URL.
func (e *accountsE2E) start(t *testing.T, path string) (*http.Cookie, string) {
	t.Helper()
	r := e.do(t, "GET", e.url+path, nil, "")
	lc := cookieFrom(r, loginCookieName)
	if r.status != 302 || lc == nil {
		t.Fatalf("%s: %d", path, r.status)
	}
	return lc, r.header.Get("Location")
}

// callback visits the gateway's callback with the sign-in cookie.
func (e *accountsE2E) callback(t *testing.T, cb string, lc *http.Cookie) e2eResp {
	t.Helper()
	if !strings.HasPrefix(cb, e.url+"/auth/callback?") {
		t.Fatalf("Keycloak did not return to the callback but to %q", strings.SplitN(cb, "?", 2)[0])
	}
	cq, _ := url.ParseQuery(strings.SplitN(cb, "?", 2)[1])
	e.secret(cq.Get("code"), cq.Get("state"))
	r := e.do(t, "GET", cb, nil, "", lc)
	if sc := cookieFrom(r, sessionCookieName); sc != nil && sc.MaxAge > 0 {
		e.secret(sc.Value)
	}
	return r
}

// signUp takes the dashboard's "Create account" path (Task 39E:
// /auth/register), fills Keycloak's own sign-up form and visits the callback.
func (e *accountsE2E) signUp(t *testing.T, p *person, first string) e2eResp {
	t.Helper()
	lc, regURL := e.start(t, "/auth/register")
	page := e.kcDo(t, "GET", regURL, nil, p.jar)
	for i := 0; i < 3 && page.status == 302 && !strings.HasPrefix(page.header.Get("Location"), e.url); i++ {
		page = e.kcDo(t, "GET", page.header.Get("Location"), nil, p.jar) // within Keycloak
	}
	m := registrationAction.FindStringSubmatch(page.body)
	if page.status != 200 || m == nil {
		t.Fatalf("Keycloak sign-up page: %d, form found %v (page %q)", page.status, m != nil, pageTitle.FindStringSubmatch(page.body))
	}
	if !strings.Contains(page.body, "css/fddp.css") {
		t.Error("the sign-up page does not use the fddp theme")
	}
	post := e.kcDo(t, "POST", html.UnescapeString(m[1]), url.Values{"email": {p.email}, "username": {p.email},
		"firstName": {first}, "lastName": {"Tester"}, "password": {p.password}, "password-confirm": {p.password}}, p.jar)
	if post.status != 302 {
		t.Fatalf("Keycloak sign-up for %s: %d (page %q)", first, post.status, pageTitle.FindStringSubmatch(post.body))
	}
	return e.callback(t, post.header.Get("Location"), lc)
}

// signInAgain signs in with an existing Keycloak session or the sign-in form.
func (e *accountsE2E) signInAgain(t *testing.T, p *person) e2eResp {
	t.Helper()
	lc, authURL := e.start(t, "/auth/login")
	page := e.kcDo(t, "GET", authURL, nil, p.jar)
	if page.status == 302 {
		return e.callback(t, page.header.Get("Location"), lc)
	}
	m := formAction.FindStringSubmatch(page.body)
	if page.status != 200 || m == nil {
		t.Fatalf("Keycloak sign-in page: %d", page.status)
	}
	post := e.kcDo(t, "POST", html.UnescapeString(m[1]), url.Values{"username": {p.email}, "password": {p.password}, "credentialId": {""}}, p.jar)
	if post.status != 302 {
		t.Fatalf("Keycloak sign-in: %d (page %q)", post.status, pageTitle.FindStringSubmatch(post.body))
	}
	return e.callback(t, post.header.Get("Location"), lc)
}

// verifyEmail marks the person's e-mail verified, as the link in the
// verification e-mail would (an admin call stands in for the inbox here).
func (e *accountsE2E) verifyEmail(t *testing.T, p *person) {
	t.Helper()
	tok := e.adminToken(t)
	r := e.do(t, "GET", e.kc+"/admin/realms/"+e.realm+"/users?exact=true&briefRepresentation=false&email="+url.QueryEscape(p.email),
		map[string]string{"Authorization": "Bearer " + tok}, "")
	var users []map[string]any
	if err := json.Unmarshal([]byte(r.body), &users); err != nil || len(users) != 1 {
		t.Fatalf("find %s in Keycloak: %d", p.email, r.status)
	}
	u := users[0]
	if u["emailVerified"] == true {
		t.Fatalf("self sign-up arrived verified: the gateway check would not be exercised")
	}
	u["emailVerified"] = true
	b, _ := json.Marshal(u)
	put := e.do(t, "PUT", e.kc+"/admin/realms/"+e.realm+"/users/"+u["id"].(string),
		map[string]string{"Authorization": "Bearer " + tok, "Content-Type": "application/json"}, string(b))
	if put.status != 204 {
		t.Fatalf("verify %s: %d", p.email, put.status)
	}
}

func (e *accountsE2E) adminToken(t *testing.T) string {
	t.Helper()
	r := e.do(t, "POST", e.kc+"/realms/master/protocol/openid-connect/token", map[string]string{"Content-Type": "application/x-www-form-urlencoded"},
		url.Values{"grant_type": {"password"}, "client_id": {"admin-cli"}, "username": {"admin"}, "password": {e.adminPW}}.Encode())
	var tk struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal([]byte(r.body), &tk); err != nil || tk.AccessToken == "" {
		t.Fatalf("Keycloak admin token: %d", r.status)
	}
	return tk.AccessToken
}

// join: sign up, see the verify-email screen without a session, verify,
// sign in again: a session.
func (e *accountsE2E) join(t *testing.T, p *person, first string) *http.Cookie {
	t.Helper()
	r := e.signUp(t, p, first)
	if r.status != 303 || r.header.Get("Location") != "/?signin=verify-email" || cookieFrom(r, sessionCookieName) != nil {
		t.Fatalf("unverified sign-up: %d %q (want 303 to /?signin=verify-email, no session)", r.status, r.header.Get("Location"))
	}
	e.verifyEmail(t, p)
	r = e.signInAgain(t, p)
	sc := cookieFrom(r, sessionCookieName)
	if r.status != 303 || r.header.Get("Location") != "/" || sc == nil {
		t.Fatalf("verified sign-in for %s: %d %q %s", first, r.status, r.header.Get("Location"), r.body)
	}
	checkGatewayCookie(t, sc, int((12 * time.Hour).Seconds()))
	return sc
}

func (e *accountsE2E) session(t *testing.T, sc *http.Cookie) (int, sessionInfo) {
	t.Helper()
	r := e.do(t, "GET", e.url+"/auth/session", nil, "", sc)
	var s sessionInfo
	_ = json.Unmarshal([]byte(r.body), &s)
	return r.status, s
}

func (e *accountsE2E) api(t *testing.T, method, path string, sc *http.Cookie, body any) e2eResp {
	t.Helper()
	h := map[string]string{"Origin": e.url}
	b := ""
	if body != nil {
		raw, _ := json.Marshal(body)
		b, h["Content-Type"] = string(raw), "application/json"
	}
	return e.do(t, method, e.url+path, h, b, sc)
}

func (e *accountsE2E) userID(t *testing.T, subject, tenant string) string {
	t.Helper()
	var id string
	if err := e.db.QueryRow(context.Background(), `SELECT id::text FROM users WHERE sso_subject = $1 AND tenant_id = $2::uuid`, subject, tenant).Scan(&id); err != nil {
		t.Fatalf("users row of the subject: %v", err)
	}
	return id
}

// until polls f every second for at most d.
func until(d time.Duration, f func() bool) bool {
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(time.Second) {
		if f() {
			return true
		}
	}
	return f()
}

// T34: the whole account life cycle on the real stack.
func TestAccountsE2E_SignUpInviteRoleRemove(t *testing.T) {
	e := setupAccountsE2E(t)
	ctx := context.Background()

	// 1. Sign-up: unverified first (no session), then a new workspace as owner.
	owner := e.newPerson("owner")
	osc := e.join(t, owner, "Olive")
	st, os1 := e.session(t, osc)
	if st != 200 || os1.Role != "owner" || !tenantUUID.MatchString(os1.TenantID) {
		t.Fatalf("owner session: %d %+v", st, os1)
	}
	var tname string
	if err := e.db.QueryRow(ctx, `SELECT name FROM tenants WHERE id = $1::uuid`, os1.TenantID).Scan(&tname); err != nil || tname != "Olive Tester's workspace" {
		t.Fatalf("workspace: %q %v", tname, err)
	}
	ownerID := e.userID(t, os1.Subject, os1.TenantID)

	// 2. The owner invites a viewer through the gateway.
	viewer := e.newPerson("viewer")
	r := e.api(t, "POST", "/v1/users/invite", osc, map[string]any{"email": viewer.email, "role": "viewer"})
	var invited struct{ ID, Role, Status, Email string }
	_ = json.Unmarshal([]byte(r.body), &invited)
	if r.status != 201 || invited.Status != "invited" || invited.Role != "viewer" || invited.Email != viewer.email {
		t.Fatalf("invite: %d %s", r.status, r.body)
	}
	if r := e.api(t, "POST", "/v1/users/invite", osc, map[string]any{"email": viewer.email, "role": "admin"}); r.status != 409 {
		t.Fatalf("duplicate invite: %d", r.status)
	}

	// 3. The invited person signs up with that e-mail and joins as viewer.
	vsc := e.join(t, viewer, "Vic")
	st, vs := e.session(t, vsc)
	if st != 200 || vs.TenantID != os1.TenantID || vs.Role != "viewer" {
		t.Fatalf("viewer session: %d %+v", st, vs)
	}
	if e.userID(t, vs.Subject, os1.TenantID) != invited.ID {
		t.Fatal("the invite was not linked to the person")
	}
	// a viewer cannot manage users (the gateway refuses first)
	if r := e.api(t, "POST", "/v1/users/invite", vsc, map[string]any{"email": "x-" + e.run + "@example.test", "role": "owner"}); r.status != 403 || r.upstream() {
		t.Fatalf("viewer invites: %d upstream %v", r.status, r.upstream())
	}

	// 4. Role change: the viewer's session carries the new role after its next refresh.
	if r := e.api(t, "PATCH", "/v1/users/"+invited.ID+"/role", osc, map[string]any{"role": "ml_engineer"}); r.status != 200 || !strings.Contains(r.body, `"status":"active"`) {
		t.Fatalf("role change: %d %s", r.status, r.body)
	}
	if !until(e.wait, func() bool { _, s := e.session(t, vsc); return s.Role == "ml_engineer" }) {
		t.Fatalf("the viewer's session did not get the new role within %s", e.wait)
	}

	// 5. The last owner can be neither demoted nor removed.
	if r := e.api(t, "PATCH", "/v1/users/"+ownerID+"/role", osc, map[string]any{"role": "viewer"}); r.status != 409 {
		t.Fatalf("last owner demoted: %d", r.status)
	}
	if r := e.api(t, "DELETE", "/v1/users/"+ownerID, osc, nil); r.status != 409 {
		t.Fatalf("last owner removed: %d", r.status)
	}

	// 6. Another workspace's owner can neither see nor change these users; a
	//    cross-site request is refused by the gateway.
	other := e.newPerson("other")
	xsc := e.join(t, other, "Otto")
	if _, xs := e.session(t, xsc); xs.TenantID == os1.TenantID || xs.Role != "owner" {
		t.Fatalf("other workspace: %+v", xs)
	}
	if r := e.api(t, "PATCH", "/v1/users/"+invited.ID+"/role", xsc, map[string]any{"role": "owner"}); r.status != 404 {
		t.Fatalf("other tenant's role change: %d %s", r.status, r.body)
	}
	if r := e.api(t, "DELETE", "/v1/users/"+invited.ID, xsc, nil); r.status != 404 {
		t.Fatalf("other tenant's delete: %d", r.status)
	}
	if r := e.do(t, "DELETE", e.url+"/v1/users/"+invited.ID, map[string]string{"Origin": "https://evil.example"}, "", osc); r.status != 403 || r.upstream() {
		t.Fatalf("cross-site delete: %d", r.status)
	}

	// 7. Removal: 204, the person's session ends at its next refresh; the
	//    audit trail holds three user events without the e-mail.
	if r := e.api(t, "DELETE", "/v1/users/"+invited.ID, osc, nil); r.status != 204 {
		t.Fatalf("remove: %d %s", r.status, r.body)
	}
	if !until(e.wait, func() bool { st, _ := e.session(t, vsc); return st == 401 }) {
		t.Fatalf("the removed person's session did not end within %s", e.wait)
	}
	var n int
	var leaked bool
	if err := e.db.QueryRow(ctx, `SELECT count(*), coalesce(bool_or(convert_from(payload, 'UTF8') LIKE '%example.test%'), false) FROM audit_outbox
		WHERE tenant_id = $1::uuid AND resource_type = 'user' AND resource_id = $2`, os1.TenantID, invited.ID).Scan(&n, &leaked); err != nil || n != 3 || leaked {
		t.Fatalf("audit: %d events, e-mail in payload %v (%v)", n, leaked, err)
	}
	// the owner is unaffected
	if st, s := e.session(t, osc); st != 200 || s.Role != "owner" {
		t.Fatalf("owner after the removal: %d %+v", st, s)
	}
}
