package main

// Browser-login end-to-end suite (Task 24, ADR-0014): real Envoy, this auth
// service with browser login on, a real Keycloak (pinned by digest in the
// harness; realm set up per run), the model registry and the query service,
// PostgreSQL, TimescaleDB and Redis. It signs in through Keycloak's own
// sign-in form like a browser, handling cookies by hand so their attributes
// are checked rather than enforced by a cookie jar. It runs only when the
// harness has started everything (LOGIN_E2E_URL set); otherwise every test
// skips. Environment:
//
//	LOGIN_E2E_URL             Envoy's listener = the PUBLIC_ORIGIN
//	LOGIN_E2E_KEYCLOAK        Keycloak's base URL; LOGIN_E2E_REALM its realm
//	LOGIN_E2E_ADMIN_PASSWORD  Keycloak's throw-away admin (user "admin")
//	LOGIN_E2E_USERS           role=user:password,... (viewer, ml_engineer,
//	                          logout (a viewer), norole)
//	LOGIN_E2E_TENANT          the tenant every user belongs to
//	LOGIN_E2E_FRESH           how long a new access token stays outside the
//	                          refresh margin (token lifetime minus margin)
//	LOGIN_E2E_IDLE            the gateway's SESSION_IDLE_TIMEOUT
//	LOGIN_E2E_AUTH_LOG        the auth service's log file
//	LOGIN_E2E_UPLOAD_ORIGIN   Envoy's UPLOAD_STORAGE_ORIGIN (Task 39E)
//	LOGIN_E2E_SECRETS_OUT     file the suite lists every secret value it saw
//	                          in (session IDs, codes, states, ID-token hints),
//	                          so the harness can prove no log holds one
//	TEST_POSTGRES_OWNER_DSN   fixtures (as the table owner)

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type loginE2E struct {
	url, kc, realm, adminPW, tenant string
	users                           map[string][2]string // role -> user, password
	model, version                  string
	fresh, idle                     time.Duration
	authLog, secretsOut             string
	client                          *http.Client
	mu                              sync.Mutex
}

var le *loginE2E

func setupLoginE2E(t *testing.T) *loginE2E {
	t.Helper()
	u := os.Getenv("LOGIN_E2E_URL")
	if u == "" {
		t.Skip("LOGIN_E2E_URL not set: the browser-login end-to-end suite runs in the harness only")
	}
	if le != nil {
		return le
	}
	e := &loginE2E{url: strings.TrimRight(u, "/"), kc: strings.TrimRight(os.Getenv("LOGIN_E2E_KEYCLOAK"), "/"),
		realm: os.Getenv("LOGIN_E2E_REALM"), adminPW: os.Getenv("LOGIN_E2E_ADMIN_PASSWORD"), tenant: os.Getenv("LOGIN_E2E_TENANT"),
		users: map[string][2]string{}, authLog: os.Getenv("LOGIN_E2E_AUTH_LOG"), secretsOut: os.Getenv("LOGIN_E2E_SECRETS_OUT"),
		client: &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	var err error
	if e.fresh, err = time.ParseDuration(os.Getenv("LOGIN_E2E_FRESH")); err != nil {
		t.Fatalf("LOGIN_E2E_FRESH: %v", err)
	}
	if e.idle, err = time.ParseDuration(os.Getenv("LOGIN_E2E_IDLE")); err != nil {
		t.Fatalf("LOGIN_E2E_IDLE: %v", err)
	}
	for _, kv := range strings.Split(os.Getenv("LOGIN_E2E_USERS"), ",") {
		role, up, ok1 := strings.Cut(kv, "=")
		user, pw, ok2 := strings.Cut(up, ":")
		if ok1 && ok2 {
			e.users[role] = [2]string{user, pw}
		}
	}
	for _, role := range []string{"viewer", "ml_engineer", "logout", "norole"} {
		if e.users[role][0] == "" {
			t.Fatalf("LOGIN_E2E_USERS has no %s user", role)
		}
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, os.Getenv("TEST_POSTGRES_OWNER_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := pool.QueryRow(ctx, `INSERT INTO models (tenant_id, name) VALUES ($1::uuid, 't24-login') RETURNING id::text`, e.tenant).Scan(&e.model); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO model_versions (model_id, tenant_id, version_label, feature_schema, status)
		VALUES ($1::uuid, $2::uuid, 'v1', '{"x":"number"}', 'active') RETURNING id::text`, e.model, e.tenant).Scan(&e.version); err != nil {
		t.Fatal(err)
	}
	le = e
	return e
}

// secret records a value no log may contain (the harness greps every log).
func (e *loginE2E) secret(vals ...string) {
	if e.secretsOut == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	f, err := os.OpenFile(e.secretsOut, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	for _, v := range vals {
		if len(v) >= 16 {
			fmt.Fprintln(f, v)
		}
	}
}

type e2eResp struct {
	status  int
	header  http.Header
	cookies []*http.Cookie
	body    string
}

func (r e2eResp) upstream() bool { return r.header.Get(upstreamHeader) != "" }

// do sends one request; cookies are sent by hand (name=value only).
func (e *loginE2E) do(t *testing.T, method, u string, headers map[string]string, body string, cookies ...*http.Cookie) e2eResp {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, u, rd)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, strings.SplitN(u, "?", 2)[0], err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return e2eResp{status: resp.StatusCode, header: resp.Header, cookies: resp.Cookies(), body: string(b)}
}

// kcSession holds Keycloak's own cookies for one browser (sign-in and
// sign-out at the provider).
type kcSession map[string]string

func (e *loginE2E) kcDo(t *testing.T, method, u string, form url.Values, jar kcSession) e2eResp {
	t.Helper()
	var cookies []*http.Cookie
	for k, v := range jar {
		cookies = append(cookies, &http.Cookie{Name: k, Value: v})
	}
	headers := map[string]string{}
	body := ""
	if form != nil {
		headers["Content-Type"] = "application/x-www-form-urlencoded"
		body = form.Encode()
	}
	r := e.do(t, method, u, headers, body, cookies...)
	for _, c := range r.cookies {
		if c.MaxAge < 0 || c.Value == "" {
			delete(jar, c.Name)
		} else {
			jar[c.Name] = c.Value
		}
	}
	return r
}

var formAction = regexp.MustCompile(`(?s)<form[^>]*\baction="([^"]*login-actions/authenticate[^"]*)"`)

func cookieFrom(r e2eResp, name string) *http.Cookie {
	for _, c := range r.cookies {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// signInParts runs /auth/login and Keycloak's sign-in form and returns the
// sign-in cookie and the callback URL (not yet visited).
func (e *loginE2E) signInParts(t *testing.T, role string, jar kcSession) (*http.Cookie, string) {
	t.Helper()
	start := e.do(t, "GET", e.url+"/auth/login", nil, "")
	lc := cookieFrom(start, loginCookieName)
	if start.status != 302 || lc == nil {
		t.Fatalf("/auth/login: %d, sign-in cookie set: %v", start.status, lc != nil)
	}
	checkGatewayCookie(t, lc, 600)
	authURL := start.header.Get("Location")
	if !strings.HasPrefix(authURL, e.kc+"/realms/"+e.realm+"/protocol/openid-connect/auth?") {
		t.Fatalf("/auth/login redirects to %q", strings.SplitN(authURL, "?", 2)[0])
	}
	q, _ := url.ParseQuery(strings.SplitN(authURL, "?", 2)[1])
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("nonce") == "" || q.Get("state") == "" {
		t.Fatal("the authorization request lacks PKCE S256, nonce or state")
	}
	page := e.kcDo(t, "GET", authURL, nil, jar)
	m := formAction.FindStringSubmatch(page.body)
	if page.status != 200 || m == nil {
		t.Fatalf("Keycloak sign-in page: %d, form found: %v", page.status, m != nil)
	}
	cred := e.users[role]
	post := e.kcDo(t, "POST", html.UnescapeString(m[1]), url.Values{"username": {cred[0]}, "password": {cred[1]}, "credentialId": {""}}, jar)
	cb := post.header.Get("Location")
	if post.status != 302 || !strings.HasPrefix(cb, e.url+"/auth/callback?") {
		title := regexp.MustCompile(`(?s)<title>(.*?)</title>`).FindStringSubmatch(post.body)
		t.Fatalf("Keycloak sign-in for %s: %d to %q (page %q)", role, post.status, strings.SplitN(cb, "?", 2)[0], title)
	}
	cq, _ := url.ParseQuery(strings.SplitN(cb, "?", 2)[1])
	e.secret(cq.Get("code"), cq.Get("state"))
	return lc, cb
}

// signIn returns the session cookie for a user of the given role.
func (e *loginE2E) signIn(t *testing.T, role string, jar kcSession) *http.Cookie {
	t.Helper()
	lc, cb := e.signInParts(t, role, jar)
	r := e.do(t, "GET", cb, nil, "", lc)
	sc := cookieFrom(r, sessionCookieName)
	if r.status != 303 || r.header.Get("Location") != "/" || sc == nil {
		t.Fatalf("/auth/callback for %s: %d %q %s", role, r.status, r.header.Get("Location"), r.body)
	}
	checkGatewayCookie(t, sc, int((12 * time.Hour).Seconds()))
	e.secret(sc.Value)
	return sc
}

func checkGatewayCookie(t *testing.T, c *http.Cookie, maxAge int) {
	t.Helper()
	if !strings.HasPrefix(c.Name, "__Host-") || c.Path != "/" || c.Domain != "" || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.MaxAge != maxAge {
		t.Errorf("cookie %s: path=%q domain=%q secure=%v httponly=%v samesite=%v maxage=%d (want %d)",
			c.Name, c.Path, c.Domain, c.Secure, c.HttpOnly, c.SameSite, c.MaxAge, maxAge)
	}
}

func (e *loginE2E) driftURL() string {
	return e.url + "/v1/models/" + e.model + "/versions/" + e.version + "/drift?window=24h"
}

func (e *loginE2E) logCount(t *testing.T, line string) int {
	t.Helper()
	b, err := os.ReadFile(e.authLog)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), line)
}

// T24: the dashboard page comes from the same origin, anonymously, with the
// security headers, and its HTML has no inline script or style.
func TestLoginE2E_DashboardServed(t *testing.T) {
	e := setupLoginE2E(t)
	r := e.do(t, "GET", e.url+"/", nil, "")
	if r.status != 200 || !strings.HasPrefix(r.header.Get("Content-Type"), "text/html") || !strings.Contains(r.body, `id="root"`) {
		t.Fatalf("GET /: %d %s", r.status, r.header.Get("Content-Type"))
	}
	csp := r.header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") ||
		!strings.Contains(csp, "connect-src 'self' "+os.Getenv("LOGIN_E2E_UPLOAD_ORIGIN")+";") || // Task 39E
		r.header.Get("X-Content-Type-Options") != "nosniff" || r.header.Get("X-Frame-Options") != "DENY" {
		t.Errorf("security headers: CSP %q, nosniff %q, frame %q", csp, r.header.Get("X-Content-Type-Options"), r.header.Get("X-Frame-Options"))
	}
	if strings.Contains(r.body, "<style") || strings.Contains(r.body, "DEVELOPMENT ONLY") {
		t.Error("the page has an inline style or the development token UI")
	}
	for _, tag := range regexp.MustCompile(`<script[^>]*>`).FindAllString(r.body, -1) {
		if !strings.Contains(tag, "src=") {
			t.Errorf("inline script %q (the policy would block it)", tag)
		}
	}
	if s := e.do(t, "POST", e.url+"/", nil, "x"); s.status != 405 {
		t.Errorf("POST /: %d", s.status)
	}
}

// T24: sign-in through Keycloak; the session; API calls through Envoy reach
// the services with the session's access token, and the services' own
// checks still decide (G3).
func TestLoginE2E_SignInAndUseAPI(t *testing.T) {
	e := setupLoginE2E(t)
	sc := e.signIn(t, "viewer", kcSession{})
	who := e.do(t, "GET", e.url+"/auth/session", nil, "", sc)
	var info map[string]string
	_ = json.Unmarshal([]byte(who.body), &info)
	if who.status != 200 || info["tenant_id"] != e.tenant || info["role"] != "viewer" || info["subject"] == "" {
		t.Fatalf("/auth/session: %d %v", who.status, info)
	}
	if strings.Contains(who.body, "eyJ") {
		t.Error("/auth/session returned a token")
	}
	for _, u := range []string{e.driftURL(), e.url + "/v1/models"} {
		if r := e.do(t, "GET", u, nil, "", sc); r.status != 200 || !r.upstream() {
			t.Errorf("GET %s with the session: %d upstream=%v %s", strings.SplitN(u, "?", 2)[0], r.status, r.upstream(), r.body)
		}
	}
	create := `{"name":"t24-login-created"}`
	if r := e.do(t, "POST", e.url+"/v1/models", map[string]string{"Origin": e.url, "Content-Type": "application/json"}, create, sc); r.status != 403 || r.upstream() {
		t.Errorf("viewer create: %d upstream=%v, want 403 from the gateway", r.status, r.upstream())
	}
	ml := e.signIn(t, "ml_engineer", kcSession{})
	if r := e.do(t, "POST", e.url+"/v1/models", map[string]string{"Content-Type": "application/json"}, create, ml); r.status != 403 || r.upstream() {
		t.Errorf("create without Origin (CSRF rule): %d upstream=%v, want 403", r.status, r.upstream())
	}
	if r := e.do(t, "POST", e.url+"/v1/models", map[string]string{"Origin": e.url, "Content-Type": "application/json"}, create, ml); r.status != 201 || !r.upstream() {
		t.Errorf("ml_engineer create: %d upstream=%v %s, want 201 from the registry", r.status, r.upstream(), r.body)
	}
}

// T24: an account without a tenant or role cannot sign in.
func TestLoginE2E_AccountWithoutRoleRefused(t *testing.T) {
	e := setupLoginE2E(t)
	lc, cb := e.signInParts(t, "norole", kcSession{})
	r := e.do(t, "GET", cb, nil, "", lc)
	if r.status != 403 || cookieFrom(r, sessionCookieName) != nil {
		t.Errorf("callback for an account without tenant/role: %d, session cookie set: %v", r.status, cookieFrom(r, sessionCookieName) != nil)
	}
}

// T24: refused cases: a wrong state, a replayed code, a cookie plus another
// credential, a forged cookie, a cross-site POST.
func TestLoginE2E_Refusals(t *testing.T) {
	e := setupLoginE2E(t)
	lc, cb := e.signInParts(t, "viewer", kcSession{})
	bad := regexp.MustCompile(`state=[^&]*`).ReplaceAllString(cb, "state=wrong-state")
	if r := e.do(t, "GET", bad, nil, "", lc); r.status != 400 {
		t.Errorf("wrong state: %d", r.status)
	}
	if r := e.do(t, "GET", cb, nil, "", lc); r.status != 303 {
		t.Fatalf("first use of the code: %d %s", r.status, r.body)
	}
	if r := e.do(t, "GET", cb, nil, "", lc); r.status != 401 {
		t.Errorf("replayed code: %d, want 401 (the provider refuses it)", r.status)
	}
	sc := e.signIn(t, "viewer", kcSession{})
	for _, c := range []struct {
		name    string
		method  string
		headers map[string]string
		cookie  *http.Cookie
		want    int
	}{
		{"cookie and bearer", "GET", map[string]string{"Authorization": "Bearer x"}, sc, 401},
		{"cookie and API key", "GET", map[string]string{"X-Api-Key": "x"}, sc, 401},
		{"forged session ID", "GET", nil, &http.Cookie{Name: sessionCookieName, Value: strings.Repeat("A", 43)}, 401},
		{"cross-site POST", "POST", map[string]string{"Origin": "https://evil.example", "Content-Type": "application/json"}, sc, 403},
	} {
		u := e.driftURL()
		if c.method == "POST" {
			u = e.url + "/v1/models"
		}
		if r := e.do(t, c.method, u, c.headers, map[bool]string{true: "{}", false: ""}[c.method == "POST"], c.cookie); r.status != c.want || r.upstream() {
			t.Errorf("%s: %d upstream=%v, want %d from the gateway", c.name, r.status, r.upstream(), c.want)
		}
	}
}

// T24: refresh-token rotation in Keycloak refuses a reused refresh token;
// parallel requests on a session whose access token is inside the refresh
// margin all succeed with exactly one refresh.
func TestLoginE2E_RefreshRotationParallel(t *testing.T) {
	e := setupLoginE2E(t)
	sc := e.signIn(t, "viewer", kcSession{})
	before := e.logCount(t, "api-gateway: session refreshed")
	time.Sleep(e.fresh + 2*time.Second)
	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = e.do(t, "GET", e.driftURL(), nil, "", sc).status
		}(i)
	}
	wg.Wait()
	for i, c := range codes {
		if c != 200 {
			t.Errorf("parallel request %d after the token entered the margin: %d", i, c)
		}
	}
	if r := e.do(t, "GET", e.driftURL(), nil, "", sc); r.status != 200 {
		t.Errorf("request after the refresh: %d", r.status)
	}
	if n := e.logCount(t, "api-gateway: session refreshed") - before; n != 1 {
		t.Errorf("refreshes for 8 parallel requests: %d, want 1", n)
	}
}

// T24: sign-out: same-origin POST only; the session is deleted, the refresh
// token revoked, and following the returned URL ends the Keycloak session.
func TestLoginE2E_SignOut(t *testing.T) {
	e := setupLoginE2E(t)
	jar := kcSession{}
	sc := e.signIn(t, "logout", jar)
	if r := e.do(t, "POST", e.url+"/auth/logout", nil, "", sc); r.status != 403 {
		t.Errorf("sign-out without Origin: %d", r.status)
	}
	revokedBefore := e.logCount(t, "sign-out: refresh token revoked (provider answered 200)")
	out := e.do(t, "POST", e.url+"/auth/logout", map[string]string{"Origin": e.url}, "", sc)
	var body map[string]string
	_ = json.Unmarshal([]byte(out.body), &body)
	lu := body["logout_url"]
	if out.status != 200 || !strings.HasPrefix(lu, e.kc+"/realms/"+e.realm+"/protocol/openid-connect/logout?") {
		t.Fatalf("sign-out: %d, logout URL %q", out.status, strings.SplitN(lu, "?", 2)[0])
	}
	if q, _ := url.ParseQuery(strings.SplitN(lu, "?", 2)[1]); q.Get("id_token_hint") != "" {
		e.secret(q.Get("id_token_hint"))
	}
	if n := e.logCount(t, "sign-out: refresh token revoked (provider answered 200)") - revokedBefore; n != 1 {
		t.Errorf("refresh-token revocations logged: %d, want 1", n)
	}
	kc := e.kcDo(t, "GET", lu, nil, jar)
	if kc.status != 302 || kc.header.Get("Location") != e.url+"/" {
		t.Errorf("Keycloak end-session: %d to %q, want a redirect to %s/", kc.status, kc.header.Get("Location"), e.url)
	}
	if n := e.keycloakSessions(t, e.users["logout"][0]); n != 0 {
		t.Errorf("Keycloak sessions of the signed-out user: %d, want 0", n)
	}
	if r := e.do(t, "GET", e.url+"/auth/session", nil, "", sc); r.status != 401 {
		t.Errorf("/auth/session after sign-out: %d", r.status)
	}
	if r := e.do(t, "GET", e.driftURL(), nil, "", sc); r.status != 401 {
		t.Errorf("API call with the old cookie: %d", r.status)
	}
}

func (e *loginE2E) keycloakSessions(t *testing.T, username string) int {
	t.Helper()
	tok := e.do(t, "POST", e.kc+"/realms/master/protocol/openid-connect/token", map[string]string{"Content-Type": "application/x-www-form-urlencoded"},
		url.Values{"grant_type": {"password"}, "client_id": {"admin-cli"}, "username": {"admin"}, "password": {e.adminPW}}.Encode())
	var tr struct {
		AccessToken string `json:"access_token"`
	}
	if tok.status != 200 || json.Unmarshal([]byte(tok.body), &tr) != nil {
		t.Fatalf("Keycloak admin token: %d", tok.status)
	}
	auth := map[string]string{"Authorization": "Bearer " + tr.AccessToken}
	users := e.do(t, "GET", e.kc+"/admin/realms/"+e.realm+"/users?exact=true&username="+url.QueryEscape(username), auth, "")
	var list []struct {
		ID string `json:"id"`
	}
	if users.status != 200 || json.Unmarshal([]byte(users.body), &list) != nil || len(list) != 1 {
		t.Fatalf("Keycloak user lookup: %d", users.status)
	}
	sess := e.do(t, "GET", e.kc+"/admin/realms/"+e.realm+"/users/"+list[0].ID+"/sessions", auth, "")
	var s []json.RawMessage
	if sess.status != 200 || json.Unmarshal([]byte(sess.body), &s) != nil {
		t.Fatalf("Keycloak sessions: %d", sess.status)
	}
	return len(s)
}

// T24: a session unused for longer than the idle timeout is over.
func TestLoginE2E_IdleExpiry(t *testing.T) {
	e := setupLoginE2E(t)
	sc := e.signIn(t, "viewer", kcSession{})
	if r := e.do(t, "GET", e.url+"/auth/session", nil, "", sc); r.status != 200 {
		t.Fatalf("/auth/session: %d", r.status)
	}
	time.Sleep(e.idle + 3*time.Second)
	if r := e.do(t, "GET", e.url+"/auth/session", nil, "", sc); r.status != 401 {
		t.Errorf("after %v idle: %d, want 401", e.idle+3*time.Second, r.status)
	}
	if r := e.do(t, "GET", e.driftURL(), nil, "", sc); r.status != 401 {
		t.Errorf("API call after the idle timeout: %d", r.status)
	}
}

// Task 32 (ADR-0022): the Reprocess jobs view's API through the real
// gateway with a session cookie: an ML engineer lists the version's
// baselines, starts a job, lists it and cancels it; a viewer lists jobs but
// is refused start (403 from the gateway); a cross-site start is refused
// (CSRF, 403 from the gateway).
func TestLoginE2E_ReprocessScreenAPI(t *testing.T) {
	e := setupLoginE2E(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, os.Getenv("TEST_POSTGRES_OWNER_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var ready, pending string
	if err := pool.QueryRow(ctx, `INSERT INTO baselines (model_version_id, tenant_id, type, computed_stats, stats_status)
		VALUES ($1::uuid, $2::uuid, 'static', '{"features":{}}', 'ready') RETURNING id::text`, e.version, e.tenant).Scan(&ready); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO baselines (model_version_id, tenant_id, type) VALUES ($1::uuid, $2::uuid, 'static') RETURNING id::text`,
		e.version, e.tenant).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	vpath := e.url + "/v1/models/" + e.model + "/versions/" + e.version
	same := map[string]string{"Origin": e.url, "Content-Type": "application/json"}
	day := time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02")
	body := `{"baseline_id":"` + ready + `","from":"` + day + `","to":"` + day + `"}`

	ml := e.signIn(t, "ml_engineer", kcSession{})
	r := e.do(t, "GET", vpath+"/baselines?limit=100", nil, "", ml)
	var bl struct {
		Baselines []struct {
			ID          string `json:"id"`
			StatsStatus string `json:"stats_status"`
		} `json:"baselines"`
	}
	_ = json.Unmarshal([]byte(r.body), &bl)
	status := map[string]string{}
	for _, b := range bl.Baselines {
		status[b.ID] = b.StatsStatus
	}
	if r.status != 200 || !r.upstream() || status[ready] != "ready" || status[pending] != "pending" || strings.Contains(r.body, "computed_stats") {
		t.Fatalf("list baselines: %d upstream=%v %s", r.status, r.upstream(), r.body)
	}

	r = e.do(t, "POST", vpath+"/reprocess", same, body, ml)
	var job struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	_ = json.Unmarshal([]byte(r.body), &job)
	if r.status != 202 || !r.upstream() || job.Status != "pending" || job.ID == "" {
		t.Fatalf("start: %d upstream=%v %s", r.status, r.upstream(), r.body)
	}
	if r := e.do(t, "GET", vpath+"/reprocess-jobs?limit=20", nil, "", ml); r.status != 200 || !strings.Contains(r.body, job.ID) {
		t.Fatalf("list jobs: %d %s", r.status, r.body)
	}

	viewer := e.signIn(t, "viewer", kcSession{})
	if r := e.do(t, "GET", vpath+"/reprocess-jobs?limit=20", nil, "", viewer); r.status != 200 || !strings.Contains(r.body, job.ID) {
		t.Errorf("viewer list jobs: %d %s", r.status, r.body)
	}
	if r := e.do(t, "POST", vpath+"/reprocess", same, body, viewer); r.status != 403 || r.upstream() {
		t.Errorf("viewer start: %d upstream=%v, want 403 from the gateway", r.status, r.upstream())
	}
	cross := map[string]string{"Origin": "https://evil.example", "Content-Type": "application/json"}
	if r := e.do(t, "POST", vpath+"/reprocess", cross, body, ml); r.status != 403 || r.upstream() {
		t.Errorf("cross-site start: %d upstream=%v, want 403 from the gateway", r.status, r.upstream())
	}
	if r := e.do(t, "POST", e.url+"/v1/reprocess-jobs/"+job.ID+"/cancel", same, "", ml); r.status != 202 || !r.upstream() || !strings.Contains(r.body, `"cancelled"`) {
		t.Errorf("cancel: %d upstream=%v %s", r.status, r.upstream(), r.body)
	}
}

// Task 33 (ADR-0023): the Alerts view's API through the real gateway with a
// session cookie: an ML engineer lists a seeded alert with its context,
// acknowledges and resolves it; a viewer's acknowledge and a cross-site
// resolve are refused by the gateway (403).
func TestLoginE2E_AlertsInboxAPI(t *testing.T) {
	e := setupLoginE2E(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, os.Getenv("TEST_POSTGRES_OWNER_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var rule, alert string
	if err := pool.QueryRow(ctx, `INSERT INTO alert_rules (model_version_id, tenant_id, feature_name, metric_type, threshold, comparison)
		VALUES ($1::uuid, $2::uuid, 'x', 'psi', 0.2, 'gt') RETURNING id::text`, e.version, e.tenant).Scan(&rule); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO alerts (alert_rule_id, tenant_id, severity, status, last_observed_value, breach_count, threshold_at_trigger, comparison_at_trigger)
		VALUES ($1::uuid, $2::uuid, 'warning', 'new', 0.3, 1, 0.2, 'gt') RETURNING id::text`, rule, e.tenant).Scan(&alert); err != nil {
		t.Fatal(err)
	}
	same := map[string]string{"Origin": e.url, "Content-Type": "application/json"}
	cross := map[string]string{"Origin": "https://evil.example", "Content-Type": "application/json"}
	path := e.url + "/v1/alerts/" + alert

	ml := e.signIn(t, "ml_engineer", kcSession{})
	r := e.do(t, "GET", e.url+"/v1/alerts?model_version_id="+e.version, nil, "", ml)
	if r.status != 200 || !r.upstream() || !strings.Contains(r.body, alert) || !strings.Contains(r.body, `"feature_name":"x"`) {
		t.Fatalf("list alerts: %d upstream=%v %s", r.status, r.upstream(), r.body)
	}
	viewer := e.signIn(t, "viewer", kcSession{})
	if r := e.do(t, "GET", e.url+"/v1/alerts", nil, "", viewer); r.status != 200 || !strings.Contains(r.body, alert) {
		t.Errorf("viewer list: %d %s", r.status, r.body)
	}
	if r := e.do(t, "PATCH", path, same, `{"status":"acknowledged"}`, viewer); r.status != 403 || r.upstream() {
		t.Errorf("viewer acknowledge: %d upstream=%v, want 403 from the gateway", r.status, r.upstream())
	}
	if r := e.do(t, "PATCH", path, same, `{"status":"acknowledged"}`, ml); r.status != 200 || !strings.Contains(r.body, `"status":"acknowledged"`) {
		t.Fatalf("acknowledge: %d %s", r.status, r.body)
	}
	if r := e.do(t, "PATCH", path, cross, `{"status":"resolved"}`, ml); r.status != 403 || r.upstream() {
		t.Errorf("cross-site resolve: %d upstream=%v, want 403 from the gateway", r.status, r.upstream())
	}
	if r := e.do(t, "PATCH", path, same, `{"status":"resolved"}`, ml); r.status != 200 || !strings.Contains(r.body, `"status":"resolved"`) {
		t.Errorf("resolve: %d %s", r.status, r.body)
	}
}

// Task 39D (ADR-0032): the Accuracy view's and the download's API through the
// real gateway with a session cookie: 90 days of daily accuracy in one
// answer, refused at a finer resolution; a viewer prepares, follows and
// downloads the CSV file; a cross-site request is refused by the gateway.
func TestLoginE2E_AccuracyScreenAPI(t *testing.T) {
	e := setupLoginE2E(t)
	ctx := context.Background()
	tsdb, err := pgxpool.New(ctx, os.Getenv("LOGIN_E2E_TSDB_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	defer tsdb.Close()
	today := time.Now().UTC().Truncate(24 * time.Hour)
	first := today.AddDate(0, 0, -89)
	if _, err := tsdb.Exec(ctx, `INSERT INTO drift_metrics_rollups (tenant_id, model_version_id, feature_name, metric_type,
		resolution, window_start, window_end, value, sample_count)
		SELECT $1::uuid, $2::uuid, 'is_fraud', 'accuracy', '1d', d, d + interval '1 day', 0.9, 50
		  FROM generate_series($3::timestamptz, $4::timestamptz, interval '1 day') d`, e.tenant, e.version, first, today); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = tsdb.Exec(context.Background(), `DELETE FROM drift_metrics_rollups WHERE model_version_id = $1::uuid`, e.version)
	}()
	viewer := e.signIn(t, "viewer", kcSession{})
	drift := e.url + "/v1/models/" + e.model + "/versions/" + e.version + "/drift?window=90d&metric_type=accuracy&metric_type=label_count"
	r := e.do(t, "GET", drift+"&resolution=1d", nil, "", viewer)
	var series []struct {
		MetricType string `json:"metric_type"`
		Points     []struct {
			WindowStart time.Time `json:"window_start"`
		} `json:"points"`
	}
	if err := json.Unmarshal([]byte(r.body), &series); r.status != 200 || !r.upstream() || err != nil {
		t.Fatalf("90 days: %d upstream=%v %v", r.status, r.upstream(), err)
	}
	if len(series) != 1 || series[0].MetricType != "accuracy" || len(series[0].Points) != 90 ||
		!series[0].Points[0].WindowStart.Equal(first) || !series[0].Points[89].WindowStart.Equal(today) {
		t.Fatalf("90 days: %s", r.body)
	}
	psi := strings.Replace(drift, "metric_type=accuracy&metric_type=label_count", "metric_type=psi", 1)
	for _, res := range []string{"", "&resolution=5m", "&resolution=1h"} {
		if r := e.do(t, "GET", psi+res, nil, "", viewer); r.status != 400 || !r.upstream() || !strings.Contains(r.body, `"window"`) {
			t.Errorf("90 days%s: %d %s, want 400 on window", res, r.status, r.body)
		}
	}

	export := e.url + "/v1/export/drift"
	body := `{"model_version_id":"` + e.version + `","resolution":"1d","from":"` + first.Format("2006-01-02") + `","to":"` + today.Format("2006-01-02") + `"}`
	if r := e.do(t, "POST", export, map[string]string{"Origin": "https://evil.example", "Content-Type": "application/json"}, body, viewer); r.status != 403 || r.upstream() {
		t.Errorf("cross-site export: %d upstream=%v, want 403 from the gateway", r.status, r.upstream())
	}
	r = e.do(t, "POST", export, map[string]string{"Origin": e.url, "Content-Type": "application/json"}, body, viewer)
	var job struct {
		JobID  string `json:"job_id"`
		Status string `json:"status"`
		Rows   *int   `json:"row_count"`
	}
	if err := json.Unmarshal([]byte(r.body), &job); r.status != 202 || err != nil || job.JobID == "" {
		t.Fatalf("prepare: %d %s", r.status, r.body)
	}
	for end := time.Now().Add(60 * time.Second); job.Status != "completed"; time.Sleep(time.Second) {
		if job.Status == "failed" || time.Now().After(end) {
			t.Fatalf("the export is %s", job.Status)
		}
		r = e.do(t, "GET", export+"/"+job.JobID, nil, "", viewer)
		if err := json.Unmarshal([]byte(r.body), &job); r.status != 200 || err != nil {
			t.Fatalf("follow: %d %s", r.status, r.body)
		}
	}
	r = e.do(t, "GET", export+"/"+job.JobID+"/download", nil, "", viewer)
	lines := strings.Split(strings.TrimSpace(r.body), "\n")
	if r.status != 200 || !strings.HasPrefix(r.header.Get("Content-Type"), "text/csv") || job.Rows == nil || *job.Rows != 90 || len(lines) != 91 {
		t.Fatalf("download: %d %q, %d lines, want a header and 90 rows", r.status, r.header.Get("Content-Type"), len(lines))
	}
	if r := e.do(t, "GET", export+"/"+job.JobID+"/download", nil, ""); r.status != 401 {
		t.Errorf("download without a session: %d, want 401", r.status)
	}
}
