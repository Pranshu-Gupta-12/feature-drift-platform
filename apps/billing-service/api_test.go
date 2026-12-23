package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

type fakeUsage struct {
	tenant, period string
	err            error
	measured       *time.Time
}

func (f *fakeUsage) Usage(_ context.Context, tenant, period string) (*UsageSummary, error) {
	f.tenant, f.period = tenant, period
	if f.err != nil {
		return nil, f.err
	}
	return &UsageSummary{TenantID: tenant, Period: period, PredictionsIngested: 12, StorageBytes: 345, StorageMeasuredAt: f.measured}, nil
}

// testAuth accepts "Bearer <method>:<role>" for tenantA.
type testAuth struct{}

func (testAuth) Authenticate(r *http.Request) (*authmiddleware.Principal, error) {
	method, role, ok := strings.Cut(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ":")
	if !ok {
		return nil, errors.New("no credentials")
	}
	return &authmiddleware.Principal{TenantID: tenantA, Role: role, AuthMethod: method}, nil
}

func getUsage(t *testing.T, repo *fakeUsage, auth, target string) *httptest.ResponseRecorder {
	t.Helper()
	h := newAPIHandlers(repo, rbacpolicy.MustLoad())
	h.now = func() time.Time { return december }
	h.logf = t.Logf
	r := httptest.NewRequest(http.MethodGet, target, nil)
	if auth != "" {
		r.Header.Set("Authorization", "Bearer "+auth)
	}
	w := httptest.NewRecorder()
	newAPIServer(h, testAuth{}).ServeHTTP(w, r)
	return w
}

func TestAPI_WhoMayReadUsage(t *testing.T) {
	for auth, want := range map[string]int{
		"oidc:owner": 200, "oidc:admin": 200, "oidc:billing_admin": 200,
		"oidc:ml_engineer": 403, "oidc:viewer": 403, "oidc:": 403, "api_key:owner": 403, "": 401,
	} {
		repo := &fakeUsage{}
		if w := getUsage(t, repo, auth, "/v1/usage"); w.Code != want {
			t.Errorf("%q: %d, want %d", auth, w.Code, want)
		}
		if want != 200 && repo.tenant != "" {
			t.Errorf("%q: the database was read", auth)
		}
	}
}

func TestAPI_ReturnsTheCallersCurrentMonth(t *testing.T) {
	at := december.Add(-time.Hour)
	repo := &fakeUsage{measured: &at}
	w := getUsage(t, repo, "oidc:owner", "/v1/usage?tenant_id="+tenantB+"&period=2020-01")
	if repo.tenant != tenantA || repo.period != "2026-12" {
		t.Fatalf("read %s %s", repo.tenant, repo.period)
	}
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"tenant_id": tenantA, "period": "2026-12", "predictions_ingested": 12.0, "storage_bytes": 345.0,
		"storage_measured_at": "2026-12-23T09:00:00Z"}
	if !reflect.DeepEqual(got, want) || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("got %v", got)
	}
}

func TestAPI_NotMeasuredYetIsNull(t *testing.T) {
	if w := getUsage(t, &fakeUsage{}, "oidc:owner", "/v1/usage"); !strings.Contains(w.Body.String(), `"storage_measured_at":null`) {
		t.Fatalf("body %s", w.Body)
	}
}

func TestAPI_DatabaseErrorIsHidden(t *testing.T) {
	w := getUsage(t, &fakeUsage{err: errors.New("relation secret_table")}, "oidc:owner", "/v1/usage")
	if w.Code != 500 || strings.Contains(w.Body.String(), "secret_table") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
