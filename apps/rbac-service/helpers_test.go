package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

const (
	testInternalToken = "0123456789abcdef0123456789abcdef-internal"
	tenantA           = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	tenantB           = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
)

// ---- fake authenticator: the role comes from the test, the method is OIDC ----

type fakeAuth struct{}

// Authenticate reads "Bearer <tenant>:<role>[:<subject>]" (unit tests only).
func (fakeAuth) Authenticate(r *http.Request) (*authmiddleware.Principal, error) {
	v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return nil, errors.New("no token")
	}
	parts := strings.Split(v, ":")
	if len(parts) < 2 {
		return nil, errors.New("bad token")
	}
	sub := "subject-" + parts[1]
	if len(parts) > 2 {
		sub = parts[2]
	}
	method := "oidc"
	if parts[1] == "apikey" {
		method, parts[1] = "api_key", "owner"
	}
	return &authmiddleware.Principal{TenantID: parts[0], Role: parts[1], Subject: sub, AuthMethod: method}, nil
}

// ---- fake repository (users in memory, same rules as users_pgx.go) ----

type fakeUser struct {
	User
	subject string
}

type fakeRepo struct {
	*fakeTenants
	mu      sync.Mutex
	users   map[string]*fakeUser
	audits  []string
	signIn  func(subject, email string) (*SignInResult, error)
	nextErr error
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{fakeTenants: newFakeTenants(), users: map[string]*fakeUser{}}
}

func (f *fakeRepo) add(tenant, email, role, subject string) string {
	id := fmt.Sprintf("00000000-0000-4000-8000-%012d", len(f.users)+1)
	st := statusInvited
	if subject != "" {
		st = statusActive
	}
	f.users[id] = &fakeUser{User: User{ID: id, TenantID: tenant, Email: email, Role: role, Status: st}, subject: subject}
	return id
}

func (f *fakeRepo) Invite(_ context.Context, p *authmiddleware.Principal, email, role string) (*User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.nextErr != nil {
		return nil, f.nextErr
	}
	for _, u := range f.users {
		if u.TenantID == p.TenantID && u.Email == email {
			return nil, ErrUserExists
		}
	}
	id := f.add(p.TenantID, email, role, "")
	f.audits = append(f.audits, "user.created:"+id)
	u := f.users[id].User
	return &u, nil
}

func (f *fakeRepo) owners(tenant, except string) int {
	n := 0
	for _, u := range f.users {
		if u.TenantID == tenant && u.Role == "owner" && u.ID != except {
			n++
		}
	}
	return n
}

func (f *fakeRepo) UpdateRole(ctx context.Context, p *authmiddleware.Principal, id, role string, sync identitySync) (*User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.users[id]
	if !ok || u.TenantID != p.TenantID {
		return nil, ErrUserNotFound
	}
	if u.Role == role {
		c := u.User
		return &c, nil
	}
	if u.Role == "owner" && f.owners(p.TenantID, id) == 0 {
		return nil, ErrLastOwner
	}
	if u.subject != "" && sync != nil {
		if err := sync(ctx, u.subject); err != nil {
			return nil, err // rolled back: the role is unchanged
		}
	}
	u.Role = role
	f.audits = append(f.audits, "user.role_changed:"+id)
	c := u.User
	return &c, nil
}

func (f *fakeRepo) Delete(ctx context.Context, p *authmiddleware.Principal, id string, sync identitySync) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.users[id]
	if !ok || u.TenantID != p.TenantID {
		return ErrUserNotFound
	}
	if u.Role == "owner" && f.owners(p.TenantID, id) == 0 {
		return ErrLastOwner
	}
	if u.subject != "" && sync != nil {
		if err := sync(ctx, u.subject); err != nil {
			return err
		}
	}
	delete(f.users, id)
	f.audits = append(f.audits, "user.deleted:"+id)
	return nil
}

func (f *fakeRepo) SignIn(_ context.Context, subject, email string, verified bool, _ string) (*SignInResult, error) {
	if !verified {
		return nil, ErrEmailNotVerified
	}
	if f.signIn != nil {
		return f.signIn(subject, email)
	}
	return &SignInResult{UserID: "00000000-0000-4000-8000-000000000099", TenantID: tenantA, Role: "owner", Created: true}, nil
}

// ---- fake identity provider ----

type idpCall struct{ op, subject, tenant, role string }

type fakeIDP struct {
	mu    sync.Mutex
	calls []idpCall
	err   error
}

func (f *fakeIDP) rec(c idpCall) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, c)
	return f.err
}

func (f *fakeIDP) SetMembership(_ context.Context, s, t, r string) error {
	return f.rec(idpCall{"set", s, t, r})
}
func (f *fakeIDP) UpdateRoleIfCurrent(_ context.Context, s, t, r string) error {
	return f.rec(idpCall{"role", s, t, r})
}
func (f *fakeIDP) RevokeIfCurrent(_ context.Context, s, t string) error {
	return f.rec(idpCall{"revoke", s, t, ""})
}

// ---- API env ----

type apiEnv struct {
	repo *fakeRepo
	idp  *fakeIDP
	srv  http.Handler
	logs *logBuf
}

func newAPI(t *testing.T) *apiEnv {
	t.Helper()
	e := &apiEnv{repo: newFakeRepo(), idp: &fakeIDP{}, logs: &logBuf{}}
	h := newHandlers(e.repo, rbacpolicy.MustLoad(), e.idp)
	h.logf = e.logs.logf
	e.srv = newServer(h, fakeAuth{}, testInternalToken)
	return e
}

type response struct {
	code int
	body string
}

func doRequest(t *testing.T, srv http.Handler, method, path, auth string, body any) response {
	t.Helper()
	var rd *bytes.Reader
	switch b := body.(type) {
	case nil:
		rd = bytes.NewReader(nil)
	case string:
		rd = bytes.NewReader([]byte(b))
	default:
		raw, _ := json.Marshal(b)
		rd = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, rd)
	if auth != "" {
		req.Header.Set("Authorization", "Bearer "+auth)
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return response{rec.Code, rec.Body.String()}
}

func (e *apiEnv) do(t *testing.T, method, path, auth string, body any) response {
	return doRequest(t, e.srv, method, path, auth, body)
}

type logBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuf) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(&l.b, format+"\n", args...)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// ---- a simulated OIDC issuer for the real-database tests ----

const (
	testKID      = "r34-test"
	testClientID = "fddp-api"
)

var (
	keyOnce sync.Once
	testKey *rsa.PrivateKey
)

type oidcIssuer struct {
	srv *httptest.Server
	key *rsa.PrivateKey
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func newOIDCIssuer(t *testing.T) *oidcIssuer {
	t.Helper()
	keyOnce.Do(func() {
		var err error
		if testKey, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			panic(err)
		}
	})
	iss := &oidcIssuer{key: testKey}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		u := iss.srv.URL
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": u, "authorization_endpoint": u + "/auth", "token_endpoint": u + "/token", "jwks_uri": u + "/jwks",
			"response_types_supported": []string{"id_token"}, "subject_types_supported": []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{
			"kty": "RSA", "kid": testKID, "use": "sig", "alg": "RS256",
			"n": b64(iss.key.PublicKey.N.Bytes()), "e": b64(big.NewInt(int64(iss.key.PublicKey.E)).Bytes()),
		}}})
	})
	iss.srv = httptest.NewServer(mux)
	t.Cleanup(iss.srv.Close)
	return iss
}

func (i *oidcIssuer) token(t *testing.T, tenant, role, subject string) string {
	t.Helper()
	now := time.Now()
	claims := map[string]any{"iss": i.srv.URL, "sub": subject, "aud": testClientID, "exp": now.Add(time.Hour).Unix(),
		"iat": now.Unix(), "tenant_id": tenant, "role": role}
	h, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": testKID})
	c, _ := json.Marshal(claims)
	in := b64(h) + "." + b64(c)
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, i.key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return in + "." + b64(sig)
}

func (i *oidcIssuer) authenticator(t *testing.T) authmiddleware.Authenticator {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a, err := authmiddleware.NewOIDCAuthenticator(ctx, authmiddleware.OIDCConfig{
		IssuerURL: i.srv.URL, ClientID: testClientID, TenantClaim: "tenant_id", RoleClaim: "role", ScopeClaim: "scope",
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}
