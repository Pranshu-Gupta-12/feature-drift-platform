package authmiddleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type fixedAuthenticator struct {
	p   *Principal
	err error
}

func (f fixedAuthenticator) Authenticate(*http.Request) (*Principal, error) { return f.p, f.err }

type fakeTenantStatus struct {
	mu     sync.Mutex
	status map[string]bool // tenant -> active; absent = unknown tenant
	err    error
	calls  int
}

func (f *fakeTenantStatus) IsActive(_ context.Context, tenantID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return false, f.err
	}
	return f.status[tenantID], nil
}

const (
	guardActiveTenant    = "11111111-1111-4111-8111-111111111111"
	guardSuspendedTenant = "22222222-2222-4222-8222-222222222222"
	guardUnknownTenant   = "33333333-3333-4333-8333-333333333333"
)

func guardRequest() *http.Request { return httptest.NewRequest(http.MethodGet, "/", nil) }

func TestRequireActiveTenant_AllowsActiveTenant(t *testing.T) {
	st := &fakeTenantStatus{status: map[string]bool{guardActiveTenant: true}}
	a := newActiveTenantAuthenticator(fixedAuthenticator{p: &Principal{TenantID: guardActiveTenant, AuthMethod: "oidc"}}, st, time.Minute)
	p, err := a.Authenticate(guardRequest())
	if err != nil || p == nil || p.TenantID != guardActiveTenant {
		t.Fatalf("active tenant refused: %v %v", p, err)
	}
}

func TestRequireActiveTenant_RefusesSuspendedUnknownAndMalformed(t *testing.T) {
	st := &fakeTenantStatus{status: map[string]bool{guardActiveTenant: true, guardSuspendedTenant: false}}
	for _, tenant := range []string{guardSuspendedTenant, guardUnknownTenant, "not-a-uuid", ""} {
		a := newActiveTenantAuthenticator(fixedAuthenticator{p: &Principal{TenantID: tenant}}, st, time.Minute)
		if p, err := a.Authenticate(guardRequest()); !errors.Is(err, ErrAuthenticationFailed) || p != nil {
			t.Fatalf("tenant %q: got %v %v, want authentication failure", tenant, p, err)
		}
	}
}

func TestRequireActiveTenant_InnerFailureIsPassedThrough(t *testing.T) {
	st := &fakeTenantStatus{}
	a := newActiveTenantAuthenticator(fixedAuthenticator{err: ErrAuthenticationFailed}, st, time.Minute)
	if _, err := a.Authenticate(guardRequest()); !errors.Is(err, ErrAuthenticationFailed) {
		t.Fatalf("err = %v", err)
	}
	if st.calls != 0 {
		t.Fatal("status lookup ran for an unauthenticated request")
	}
}

func TestRequireActiveTenant_LookupErrorFailsClosedAndIsNotCached(t *testing.T) {
	st := &fakeTenantStatus{status: map[string]bool{guardActiveTenant: true}, err: errors.New("db down")}
	a := newActiveTenantAuthenticator(fixedAuthenticator{p: &Principal{TenantID: guardActiveTenant}}, st, time.Minute)
	if _, err := a.Authenticate(guardRequest()); !errors.Is(err, ErrAuthenticationFailed) {
		t.Fatalf("lookup error must fail closed, got %v", err)
	}
	st.mu.Lock()
	st.err = nil
	st.mu.Unlock()
	if _, err := a.Authenticate(guardRequest()); err != nil {
		t.Fatalf("after recovery: %v", err)
	}
}

func TestRequireActiveTenant_StatusIsCachedForTTL(t *testing.T) {
	st := &fakeTenantStatus{status: map[string]bool{guardActiveTenant: true}}
	a := newActiveTenantAuthenticator(fixedAuthenticator{p: &Principal{TenantID: guardActiveTenant}}, st, time.Minute)
	now := time.Unix(1_700_000_000, 0)
	a.now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		if _, err := a.Authenticate(guardRequest()); err != nil {
			t.Fatal(err)
		}
	}
	if st.calls != 1 {
		t.Fatalf("lookups = %d, want 1 within the TTL", st.calls)
	}
	st.mu.Lock()
	st.status[guardActiveTenant] = false // suspended
	st.mu.Unlock()
	now = now.Add(2 * time.Minute)
	if _, err := a.Authenticate(guardRequest()); !errors.Is(err, ErrAuthenticationFailed) {
		t.Fatalf("suspension not seen after the TTL: %v", err)
	}
}
