package main

// Task 45 (ADR-0037): GET /v1/users and GET /v1/api-keys, the lists of the
// dashboard's Settings page. Who may read them, the paging parameters and
// the shape of the answers; r45_integration_test.go has the real database.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// The unit tests list an empty tenant: rows, order and pages are SQL and are
// tested on the real database.
func (f *fakeRepo) ListUsers(context.Context, *authmiddleware.Principal, int, listCursor) ([]User, *listCursor, error) {
	return []User{}, nil, f.nextErr
}

func (f *fakeRepo) ListApiKeys(context.Context, *authmiddleware.Principal, int, listCursor) ([]ApiKey, *listCursor, error) {
	return []ApiKey{}, nil, f.nextErr
}

func TestR45_WhoMayList(t *testing.T) {
	e := newAPI(t)
	for path, allowed := range map[string]string{"/v1/users": "owner", "/v1/api-keys": "owner admin ml_engineer"} {
		for _, role := range []string{"owner", "admin", "ml_engineer", "viewer", "billing_admin", "apikey"} {
			want := http.StatusForbidden
			if strings.Contains(" "+allowed+" ", " "+role+" ") {
				want = http.StatusOK
			}
			if r := e.do(t, http.MethodGet, path, asRole(tenantA, role), nil); r.code != want {
				t.Errorf("%s as %s: %d, want %d", path, role, r.code, want)
			}
		}
		if r := e.do(t, http.MethodGet, path, "", nil); r.code != http.StatusUnauthorized {
			t.Errorf("%s without a token: %d", path, r.code)
		}
	}
}

func TestR45_EmptyListsAreEmptyArrays(t *testing.T) {
	e := newAPI(t)
	for path, want := range map[string]string{"/v1/users": `{"users":[]}`, "/v1/api-keys": `{"api_keys":[]}`} {
		if r := e.do(t, http.MethodGet, path, owner(tenantA), nil); r.code != http.StatusOK || strings.TrimSpace(r.body) != want {
			t.Errorf("%s: %d %s, want %s", path, r.code, r.body, want)
		}
	}
}

func TestR45_PagingParametersAreChecked(t *testing.T) {
	e := newAPI(t)
	for _, path := range []string{"/v1/users", "/v1/api-keys"} {
		for _, c := range []struct{ query, field string }{
			{"limit=0", "limit"}, {"limit=101", "limit"}, {"limit=abc", "limit"}, {"limit=5&limit=6", "limit"},
			{"cursor=%25%25", "cursor"}, {"cursor=bm90LWEtY3Vyc29y", "cursor"}, {"cursor=" + strings.Repeat("A", 129), "cursor"}, {"cursor=a&cursor=b", "cursor"},
		} {
			r := e.do(t, http.MethodGet, path+"?"+c.query, owner(tenantA), nil)
			if r.code != http.StatusBadRequest || !strings.Contains(r.body, `"field":"`+c.field+`"`) {
				t.Errorf("%s?%s: %d %s", path, c.query, r.code, r.body)
			}
		}
	}
}

func TestR45_ListErrorsAreGeneric(t *testing.T) {
	e := newAPI(t)
	e.repo.nextErr = errors.New("some detail")
	for _, path := range []string{"/v1/users", "/v1/api-keys"} {
		if r := e.do(t, http.MethodGet, path, owner(tenantA), nil); r.code != http.StatusInternalServerError || strings.Contains(r.body, "detail") {
			t.Errorf("%s: %d %s", path, r.code, r.body)
		}
	}
}
