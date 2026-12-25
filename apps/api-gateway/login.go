package main

// Browser login (Task 24, ADR-0014; owner decisions L1–L5): the OIDC
// authorization-code flow with PKCE (S256), `state` and `nonce`, ending in
// a server-side session (session.go). Envoy routes /auth/* here:
//
//	GET  /auth/login     redirect to the provider; state, nonce and the PKCE
//	                     verifier travel in a sealed, short-lived cookie
//	GET  /auth/register  the same, but the provider opens its sign-up form
//	                     (Task 39E, ADR-0033: OpenID Connect prompt=create)
//	GET  /auth/callback  check state, exchange the code with the verifier,
//	                     verify the ID token (issuer, audience, nonce) and
//	                     the access token (the gateway's own OIDC checks:
//	                     tenant and role claims, active tenant), create the
//	                     session, set the session cookie, redirect to /
//	GET  /auth/session   who is signed in (no token is ever returned)
//	GET  /auth/operator/health  the Health page, for the operator (operator.go)
//	POST /auth/logout    same-origin only; delete the session, revoke the
//	                     refresh token, return the provider's end-session URL
//
// No token, code or session ID is ever logged.

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

const (
	loginCookieTTL = 10 * time.Minute
	// refreshWait bounds how long a request waits for another request's
	// refresh of the same session.
	refreshWait = 5 * time.Second
)

// loginFlow holds the provider and client settings and the session store.
type loginFlow struct {
	oauth         *oauth2.Config
	idVerifier    *oidc.IDTokenVerifier
	revokeURL     string
	endSessionURL string
	publicOrigin  string
	clientID      string
	clientSecret  string
	// access checks an access token exactly as a bearer token is checked
	// (the gateway's OIDC authenticator, tenant-guarded in main.go).
	access  authmiddleware.Authenticator
	store   *sessionStore
	keys    *keyring
	margin  time.Duration
	absTTL  time.Duration
	now     func() time.Time
	httpc   *http.Client
	refresh func(ctx context.Context, refreshToken string) (*oauth2.Token, error) // tests may replace
	// accounts is the Task 34 sign-in lookup (nil: off, Task 24 behaviour).
	accounts *accountsClient
	// operator is the Task 42 Health page (nil: off).
	operator *operatorPage
}

// providerMetadata is the part of the discovery document go-oidc does not
// expose as fields.
type providerMetadata struct {
	Revocation string `json:"revocation_endpoint"`
	EndSession string `json:"end_session_endpoint"`
}

func newLoginFlow(ctx context.Context, lc loginConfig, issuer string, access authmiddleware.Authenticator, store *sessionStore, httpc *http.Client) (*loginFlow, error) {
	ctx = oidc.ClientContext(ctx, httpc)
	provider, err := oidc.NewProvider(ctx, issuer)
	if err != nil {
		return nil, err
	}
	var meta providerMetadata
	if err := provider.Claims(&meta); err != nil {
		return nil, err
	}
	l := &loginFlow{
		oauth: &oauth2.Config{
			ClientID:     lc.ClientID,
			ClientSecret: lc.ClientSecret,
			Endpoint:     provider.Endpoint(),
			RedirectURL:  lc.PublicOrigin + "/auth/callback",
			Scopes:       lc.Scopes,
		},
		idVerifier:    provider.Verifier(&oidc.Config{ClientID: lc.ClientID}),
		revokeURL:     meta.Revocation,
		endSessionURL: meta.EndSession,
		publicOrigin:  lc.PublicOrigin,
		clientID:      lc.ClientID,
		clientSecret:  lc.ClientSecret,
		access:        access,
		store:         store,
		keys:          store.keys,
		margin:        lc.RefreshMargin,
		absTTL:        store.absolute,
		now:           store.now,
		httpc:         httpc,
		accounts:      newAccountsClient(lc),
		operator:      newOperatorPage(lc),
	}
	l.refresh = l.refreshWithProvider
	return l, nil
}

func (l *loginFlow) ctx(r *http.Request) context.Context {
	return context.WithValue(r.Context(), oauth2.HTTPClient, l.httpc)
}

func (l *loginFlow) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	switch r.URL.Path {
	case "/auth/login":
		l.start(w, r)
	case "/auth/register":
		l.start(w, r, oauth2.SetAuthURLParam("prompt", "create"))
	case "/auth/callback":
		l.callback(w, r)
	case "/auth/session":
		l.session(w, r)
	case "/auth/logout":
		l.logout(w, r)
	case "/auth/operator/health":
		l.health(w, r)
	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

// loginState travels in the sealed sign-in cookie.
type loginState struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Expires  int64  `json:"e"`
}

var loginAAD = []byte("fddp-login-v1")

// start sends the browser to the provider; extra are more parameters of the
// authorization request.
func (l *loginFlow) start(w http.ResponseWriter, r *http.Request, extra ...oauth2.AuthCodeOption) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	state, err1 := randomToken()
	nonce, err2 := randomToken()
	if err1 != nil || err2 != nil {
		writeError(w, http.StatusServiceUnavailable, "sign-in unavailable")
		return
	}
	st := loginState{State: state, Nonce: nonce, Verifier: oauth2.GenerateVerifier(), Expires: l.now().Add(loginCookieTTL).Unix()}
	pt, _ := json.Marshal(st)
	sealed, err := l.keys.seal(pt, loginAAD)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "sign-in unavailable")
		return
	}
	setCookie(w, loginCookieName, sealed, int(loginCookieTTL/time.Second))
	opts := append([]oauth2.AuthCodeOption{oidc.Nonce(nonce), oauth2.S256ChallengeOption(st.Verifier)}, extra...)
	http.Redirect(w, r, l.oauth.AuthCodeURL(state, opts...), http.StatusFound)
}

func (l *loginFlow) callback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	st, ok := l.readLoginState(r)
	clearCookie(w, loginCookieName) // one use, whatever happens next
	if !ok {
		writeError(w, http.StatusBadRequest, "sign-in expired or not started here; start again")
		return
	}
	q := r.URL.Query()
	if q.Get("error") != "" {
		writeError(w, http.StatusUnauthorized, "sign-in failed")
		return
	}
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(st.State)) != 1 || q.Get("code") == "" {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	ctx := l.ctx(r)
	tok, err := l.oauth.Exchange(ctx, q.Get("code"), oauth2.VerifierOption(st.Verifier))
	if err != nil {
		log.Printf("api-gateway: sign-in: code exchange refused by the provider")
		writeError(w, http.StatusUnauthorized, "sign-in failed")
		return
	}
	rawID, _ := tok.Extra("id_token").(string)
	idt, err := l.idVerifier.Verify(ctx, rawID)
	if err != nil || subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(st.Nonce)) != 1 {
		log.Printf("api-gateway: sign-in: ID token refused (signature, issuer, audience, expiry or nonce)")
		writeError(w, http.StatusUnauthorized, "sign-in failed")
		return
	}
	if l.accounts != nil {
		var ok bool
		if tok, rawID, ok = l.membership(ctx, w, r, idt, tok, rawID); !ok {
			return
		}
	}
	p, err := l.checkAccess(r.Context(), tok.AccessToken)
	if err != nil || p.Subject != idt.Subject {
		log.Printf("api-gateway: sign-in: access token refused (claims, tenant or subject)")
		writeError(w, http.StatusForbidden, "this account cannot use the platform")
		return
	}
	if old, ok := sessionCookie(r); ok {
		_ = l.store.delete(r.Context(), old) // never keep a pre-login session (no fixation)
	}
	id, err := l.store.create(r.Context(), sessionData{
		Subject: p.Subject, TenantID: p.TenantID, Role: p.Role, Email: verifiedEmail(idt),
		Access: tok.AccessToken, Refresh: tok.RefreshToken, IDToken: rawID,
		AccessExp: l.accessExpiry(tok), Created: l.now(),
	})
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "session store unavailable")
		return
	}
	setCookie(w, sessionCookieName, id, int(l.absTTL/time.Second))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// verifiedEmail is "" unless the provider says that the address is the
// person's own.
func verifiedEmail(idt *oidc.IDToken) string {
	var c idClaims
	if err := idt.Claims(&c); err != nil || !c.EmailVerified {
		return ""
	}
	return c.Email
}

// membership runs the Task 34 sign-in lookup. A person whose e-mail is not
// verified, or who has no active membership, is sent back to the
// dashboard's sign-in screen with the reason (no session). When the access
// token's tenant or role differs from the lookup's answer (the attributes
// were just set), the token is refreshed once.
func (l *loginFlow) membership(ctx context.Context, w http.ResponseWriter, r *http.Request, idt *oidc.IDToken,
	tok *oauth2.Token, rawID string) (*oauth2.Token, string, bool) {
	var c idClaims
	if err := idt.Claims(&c); err != nil {
		writeError(w, http.StatusUnauthorized, "sign-in failed")
		return nil, "", false
	}
	m, err := l.accounts.signIn(r.Context(), idt.Subject, c)
	switch {
	case errors.Is(err, errAccountsUnverified):
		log.Printf("api-gateway: sign-in: e-mail not verified")
		http.Redirect(w, r, "/?signin=verify-email", http.StatusSeeOther)
		return nil, "", false
	case errors.Is(err, errAccountsNoAccess):
		log.Printf("api-gateway: sign-in: no active membership")
		http.Redirect(w, r, "/?signin=no-access", http.StatusSeeOther)
		return nil, "", false
	case err != nil:
		log.Printf("api-gateway: sign-in: %v", err)
		writeError(w, http.StatusServiceUnavailable, "sign-in unavailable")
		return nil, "", false
	}
	if m.Created {
		log.Printf("api-gateway: sign-in: new workspace")
	}
	if p, err := l.checkAccess(r.Context(), tok.AccessToken); err == nil && p.TenantID == m.TenantID && p.Role == m.Role {
		return tok, rawID, true
	}
	nt, err := l.refresh(ctx, tok.RefreshToken)
	if err != nil {
		log.Printf("api-gateway: sign-in: refresh for the membership refused by the provider")
		writeError(w, http.StatusServiceUnavailable, "sign-in unavailable")
		return nil, "", false
	}
	if nt.RefreshToken == "" {
		nt.RefreshToken = tok.RefreshToken
	}
	if raw, ok := nt.Extra("id_token").(string); ok && raw != "" {
		rawID = raw
	}
	p, err := l.checkAccess(r.Context(), nt.AccessToken)
	if err != nil || p.TenantID != m.TenantID || p.Role != m.Role {
		log.Printf("api-gateway: sign-in: the refreshed token does not carry the membership")
		writeError(w, http.StatusForbidden, "this account cannot use the platform")
		return nil, "", false
	}
	log.Printf("api-gateway: sign-in: token refreshed for the membership")
	return nt, rawID, true
}

func (l *loginFlow) readLoginState(r *http.Request) (loginState, bool) {
	var st loginState
	c, err := r.Cookie(loginCookieName)
	if err != nil {
		return st, false
	}
	pt, err := l.keys.open(c.Value, loginAAD)
	if err != nil || json.Unmarshal(pt, &st) != nil || st.State == "" || st.Verifier == "" {
		return st, false
	}
	return st, l.now().Unix() < st.Expires
}

// sessionInfo is what the dashboard may know about the signed-in user.
type sessionInfo struct {
	Subject   string    `json:"subject"`
	TenantID  string    `json:"tenant_id"`
	Role      string    `json:"role"`
	ExpiresAt time.Time `json:"expires_at"`
	Operator  bool      `json:"operator,omitempty"` // may open the Health page (Task 42)
}

func (l *loginFlow) session(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id, ok := sessionCookie(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "not signed in")
		return
	}
	d, err := l.current(l.ctx(r), id)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "not signed in")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(sessionInfo{Subject: d.Subject, TenantID: d.TenantID, Role: d.Role, ExpiresAt: d.Created.Add(l.absTTL).UTC(), Operator: l.operator.is(d)})
}

func (l *loginFlow) logout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !sameOrigin(r, l.publicOrigin) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	idHint := ""
	if id, ok := sessionCookie(r); ok {
		if d, err := l.store.load(r.Context(), id); err == nil {
			idHint = d.IDToken
			l.revoke(l.ctx(r), d.Refresh)
		}
		_ = l.store.delete(r.Context(), id)
	}
	clearCookie(w, sessionCookieName)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"logout_url": l.logoutURL(idHint)})
}

// logoutURL is the provider's RP-initiated logout (end-session) URL, or the
// site root when the provider has none.
func (l *loginFlow) logoutURL(idHint string) string {
	if l.endSessionURL == "" {
		return l.publicOrigin + "/"
	}
	v := url.Values{"client_id": {l.clientID}, "post_logout_redirect_uri": {l.publicOrigin + "/"}}
	if idHint != "" {
		v.Set("id_token_hint", idHint)
	}
	sep := "?"
	if strings.Contains(l.endSessionURL, "?") {
		sep = "&"
	}
	return l.endSessionURL + sep + v.Encode()
}

// revoke asks the provider to revoke the refresh token (RFC 7009); best
// effort: the session is deleted here either way.
func (l *loginFlow) revoke(ctx context.Context, refreshToken string) {
	if l.revokeURL == "" || refreshToken == "" {
		return
	}
	form := url.Values{"token": {refreshToken}, "token_type_hint": {"refresh_token"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.revokeURL, strings.NewReader(form.Encode()))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(l.clientID), url.QueryEscape(l.clientSecret))
	resp, err := l.httpc.Do(req)
	if err != nil {
		log.Printf("api-gateway: sign-out: refresh-token revocation failed (provider unreachable)")
		return
	}
	resp.Body.Close()
	log.Printf("api-gateway: sign-out: refresh token revoked (provider answered %d)", resp.StatusCode)
}

// current returns the session's data with an access token that is valid
// for at least the refresh margin, refreshing it when needed. Only one
// request per session refreshes at a time; the others wait for its result.
func (l *loginFlow) current(ctx context.Context, id string) (*sessionData, error) {
	d, err := l.store.load(ctx, id)
	if err != nil {
		return nil, err
	}
	if l.fresh(d) {
		return d, nil
	}
	deadline := l.now().Add(refreshWait)
	for {
		token, ok, err := l.store.lock(ctx, id)
		if err != nil {
			return nil, err
		}
		if ok {
			defer l.store.unlock(context.WithoutCancel(ctx), id, token)
			d, err = l.store.load(ctx, id) // another request may have refreshed meanwhile
			if err != nil || l.fresh(d) {
				return d, err
			}
			nd, err := l.refreshSession(ctx, d)
			if err != nil {
				// Refresh refused (revoked, rotated elsewhere, expired at the
				// provider): the session is over.
				_ = l.store.delete(ctx, id)
				return nil, errNoSession
			}
			if err := l.store.save(ctx, id, *nd); err != nil {
				return nil, errNoSession
			}
			return nd, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		if d2, err := l.store.load(ctx, id); err != nil {
			return nil, err
		} else if l.fresh(d2) {
			return d2, nil
		}
		if l.now().After(deadline) {
			if l.now().Before(d.AccessExp) {
				return d, nil // still valid, just inside the margin
			}
			return nil, errNoSession
		}
	}
}

func (l *loginFlow) fresh(d *sessionData) bool {
	return l.now().Add(l.margin).Before(d.AccessExp)
}

func (l *loginFlow) refreshWithProvider(ctx context.Context, refreshToken string) (*oauth2.Token, error) {
	ctx = context.WithValue(ctx, oauth2.HTTPClient, l.httpc)
	return l.oauth.TokenSource(ctx, &oauth2.Token{RefreshToken: refreshToken}).Token()
}

// refreshSession uses the refresh token (the provider rotates it) and
// checks the new access token like a sign-in; the principal's tenant and
// role follow the new token.
func (l *loginFlow) refreshSession(ctx context.Context, d *sessionData) (*sessionData, error) {
	if d.Refresh == "" {
		return nil, errNoSession
	}
	tok, err := l.refresh(ctx, d.Refresh)
	if err != nil {
		log.Printf("api-gateway: session refresh refused by the provider")
		return nil, err
	}
	p, err := l.checkAccess(ctx, tok.AccessToken)
	if err != nil || p.Subject != d.Subject {
		log.Printf("api-gateway: session refresh: new access token refused (claims, tenant or subject)")
		return nil, errNoSession
	}
	nd := *d
	nd.TenantID, nd.Role = p.TenantID, p.Role
	nd.Access, nd.AccessExp = tok.AccessToken, l.accessExpiry(tok)
	if tok.RefreshToken != "" {
		nd.Refresh = tok.RefreshToken
	}
	if raw, ok := tok.Extra("id_token").(string); ok && raw != "" {
		nd.IDToken = raw
	}
	log.Printf("api-gateway: session refreshed")
	return &nd, nil
}

// checkAccess runs the gateway's bearer-token checks on an access token.
func (l *loginFlow) checkAccess(ctx context.Context, accessToken string) (*authmiddleware.Principal, error) {
	if accessToken == "" {
		return nil, errNoSession
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://gateway.internal/", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(headerAuthorization, "Bearer "+accessToken)
	p, err := l.access.Authenticate(req)
	if err != nil {
		return nil, err
	}
	if p == nil || p.TenantID == "" || p.AuthMethod != authMethodOIDC {
		return nil, errNoSession
	}
	return p, nil
}

// accessExpiry is the token's expiry from the token response, else from
// its (already verified) exp claim, else one margin from now.
func (l *loginFlow) accessExpiry(tok *oauth2.Token) time.Time {
	if !tok.Expiry.IsZero() {
		return tok.Expiry
	}
	parts := strings.Split(tok.AccessToken, ".")
	if len(parts) == 3 {
		if b, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
			var c struct {
				Exp int64 `json:"exp"`
			}
			if json.Unmarshal(b, &c) == nil && c.Exp > 0 {
				return time.Unix(c.Exp, 0)
			}
		}
	}
	return l.now().Add(l.margin)
}

// sessionCookie returns the session ID when exactly one session cookie is
// present (a repeated cookie is treated as none: never guess).
func sessionCookie(r *http.Request) (string, bool) {
	var vals []string
	for _, c := range r.Cookies() {
		if c.Name == sessionCookieName {
			vals = append(vals, c.Value)
		}
	}
	if len(vals) != 1 || vals[0] == "" {
		return "", len(vals) > 1
	}
	return vals[0], true
}

// sameOrigin is the CSRF rule for unsafe methods with the session cookie
// (owner decision L4): Origin must equal the public origin; without Origin,
// Sec-Fetch-Site must be same-origin.
func sameOrigin(r *http.Request, publicOrigin string) bool {
	if o := r.Header.Get("Origin"); o != "" {
		return o == publicOrigin
	}
	return r.Header.Get("Sec-Fetch-Site") == "same-origin"
}

func unsafeMethod(m string) bool {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

// setCookie: every gateway cookie is __Host- (Secure, Path=/, no Domain),
// HttpOnly and SameSite=Lax (owner decision L4).
func setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
}

func clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
}
