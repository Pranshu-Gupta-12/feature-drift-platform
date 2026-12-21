package authmiddleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The Task 25 test vector. It was computed independently (Python hmac +
// json) and is shared with the database verifier's tests (harness step
// db-assertions), so the gateway's signer and fddp_auth.begin_tenant are
// held to the same bytes.
const (
	vectorKeySpec = "test-k1:AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
	vectorToken   = "v1.test-k1.eyJ0aWQiOiIxMTExMTExMS0yMjIyLTMzMzMtNDQ0NC01NTU1NTU1NTU1NTUiLCJzdWIiOiJ1c2VyLTEiLCJhdWQiOiJmZGRwX3F1ZXJ5IiwiaWF0IjoxNzAwMDAwMDAwLCJleHAiOjE3MDAwMDAwNjAsImp0aSI6IkFBRUNBd1FGQmdjSUNRb0xEQTBPRHcifQ.IXHNPSLA-DXosyuvZSxrtj4CzKobT7zyN4RcFL-YkDI"
)

func vectorClaims() AssertionClaims {
	return AssertionClaims{Tenant: "11111111-2222-3333-4444-555555555555", Subject: "user-1", Audience: "fddp_query",
		IssuedAt: 1700000000, Expires: 1700000060, ID: "AAECAwQFBgcICQoLDA0ODw"}
}

func TestTenantAssertion_TestVector(t *testing.T) {
	keys, err := ParseAssertionKeys(vectorKeySpec)
	if err != nil {
		t.Fatal(err)
	}
	got, err := SignTenantAssertion(keys[0], vectorClaims())
	if err != nil {
		t.Fatal(err)
	}
	if got != vectorToken {
		t.Fatalf("signature differs from the shared test vector:\n got %s\nwant %s", got, vectorToken)
	}
	c, err := peekAssertion(got)
	if err != nil || c != vectorClaims() {
		t.Fatalf("peek: %+v %v", c, err)
	}
}

func TestParseAssertionKeys(t *testing.T) {
	keys, err := ParseAssertionKeys(" a:" + strings.Repeat("A", 44) + " , b-2:" + strings.Repeat("B", 44))
	if err != nil || len(keys) != 2 || keys[0].ID != "a" || keys[1].ID != "b-2" || len(keys[0].Secret) != 33 {
		t.Fatalf("got %v %v", len(keys), err)
	}
	for _, bad := range []string{"", "nokid", "a.b:" + strings.Repeat("A", 44), "a:short", "a:!!!", "a:" + strings.Repeat("A", 44) + ",a:" + strings.Repeat("A", 44)} {
		if _, err := ParseAssertionKeys(bad); err == nil {
			t.Errorf("accepted %q", bad)
		} else if strings.Contains(err.Error(), strings.Repeat("A", 8)) {
			t.Errorf("error shows key material: %v", err)
		}
	}
}

func TestNewAssertionClaims(t *testing.T) {
	now := time.Unix(1700000000, 0)
	c, err := NewAssertionClaims("AAAAAAAA-0000-0000-0000-000000000000", "u", "fddp_registry", now, DefaultAssertionTTL)
	if err != nil {
		t.Fatal(err)
	}
	if c.Tenant != "aaaaaaaa-0000-0000-0000-000000000000" || c.IssuedAt != now.Unix() || c.Expires != now.Unix()+60 || len(c.ID) != 22 {
		t.Fatalf("claims %+v", c)
	}
	d, _ := NewAssertionClaims("t", "u", "a", now, DefaultAssertionTTL)
	if d.ID == c.ID {
		t.Fatal("jti repeated")
	}
	for _, ttl := range []time.Duration{0, -time.Second, MaxAssertionLifetime + time.Second} {
		if _, err := NewAssertionClaims("t", "u", "a", now, ttl); err == nil {
			t.Errorf("ttl %s accepted", ttl)
		}
	}
}

func TestAssertionFor(t *testing.T) {
	keys, _ := ParseAssertionKeys(vectorKeySpec)
	sign := func(tenant, aud string) string {
		c, _ := NewAssertionClaims(tenant, "u", aud, time.Now(), DefaultAssertionTTL)
		s, _ := SignTenantAssertion(keys[0], c)
		return s
	}
	const tA, tB = "aaaaaaaa-0000-0000-0000-000000000000", "bbbbbbbb-0000-0000-0000-000000000000"
	q, m := sign(tA, "fddp_query"), sign(tA, "fddp_metrics_reader")
	ctx := WithTenantAssertions(context.Background(), []string{q + ", " + m})

	if got, _, err := assertionFor(ctx, "fddp_query", tA); err != nil || got != q {
		t.Fatalf("query login: %v", err)
	}
	if got, _, err := assertionFor(ctx, "fddp_metrics_reader", strings.ToUpper(tA)); err != nil || got != m {
		t.Fatalf("metrics login: %v", err)
	}
	if _, _, err := assertionFor(ctx, "fddp_registry", tA); !errors.Is(err, ErrTenantAssertion) {
		t.Fatalf("no assertion for this login must be refused, got %v", err)
	}
	if _, _, err := assertionFor(ctx, "fddp_query", tB); !errors.Is(err, ErrTenantAssertion) {
		t.Fatalf("another tenant must be refused, got %v", err)
	}
	empty := WithTenantAssertions(context.Background(), []string{" , "})
	if _, _, err := assertionFor(empty, "fddp_query", tA); !errors.Is(err, ErrTenantAssertion) {
		t.Fatalf("an empty header must be refused, got %v", err)
	}
	junk := WithTenantAssertions(context.Background(), []string{"v1.x.%%%.y", "v2.a.b.c", "not-a-token"})
	if _, _, err := assertionFor(junk, "fddp_query", tA); !errors.Is(err, ErrTenantAssertion) {
		t.Fatalf("malformed tokens must be refused, got %v", err)
	}
	// No header: the old path, unless a test minter is enabled.
	if got, minted, err := assertionFor(context.Background(), "fddp_query", tA); err != nil || got != "" || minted {
		t.Fatalf("no header: %q %v", got, err)
	}
	if err := EnableTestAssertionMinting(vectorKeySpec); err != nil {
		t.Fatal(err)
	}
	defer EnableTestAssertionMinting("")
	got, minted, err := assertionFor(context.Background(), "fddp_query", tA)
	if err != nil || !minted {
		t.Fatal(err)
	}
	if c, err := peekAssertion(got); err != nil || c.Audience != "fddp_query" || c.Tenant != tA {
		t.Fatalf("minted %+v %v", c, err)
	}
	// A request header always wins over the test minter.
	if _, _, err := assertionFor(ctx, "fddp_registry", tA); !errors.Is(err, ErrTenantAssertion) {
		t.Fatal("the minter must not replace a present header")
	}
}

type authFunc func(r *http.Request) (*Principal, error)

func (f authFunc) Authenticate(r *http.Request) (*Principal, error) { return f(r) }

func TestMiddleware_CarriesAssertionHeader(t *testing.T) {
	var seen []string
	auth := authFunc(func(r *http.Request) (*Principal, error) {
		h, ok := r.Context().Value(assertionContextKey{}).(assertionHeader)
		if ok {
			seen = h.tokens
		}
		return &Principal{TenantID: "t"}, nil
	})
	var inHandler bool
	h := Middleware(auth)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, inHandler = r.Context().Value(assertionContextKey{}).(assertionHeader)
	}))
	req := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	req.Header.Set(TenantAssertionHeader, "a, b")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if len(seen) != 2 || seen[0] != "a" || seen[1] != "b" || !inHandler {
		t.Fatalf("authenticator saw %v, handler saw header: %v", seen, inHandler)
	}
	seen, inHandler = nil, false
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/x", nil))
	if seen != nil || inHandler {
		t.Fatal("no header must leave the context without assertions")
	}
}
