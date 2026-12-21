package authmiddleware

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// stubAuthenticator is a TEST-ONLY Authenticator. It is not a real
// credential verifier and is never used outside this test file — it
// exists solely so Middleware can be exercised without depending on a
// concrete Task 9 (API-key) or Task 10 (OIDC) implementation, neither
// of which exists yet.
type stubAuthenticator struct {
	principal *Principal
	err       error
}

func (s *stubAuthenticator) Authenticate(r *http.Request) (*Principal, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.principal, nil
}

func TestMiddleware_SuccessfulAuthentication_PropagatesPrincipal(t *testing.T) {
	want := &Principal{
		TenantID:   "11111111-1111-1111-1111-111111111111",
		Subject:    "user-42",
		Role:       "ml_engineer",
		Scopes:     []string{"ingest:write"},
		AuthMethod: "stub",
	}
	auth := &stubAuthenticator{principal: want}

	var handlerCalled bool
	var gotPrincipal *Principal
	var gotOK bool

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlerCalled = true
		gotPrincipal, gotOK = FromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})

	handler := Middleware(auth)(next)

	req := httptest.NewRequest(http.MethodGet, "/anything", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if !handlerCalled {
		t.Fatal("expected downstream handler to be called on successful authentication, but it was not")
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200 from downstream handler, got %d", rec.Code)
	}
	if !gotOK {
		t.Fatal("expected FromContext to find a Principal inside the downstream handler, but it did not")
	}
	if gotPrincipal == nil {
		t.Fatal("expected a non-nil Principal inside the downstream handler")
	}

	// Verify every field propagated correctly, not just TenantID.
	if gotPrincipal.TenantID != want.TenantID {
		t.Errorf("TenantID: got %q, want %q", gotPrincipal.TenantID, want.TenantID)
	}
	if gotPrincipal.Subject != want.Subject {
		t.Errorf("Subject: got %q, want %q", gotPrincipal.Subject, want.Subject)
	}
	if gotPrincipal.Role != want.Role {
		t.Errorf("Role: got %q, want %q", gotPrincipal.Role, want.Role)
	}
	if gotPrincipal.AuthMethod != want.AuthMethod {
		t.Errorf("AuthMethod: got %q, want %q", gotPrincipal.AuthMethod, want.AuthMethod)
	}
	if len(gotPrincipal.Scopes) != 1 || gotPrincipal.Scopes[0] != "ingest:write" {
		t.Errorf("Scopes: got %v, want [ingest:write]", gotPrincipal.Scopes)
	}
}

func TestMiddleware_FailedAuthentication_Returns401(t *testing.T) {
	auth := &stubAuthenticator{err: errors.New("invalid credential")}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	handler := Middleware(auth)(next)

	req := httptest.NewRequest(http.MethodGet, "/anything", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected status 401 on failed authentication, got %d", rec.Code)
	}
}

func TestMiddleware_FailedAuthentication_NeverReachesHandler(t *testing.T) {
	auth := &stubAuthenticator{err: errors.New("invalid credential")}

	var handlerCalled bool
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlerCalled = true
		w.WriteHeader(http.StatusOK)
	})

	handler := Middleware(auth)(next)

	req := httptest.NewRequest(http.MethodGet, "/anything", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if handlerCalled {
		t.Fatal("expected downstream handler NOT to be called on failed authentication, but it was called")
	}
}

func TestFromContext_AbsentWhenNeverSet(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/anything", nil)
	principal, ok := FromContext(req.Context())
	if ok {
		t.Fatal("expected FromContext to report absent on a context with no Principal set")
	}
	if principal != nil {
		t.Fatalf("expected a nil Principal when absent, got %+v", principal)
	}
}

// TestRoleValuesCompatibleWithRBAC cross-checks a representative set of
// Principal.Role values used in these tests against the actual `role`
// CHECK constraint in packages/db-schema/migrations/0003_create_users.sql
// — read live from that file, not hand-copied, mirroring the pattern
// packages/rbac-policy/validate_policy.py already uses to keep the two
// in sync. This package does not itself enforce Role's value set at
// runtime (see principal.go's comment on why), but this test proves the
// values actually used are compatible with EDD §23 / Task 5 / Task 7's
// role set, so nothing here has silently drifted from them.
func TestRoleValuesCompatibleWithRBAC(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("could not determine test file location via runtime.Caller")
	}
	// this file: packages/auth-middleware/middleware_test.go
	// repo root:  ../../
	repoRoot := filepath.Join(filepath.Dir(thisFile), "..", "..")
	migrationPath := filepath.Join(repoRoot, "packages", "db-schema", "migrations", "0003_create_users.sql")

	sqlBytes, err := os.ReadFile(migrationPath)
	if err != nil {
		t.Fatalf("could not read %s to cross-check role values: %v", migrationPath, err)
	}
	sql := string(sqlBytes)

	re := regexp.MustCompile(`role\s+TEXT\s+NOT\s+NULL\s+CHECK\s*\(role\s+IN\s*\(([^)]+)\)\)`)
	match := re.FindStringSubmatch(sql)
	if match == nil {
		t.Fatalf("could not find users.role CHECK constraint in %s", migrationPath)
	}

	var dbRoles []string
	for _, raw := range strings.Split(match[1], ",") {
		role := strings.Trim(strings.TrimSpace(raw), "'")
		dbRoles = append(dbRoles, role)
	}
	sort.Strings(dbRoles)

	allowed := make(map[string]bool, len(dbRoles))
	for _, r := range dbRoles {
		allowed[r] = true
	}

	// Every Role value used anywhere in this test file must be one of
	// the roles the database (and packages/rbac-policy) actually allow.
	usedInTests := []string{"ml_engineer"}
	for _, role := range usedInTests {
		if !allowed[role] {
			t.Errorf("Role %q used in tests is not in the users.role CHECK constraint set %v", role, dbRoles)
		}
	}

	expected := []string{"admin", "billing_admin", "ml_engineer", "owner", "viewer"}
	sort.Strings(expected)
	if len(dbRoles) != len(expected) {
		t.Fatalf("users.role CHECK constraint has %d values %v, expected %d values %v", len(dbRoles), dbRoles, len(expected), expected)
	}
	for i := range expected {
		if dbRoles[i] != expected[i] {
			t.Fatalf("users.role CHECK constraint values %v do not match expected %v", dbRoles, expected)
		}
	}
}
