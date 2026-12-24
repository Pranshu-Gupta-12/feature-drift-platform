package main

// Browser login (Task 24, ADR-0014) against an in-process fake OIDC provider:
// real discovery, JWKS, authorization-code exchange with PKCE (S256),
// refresh-token rotation (an old refresh token is refused) and revocation.
// The gateway's real OIDC authenticator checks every access token. The
// JWT-signing code is test-only, as in packages/auth-middleware.

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

const (
	testOrigin       = "https://drift.example.test"
	testClientID     = "fddp-dashboard"
	testClientSecret = "dashboard-client-secret-test-only"
	testAPIAudience  = "fddp-api"
)

func b64u(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func signJWTForTest(t *testing.T, key *rsa.PrivateKey, claims map[string]interface{}) string {
	t.Helper()
	h, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": "k1"})
	c, _ := json.Marshal(claims)
	in := b64u(h) + "." + b64u(c)
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return in + "." + b64u(sig)
}

type fakeCode struct {
	nonce, challenge, redirect string
	sub, tenant, role          string
	used                       bool
}

type fakeGrant struct{ sub, tenant, role string }

type fakeProvider struct {
	t      *testing.T
	srv    *httptest.Server
	key    *rsa.PrivateKey
	issuer string

	mu           sync.Mutex
	codes        map[string]*fakeCode
	refresh      map[string]fakeGrant // only the current refresh token of each grant
	refreshCalls int
	revoked      []string
	issued       []string // every token handed out (access, refresh, ID)
	loginTTL     time.Duration
	refreshTTL   time.Duration
	refreshDelay time.Duration
	badNonce     bool
	// Task 34: attributes set after sign-in (the accounts service) and
	// extra ID-token claims (email, email_verified, name), per subject.
	override map[string]fakeGrant
	idExtra  map[string]map[string]interface{}
}

func newFakeProvider(t *testing.T) *fakeProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	fp := &fakeProvider{t: t, key: key, codes: map[string]*fakeCode{}, refresh: map[string]fakeGrant{},
		loginTTL: 5 * time.Minute, refreshTTL: 5 * time.Minute}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"issuer": fp.issuer, "authorization_endpoint": fp.issuer + "/authorize", "token_endpoint": fp.issuer + "/token",
			"jwks_uri": fp.issuer + "/jwks", "revocation_endpoint": fp.issuer + "/revoke", "end_session_endpoint": fp.issuer + "/logout",
			"response_types_supported": []string{"code"}, "subject_types_supported": []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256",
			"n": b64u(key.PublicKey.N.Bytes()), "e": b64u(big.NewInt(int64(key.PublicKey.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("/token", fp.token)
	mux.HandleFunc("/revoke", func(w http.ResponseWriter, r *http.Request) {
		if !fp.clientAuth(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fp.mu.Lock()
		tok := r.PostFormValue("token")
		fp.revoked = append(fp.revoked, tok)
		delete(fp.refresh, tok)
		fp.mu.Unlock()
	})
	fp.srv = httptest.NewServer(mux)
	fp.issuer = fp.srv.URL
	t.Cleanup(fp.srv.Close)
	return fp
}

func (fp *fakeProvider) clientAuth(r *http.Request) bool {
	id, secret, ok := r.BasicAuth()
	if !ok {
		id, secret = r.PostFormValue("client_id"), r.PostFormValue("client_secret")
	}
	if u, err := url.QueryUnescape(id); err == nil {
		id = u
	}
	if u, err := url.QueryUnescape(secret); err == nil {
		secret = u
	}
	return id == testClientID && secret == testClientSecret
}

func (fp *fakeProvider) fail(w http.ResponseWriter, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
}

func (fp *fakeProvider) token(w http.ResponseWriter, r *http.Request) {
	if !fp.clientAuth(r) {
		fp.fail(w, "invalid_client")
		return
	}
	fp.mu.Lock()
	var g fakeGrant
	var nonce string
	var ttl time.Duration
	switch r.PostFormValue("grant_type") {
	case "authorization_code":
		c := fp.codes[r.PostFormValue("code")]
		sum := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
		if c == nil || c.used || c.redirect != r.PostFormValue("redirect_uri") || b64u(sum[:]) != c.challenge {
			if c != nil {
				c.used = true
			}
			fp.mu.Unlock()
			fp.fail(w, "invalid_grant")
			return
		}
		c.used = true
		g, nonce, ttl = fakeGrant{c.sub, c.tenant, c.role}, c.nonce, fp.loginTTL
		if fp.badNonce {
			nonce = "not-the-nonce"
		}
	case "refresh_token":
		rt := r.PostFormValue("refresh_token")
		cur, ok := fp.refresh[rt]
		if !ok {
			fp.mu.Unlock()
			fp.fail(w, "invalid_grant")
			return
		}
		delete(fp.refresh, rt) // rotation: the old refresh token is spent
		fp.refreshCalls++
		g, ttl = cur, fp.refreshTTL
		delay := fp.refreshDelay
		fp.mu.Unlock()
		time.Sleep(delay)
		fp.mu.Lock()
	default:
		fp.mu.Unlock()
		fp.fail(w, "unsupported_grant_type")
		return
	}
	if o, ok := fp.override[g.sub]; ok {
		g.tenant, g.role = o.tenant, o.role
	}
	now := time.Now()
	access := map[string]interface{}{"iss": fp.issuer, "sub": g.sub, "aud": []string{testAPIAudience, "account"},
		"iat": now.Unix(), "exp": now.Add(ttl).Unix(), "scope": "openid"}
	if g.tenant != "" {
		access["tenant_id"] = g.tenant
	}
	if g.role != "" {
		access["role"] = g.role
	}
	idc := map[string]interface{}{"iss": fp.issuer, "sub": g.sub, "aud": testClientID, "iat": now.Unix(), "exp": now.Add(ttl).Unix()}
	if nonce != "" {
		idc["nonce"] = nonce
	}
	for k, v := range fp.idExtra[g.sub] {
		idc[k] = v
	}
	at, idt := signJWTForTest(fp.t, fp.key, access), signJWTForTest(fp.t, fp.key, idc)
	rt, _ := randomToken()
	rt = "rt-" + rt
	fp.refresh[rt] = g
	fp.issued = append(fp.issued, at, idt, rt)
	fp.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"access_token": at, "token_type": "Bearer",
		"expires_in": int(ttl / time.Second), "refresh_token": rt, "id_token": idt})
}

// authorize stands in for the user signing in at the provider: it checks
// the authorization request and returns a code for it.
func (fp *fakeProvider) authorize(t *testing.T, authURL, sub, tenant, role string) (code, state string) {
	t.Helper()
	u, err := url.Parse(authURL)
	if err != nil || !strings.HasPrefix(authURL, fp.issuer+"/authorize?") {
		t.Fatalf("authorization URL %q", authURL)
	}
	q := u.Query()
	for k, want := range map[string]string{"response_type": "code", "client_id": testClientID,
		"redirect_uri": testOrigin + "/auth/callback", "code_challenge_method": "S256"} {
		if q.Get(k) != want {
			t.Fatalf("authorization request %s=%q, want %q", k, q.Get(k), want)
		}
	}
	if !strings.Contains(" "+q.Get("scope")+" ", " openid ") || len(q.Get("code_challenge")) != 43 || len(q.Get("state")) < 32 || len(q.Get("nonce")) < 32 {
		t.Fatalf("authorization request lacks scope/PKCE/state/nonce: %v", q)
	}
	code, _ = randomToken()
	fp.mu.Lock()
	fp.codes[code] = &fakeCode{nonce: q.Get("nonce"), challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri"), sub: sub, tenant: tenant, role: role}
	fp.mu.Unlock()
	return code, q.Get("state")
}

type allowAll struct{}

func (allowAll) Allow(context.Context, string, string) (limitDecision, error) {
	return limitDecision{Allowed: true}, nil
}

type loginEnv struct {
	fp *fakeProvider
	c  *checker
	h  http.Handler
	lf *loginFlow
	mr *miniredis.Miniredis
}

func newLoginEnv(t *testing.T, margin time.Duration) *loginEnv {
	t.Helper()
	fp := newFakeProvider(t)
	ctx := context.Background()
	oidcAuth, err := authmiddleware.NewOIDCAuthenticator(ctx, authmiddleware.OIDCConfig{
		IssuerURL: fp.issuer, ClientID: testAPIAudience, TenantClaim: "tenant_id", RoleClaim: "role", ScopeClaim: "scope"})
	if err != nil {
		t.Fatal(err)
	}
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { rdb.Close() })
	keys, err := parseKeyring("k1:" + testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	store := &sessionStore{rdb: rdb, keys: keys, idle: 30 * time.Minute, absolute: 12 * time.Hour, now: time.Now}
	lc := loginConfig{ClientID: testClientID, ClientSecret: testClientSecret, PublicOrigin: testOrigin, Scopes: []string{"openid"}, RefreshMargin: margin}
	lf, err := newLoginFlow(ctx, lc, fp.issuer, oidcAuth, store, fp.srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	c := &checker{apiKey: fakeKeys{}, oidc: oidcAuth, rbac: rbacpolicy.MustLoad(), limiter: allowAll{}, login: lf}
	return &loginEnv{fp: fp, c: c, h: newServer(c), lf: lf, mr: mr}
}

func send(t *testing.T, h http.Handler, method, target string, headers map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func cookieNamed(t *testing.T, rec *httptest.ResponseRecorder, name string) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no Set-Cookie %s in %v", name, rec.Header()["Set-Cookie"])
	return nil
}

// assertGatewayCookie: __Host- prefix rules (Secure, Path=/, no Domain),
// HttpOnly and SameSite=Lax (owner decision L4).
func assertGatewayCookie(t *testing.T, c *http.Cookie, maxAge int) {
	t.Helper()
	if !strings.HasPrefix(c.Name, "__Host-") || c.Path != "/" || c.Domain != "" || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.MaxAge != maxAge {
		t.Errorf("cookie %s: path=%q domain=%q secure=%v httponly=%v samesite=%v maxage=%d (want %d)",
			c.Name, c.Path, c.Domain, c.Secure, c.HttpOnly, c.SameSite, c.MaxAge, maxAge)
	}
}

// signIn runs /auth/login → provider → /auth/callback and returns the
// session cookie.
func (e *loginEnv) signIn(t *testing.T, sub, role string, existing ...*http.Cookie) *http.Cookie {
	t.Helper()
	rec := send(t, e.h, "GET", "/auth/login", nil)
	if rec.Code != http.StatusFound {
		t.Fatalf("/auth/login: %d", rec.Code)
	}
	lc := cookieNamed(t, rec, loginCookieName)
	assertGatewayCookie(t, lc, 600)
	code, state := e.fp.authorize(t, rec.Header().Get("Location"), sub, testTenant, role)
	cb := send(t, e.h, "GET", "/auth/callback?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(state), nil, append([]*http.Cookie{lc}, existing...)...)
	if cb.Code != http.StatusSeeOther || cb.Header().Get("Location") != "/" {
		t.Fatalf("/auth/callback: %d %q %s", cb.Code, cb.Header().Get("Location"), cb.Body.String())
	}
	if cleared := cookieNamed(t, cb, loginCookieName); cleared.MaxAge >= 0 {
		t.Error("the sign-in cookie is not cleared at the callback")
	}
	sc := cookieNamed(t, cb, sessionCookieName)
	assertGatewayCookie(t, sc, int((12 * time.Hour).Seconds()))
	return sc
}

func driftPath() string { return "/check/v1/models/m/versions/v/drift" }

// T24: the whole flow: sign-in, who-am-I, and API access through the check,
// where Envoy is told to send the session's access token upstream and drop
// the cookie (the services see a bearer token, G3).
func TestLogin_FullFlow(t *testing.T) {
	e := newLoginEnv(t, 60*time.Second)
	sc := e.signIn(t, "user-ml", "ml_engineer")

	who := send(t, e.h, "GET", "/auth/session", nil, sc)
	var info map[string]interface{}
	if who.Code != 200 || json.Unmarshal(who.Body.Bytes(), &info) != nil {
		t.Fatalf("/auth/session: %d %s", who.Code, who.Body.String())
	}
	if info["subject"] != "user-ml" || info["tenant_id"] != testTenant || info["role"] != "ml_engineer" || info["expires_at"] == nil {
		t.Errorf("/auth/session body %v", info)
	}
	for _, tok := range e.fp.issued {
		if strings.Contains(who.Body.String(), tok) {
			t.Fatal("/auth/session returned a token")
		}
	}
	if who.Header().Get("Cache-Control") != "no-store" {
		t.Error("/auth/session is cacheable")
	}

	read := send(t, e.h, "GET", driftPath(), nil, sc)
	if read.Code != 200 {
		t.Fatalf("drift read with the session: %d %s", read.Code, read.Body.String())
	}
	authz := read.Header().Get("Authorization")
	if !strings.HasPrefix(authz, "Bearer ") || !contains(e.fp.issued, strings.TrimPrefix(authz, "Bearer ")) {
		t.Fatalf("upstream Authorization %q is not the session's access token", authz)
	}
	if read.Header().Get("X-Envoy-Auth-Headers-To-Remove") != "cookie" {
		t.Error("the check does not ask Envoy to drop the cookie")
	}
	create := send(t, e.h, "POST", "/check/v1/models", map[string]string{"Origin": testOrigin}, sc)
	if create.Code != 200 {
		t.Errorf("ml_engineer create with the session: %d", create.Code)
	}

	viewer := e.signIn(t, "user-v", "viewer")
	if r := send(t, e.h, "POST", "/check/v1/models", map[string]string{"Origin": testOrigin}, viewer); r.Code != 403 {
		t.Errorf("viewer create with the session: %d, want 403 (the service's rule)", r.Code)
	}
	if r := send(t, e.h, "GET", driftPath(), nil, viewer); r.Code != 200 {
		t.Errorf("viewer drift read: %d", r.Code)
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// T24: refused callbacks: no sign-in cookie, wrong state, a replayed code,
// a provider error, a wrong nonce, an account without tenant or role.
func TestLogin_CallbackRefusals(t *testing.T) {
	e := newLoginEnv(t, 60*time.Second)
	start := func() (*http.Cookie, string) {
		rec := send(t, e.h, "GET", "/auth/login", nil)
		return cookieNamed(t, rec, loginCookieName), rec.Header().Get("Location")
	}

	lc, loc := start()
	code, state := e.fp.authorize(t, loc, "u1", testTenant, "viewer")
	if r := send(t, e.h, "GET", "/auth/callback?code="+code+"&state="+state, nil); r.Code != 400 {
		t.Errorf("no sign-in cookie: %d", r.Code)
	}
	if r := send(t, e.h, "GET", "/auth/callback?code="+code+"&state=wrong-state", nil, lc); r.Code != 400 {
		t.Errorf("wrong state: %d", r.Code)
	}
	if r := send(t, e.h, "GET", "/auth/callback?code="+code+"&state="+state, nil, lc); r.Code != 303 {
		t.Fatalf("first use of the code: %d", r.Code)
	}
	if r := send(t, e.h, "GET", "/auth/callback?code="+code+"&state="+state, nil, lc); r.Code != 401 {
		t.Errorf("replayed code: %d, want 401", r.Code)
	}

	lc, _ = start()
	if r := send(t, e.h, "GET", "/auth/callback?error=access_denied&state=x", nil, lc); r.Code != 401 {
		t.Errorf("provider error: %d", r.Code)
	}

	e.fp.badNonce = true
	lc, loc = start()
	code, state = e.fp.authorize(t, loc, "u1", testTenant, "viewer")
	if r := send(t, e.h, "GET", "/auth/callback?code="+code+"&state="+state, nil, lc); r.Code != 401 {
		t.Errorf("wrong nonce in the ID token: %d", r.Code)
	}
	e.fp.badNonce = false

	for _, acct := range []struct{ tenant, role string }{{"", "viewer"}, {testTenant, ""}, {testTenant, "superuser"}} {
		lc, loc = start()
		code, state = e.fp.authorize(t, loc, "u2", acct.tenant, acct.role)
		if r := send(t, e.h, "GET", "/auth/callback?code="+code+"&state="+state, nil, lc); r.Code != 403 {
			t.Errorf("account tenant=%q role=%q: %d, want 403", acct.tenant, acct.role, r.Code)
		}
	}
	if len(e.mr.Keys()) != 1 {
		t.Errorf("sessions in Redis: %v, want only the one successful sign-in", e.mr.Keys())
	}
	if r := send(t, e.h, "POST", "/auth/login", nil); r.Code != 405 {
		t.Errorf("POST /auth/login: %d", r.Code)
	}
}

// T39E: "Create account" is the same sign-in, with the provider asked for
// its sign-up form (prompt=create); "Sign in" does not ask for it.
func TestLogin_CreateAccount(t *testing.T) {
	e := newLoginEnv(t, 60*time.Second)
	query := func(path string) (url.Values, *http.Cookie) {
		rec := send(t, e.h, "GET", path, nil)
		u, err := url.Parse(rec.Header().Get("Location"))
		if rec.Code != 302 || err != nil || u.Path != "/authorize" {
			t.Fatalf("%s: %d %q", path, rec.Code, rec.Header().Get("Location"))
		}
		return u.Query(), cookieNamed(t, rec, loginCookieName)
	}
	in, _ := query("/auth/login")
	up, lc := query("/auth/register")
	assertGatewayCookie(t, lc, 600)
	if in.Has("prompt") || len(up["prompt"]) != 1 || up.Get("prompt") != "create" {
		t.Fatalf("prompt: sign in %q, create account %q", in["prompt"], up["prompt"])
	}
	for _, p := range []string{"client_id", "redirect_uri", "scope", "response_type", "code_challenge_method"} {
		if in.Get(p) == "" || in.Get(p) != up.Get(p) {
			t.Errorf("%s differs: %q, %q", p, in.Get(p), up.Get(p))
		}
	}
	for _, p := range []string{"state", "nonce", "code_challenge"} {
		if up.Get(p) == "" || in.Get(p) == up.Get(p) {
			t.Errorf("%s is missing or not fresh", p)
		}
	}
	code, state := e.fp.authorize(t, e.fp.issuer+"/authorize?"+up.Encode(), "new-person", testTenant, "owner")
	cb := send(t, e.h, "GET", "/auth/callback?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(state), nil, lc)
	if cb.Code != 303 || cookieNamed(t, cb, sessionCookieName).Value == "" {
		t.Fatalf("callback after signing up: %d", cb.Code)
	}
	if r := send(t, e.h, "POST", "/auth/register", nil); r.Code != 405 {
		t.Errorf("POST /auth/register: %d", r.Code)
	}
}

// T24: a session cookie present at sign-in is discarded and a new ID issued.
func TestLogin_NoSessionFixation(t *testing.T) {
	e := newLoginEnv(t, 60*time.Second)
	first := e.signIn(t, "u1", "viewer")
	second := e.signIn(t, "u1", "viewer", first)
	if first.Value == second.Value {
		t.Fatal("the session ID did not change at sign-in")
	}
	if r := send(t, e.h, "GET", "/auth/session", nil, first); r.Code != 401 {
		t.Errorf("the pre-login session still works: %d", r.Code)
	}
	if r := send(t, e.h, "GET", "/auth/session", nil, second); r.Code != 200 {
		t.Errorf("the new session: %d", r.Code)
	}
}

// T24: CSRF rule for unsafe methods with the session cookie, exactly one
// credential kind, and the paths that need no credential.
func TestLogin_CSRFAndCredentialRules(t *testing.T) {
	e := newLoginEnv(t, 60*time.Second)
	sc := e.signIn(t, "user-ml", "ml_engineer")
	for _, c := range []struct {
		name    string
		method  string
		path    string
		headers map[string]string
		cookies []*http.Cookie
		want    int
	}{
		{"POST without Origin", "POST", "/check/v1/models", nil, []*http.Cookie{sc}, 403},
		{"POST from another origin", "POST", "/check/v1/models", map[string]string{"Origin": "https://evil.example"}, []*http.Cookie{sc}, 403},
		{"POST cross-site fetch", "POST", "/check/v1/models", map[string]string{"Sec-Fetch-Site": "cross-site"}, []*http.Cookie{sc}, 403},
		{"POST same-origin fetch", "POST", "/check/v1/models", map[string]string{"Sec-Fetch-Site": "same-origin"}, []*http.Cookie{sc}, 200},
		{"GET without Origin", "GET", driftPath(), nil, []*http.Cookie{sc}, 200},
		{"cookie and API key", "GET", driftPath(), map[string]string{headerAPIKey: "key-query:read"}, []*http.Cookie{sc}, 401},
		{"cookie and bearer", "GET", driftPath(), map[string]string{headerAuthorization: "Bearer x"}, []*http.Cookie{sc}, 401},
		{"two session cookies", "GET", driftPath(), nil, []*http.Cookie{sc, {Name: sessionCookieName, Value: sc.Value}}, 401},
		{"forged session ID", "GET", driftPath(), nil, []*http.Cookie{{Name: sessionCookieName, Value: strings.Repeat("A", 43)}}, 401},
		{"no credential on /v1", "GET", driftPath(), nil, nil, 401},
		{"dashboard page, anonymous", "GET", "/check/", nil, nil, 200},
		{"dashboard asset, anonymous", "HEAD", "/check/assets/index-1.js", nil, nil, 200},
		{"POST to the dashboard", "POST", "/check/", nil, nil, 405},
		{"login endpoint, anonymous", "GET", "/check/auth/login", nil, nil, 200},
		{"dashboard path with dot segments", "GET", "/check/assets/../x", nil, nil, 400},
	} {
		if r := send(t, e.h, c.method, c.path, c.headers, c.cookies...); r.Code != c.want {
			t.Errorf("%s: %d, want %d", c.name, r.Code, c.want)
		}
	}
}

// T24: with refresh-token rotation, parallel requests on a session whose
// access token is about to expire cause exactly one refresh, and all use
// the new token.
func TestLogin_RefreshOnceUnderConcurrency(t *testing.T) {
	e := newLoginEnv(t, 60*time.Second)
	e.fp.loginTTL, e.fp.refreshTTL, e.fp.refreshDelay = 30*time.Second, 10*time.Minute, 300*time.Millisecond
	sc := e.signIn(t, "user-v", "viewer")
	first := send(t, e.h, "GET", "/auth/session", nil, sc) // sign-in token: 30 s left, inside the 60 s margin
	if first.Code != 200 {
		t.Fatalf("/auth/session: %d", first.Code)
	}
	e.fp.mu.Lock()
	calls := e.fp.refreshCalls
	e.fp.mu.Unlock()
	if calls != 1 {
		t.Fatalf("refreshes after the first request: %d, want 1", calls)
	}
	// Sign in again (fresh session, short token) and hit it in parallel.
	sc2 := e.signIn(t, "user-v2", "viewer")
	var wg sync.WaitGroup
	results := make([]*httptest.ResponseRecorder, 8)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = send(t, e.h, "GET", driftPath(), nil, sc2)
		}(i)
	}
	wg.Wait()
	e.fp.mu.Lock()
	calls = e.fp.refreshCalls
	e.fp.mu.Unlock()
	if calls != 2 {
		t.Fatalf("refreshes for 8 parallel requests: %d, want exactly 1 more", calls-1)
	}
	want := results[0].Header().Get("Authorization")
	for i, r := range results {
		if r.Code != 200 || r.Header().Get("Authorization") != want {
			t.Errorf("request %d: %d, token same as the others: %v", i, r.Code, r.Header().Get("Authorization") == want)
		}
	}
}

// T24: when the provider refuses the refresh (revoked or rotated
// elsewhere), the session ends.
func TestLogin_RefreshRefusedEndsSession(t *testing.T) {
	e := newLoginEnv(t, 60*time.Second)
	e.fp.loginTTL = 30 * time.Second
	sc := e.signIn(t, "user-v", "viewer")
	e.fp.mu.Lock()
	e.fp.refresh = map[string]fakeGrant{}
	e.fp.mu.Unlock()
	if r := send(t, e.h, "GET", driftPath(), nil, sc); r.Code != 401 {
		t.Fatalf("after a refused refresh: %d", r.Code)
	}
	if len(e.mr.Keys()) != 0 {
		t.Errorf("session not deleted: %v", e.mr.Keys())
	}
}

// T24: sign-out is same-origin POST only; it deletes the session, revokes
// the refresh token and returns the provider's end-session URL.
func TestLogin_Logout(t *testing.T) {
	e := newLoginEnv(t, 60*time.Second)
	sc := e.signIn(t, "user-v", "viewer")
	if r := send(t, e.h, "GET", "/auth/logout", nil, sc); r.Code != 405 {
		t.Errorf("GET /auth/logout: %d", r.Code)
	}
	if r := send(t, e.h, "POST", "/auth/logout", nil, sc); r.Code != 403 {
		t.Errorf("POST /auth/logout without Origin: %d", r.Code)
	}
	if r := send(t, e.h, "POST", "/auth/logout", map[string]string{"Origin": "https://evil.example"}, sc); r.Code != 403 {
		t.Errorf("POST /auth/logout from another origin: %d", r.Code)
	}
	e.fp.mu.Lock()
	var rt string
	for k := range e.fp.refresh {
		rt = k
	}
	e.fp.mu.Unlock()
	out := send(t, e.h, "POST", "/auth/logout", map[string]string{"Origin": testOrigin}, sc)
	if out.Code != 200 {
		t.Fatalf("logout: %d", out.Code)
	}
	var body map[string]string
	_ = json.Unmarshal(out.Body.Bytes(), &body)
	u, err := url.Parse(body["logout_url"])
	if err != nil || !strings.HasPrefix(body["logout_url"], e.fp.issuer+"/logout?") ||
		u.Query().Get("client_id") != testClientID || u.Query().Get("post_logout_redirect_uri") != testOrigin+"/" || u.Query().Get("id_token_hint") == "" {
		t.Errorf("logout_url %q", body["logout_url"])
	}
	if c := cookieNamed(t, out, sessionCookieName); c.MaxAge >= 0 {
		t.Error("the session cookie is not cleared")
	}
	e.fp.mu.Lock()
	revoked := append([]string(nil), e.fp.revoked...)
	e.fp.mu.Unlock()
	if len(revoked) != 1 || revoked[0] != rt {
		t.Errorf("revoked %d tokens; the session's refresh token revoked: %v", len(revoked), len(revoked) == 1 && revoked[0] == rt)
	}
	if r := send(t, e.h, "GET", "/auth/session", nil, sc); r.Code != 401 {
		t.Errorf("/auth/session after sign-out: %d", r.Code)
	}
	if r := send(t, e.h, "GET", driftPath(), nil, sc); r.Code != 401 {
		t.Errorf("API call with the old cookie: %d", r.Code)
	}
}

// T24: no token, code, state or session ID reaches the log, in success or
// failure paths.
func TestLogin_NoSecretsInLogs(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	e := newLoginEnv(t, 60*time.Second)
	e.fp.loginTTL = 30 * time.Second
	sc := e.signIn(t, "user-v", "viewer")
	send(t, e.h, "GET", driftPath(), nil, sc) // refresh
	rec := send(t, e.h, "GET", "/auth/login", nil)
	code, state := e.fp.authorize(t, rec.Header().Get("Location"), "u3", "", "viewer")
	send(t, e.h, "GET", "/auth/callback?code="+code+"&state="+state, nil, cookieNamed(t, rec, loginCookieName)) // refused account
	send(t, e.h, "POST", "/auth/logout", map[string]string{"Origin": testOrigin}, sc)
	logs := buf.String()
	if !strings.Contains(logs, "sign-out: refresh token revoked") {
		t.Errorf("expected sign-out log line, got:\n%s", logs)
	}
	e.fp.mu.Lock()
	secrets := append([]string{sc.Value, code, state}, e.fp.issued...)
	e.fp.mu.Unlock()
	for _, s := range secrets {
		if strings.Contains(logs, s) {
			t.Fatalf("a secret value reached the log")
		}
	}
}

func TestLoginConfig(t *testing.T) {
	for _, k := range []string{"LOGIN_CLIENT_ID", "LOGIN_CLIENT_SECRET", "SESSION_KEYS", "PUBLIC_ORIGIN", "LOGIN_SCOPES",
		"SESSION_IDLE_TIMEOUT", "SESSION_ABSOLUTE_TIMEOUT", "SESSION_REFRESH_MARGIN"} {
		t.Setenv(k, "")
	}
	if l, err := loginFromEnv(); err != nil || l.enabled() {
		t.Fatalf("default: enabled=%v err=%v; want login off", l.enabled(), err)
	}
	t.Setenv("LOGIN_CLIENT_ID", testClientID)
	if _, err := loginFromEnv(); err == nil {
		t.Error("client ID without secret and keys accepted")
	}
	t.Setenv("LOGIN_CLIENT_SECRET", "s")
	t.Setenv("SESSION_KEYS", "k1:"+testKey(t))
	t.Setenv("PUBLIC_ORIGIN", "https://drift.example.test/")
	l, err := loginFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if l.PublicOrigin != "https://drift.example.test" || l.IdleTimeout != 30*time.Minute || l.AbsTimeout != 12*time.Hour ||
		l.RefreshMargin != time.Minute || len(l.Scopes) != 1 || l.Scopes[0] != "openid" {
		t.Errorf("defaults: origin=%q idle=%v abs=%v margin=%v scopes=%v", l.PublicOrigin, l.IdleTimeout, l.AbsTimeout, l.RefreshMargin, l.Scopes)
	}
	t.Setenv("SESSION_IDLE_TIMEOUT", "13h")
	if _, err := loginFromEnv(); err == nil {
		t.Error("idle timeout above the absolute timeout accepted")
	}
	t.Setenv("SESSION_IDLE_TIMEOUT", "")
	for _, bad := range []string{"", "drift.example.test", "ftp://drift.example.test", "https://drift.example.test/app",
		"https://drift.example.test?x=1", "https://u:p@drift.example.test"} {
		if _, err := parseOrigin(bad); err == nil {
			t.Errorf("parseOrigin(%q) accepted", bad)
		}
	}
}

// Without browser login configured, a session cookie is not a credential
// and /auth/* does not exist.
func TestLogin_Disabled(t *testing.T) {
	h := newServer(newTestChecker(nil))
	sc := &http.Cookie{Name: sessionCookieName, Value: strings.Repeat("A", 43)}
	if r := send(t, h, "GET", driftPath(), nil, sc); r.Code != 401 {
		t.Errorf("cookie without login configured: %d", r.Code)
	}
	if r := send(t, h, "GET", driftPath(), user("viewer"), sc); r.Code != 200 {
		t.Errorf("bearer plus an unrelated cookie without login configured: %d", r.Code)
	}
	if r := send(t, h, "GET", "/auth/login", nil); r.Code != 404 {
		t.Errorf("/auth/login without login configured: %d", r.Code)
	}
}
