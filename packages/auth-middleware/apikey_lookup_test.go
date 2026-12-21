package authmiddleware

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// These tests connect to a REAL PostgreSQL instance and run the actual
// migrations (through packages/db-schema/migrations/0015), including
// the SECURITY DEFINER function under test. They are skipped (not
// failed) if no reachable database is configured, so `go test ./...`
// remains runnable in an environment with no local Postgres — but
// where one is available (as documented in README.md), these are real
// integration tests, not simulations.
//
// Connection defaults match tools/local-dev-stack's .env.example
// conventions, connecting as the restricted `fddp_app` role (not the
// migration-owning role) so these tests exercise the SAME RLS/
// SECURITY DEFINER boundary a real service would be subject to.

func testAppDSN(t *testing.T) string {
	t.Helper()
	if dsn := os.Getenv("TEST_POSTGRES_APP_DSN"); dsn != "" {
		return dsn
	}
	return "postgres://fddp_app:fddp_app_local_only@localhost:5432/fddp_go_test"
}

func testOwnerDSN(t *testing.T) string {
	t.Helper()
	if dsn := os.Getenv("TEST_POSTGRES_OWNER_DSN"); dsn != "" {
		return dsn
	}
	return "postgres://fddp_dev:fddp_dev_local_only@localhost:5432/fddp_go_test"
}

func connectOrSkip(t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Skipf("skipping: could not create pool for %s: %v", dsn, err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Skipf("skipping: PostgreSQL not reachable at %s: %v", dsn, err)
	}
	return pool
}

// seedTenantAndKey inserts a tenant and an api_keys row directly via
// the OWNER connection (bypasses RLS, exactly like a real migration/
// admin operation would) so tests can set up fixtures without going
// through the authentication path under test.
func seedTenantAndKey(t *testing.T, ownerPool *pgxpool.Pool, tenantID, keyID, rawKey string, scopes []string, revoked bool) {
	t.Helper()
	ctx := context.Background()

	_, err := ownerPool.Exec(ctx,
		"INSERT INTO tenants (id, name, tier, region) VALUES ($1, $2, 'pro', 'us-east') ON CONFLICT (id) DO NOTHING",
		tenantID, "test-tenant-"+tenantID,
	)
	if err != nil {
		t.Fatalf("failed to seed tenant: %v", err)
	}

	hashed := sha256Hex(rawKey)
	var revokedAtClause string
	if revoked {
		revokedAtClause = "now()"
	} else {
		revokedAtClause = "NULL"
	}
	_, err = ownerPool.Exec(ctx,
		fmt.Sprintf("INSERT INTO api_keys (id, tenant_id, hashed_key, scopes, revoked_at) VALUES ($1, $2, $3, $4, %s)", revokedAtClause),
		keyID, tenantID, hashed, scopes,
	)
	if err != nil {
		t.Fatalf("failed to seed api key: %v", err)
	}

	t.Cleanup(func() {
		ownerPool.Exec(context.Background(), "DELETE FROM api_keys WHERE id = $1", keyID)
		ownerPool.Exec(context.Background(), "DELETE FROM tenants WHERE id = $1", tenantID)
	})
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestPgxAPIKeyLookup_FindsSeededKey(t *testing.T) {
	ownerPool := connectOrSkip(t, testOwnerDSN(t))
	t.Cleanup(func() { ownerPool.Close() })
	appPool := connectOrSkip(t, testAppDSN(t))
	defer appPool.Close()

	tenantID := "a0000000-0000-0000-0000-000000000001"
	keyID := "b0000000-0000-0000-0000-000000000001"
	rawKey := "integration-test-raw-key-1"
	seedTenantAndKey(t, ownerPool, tenantID, keyID, rawKey, []string{"ingest:write"}, false)

	lookup := newPgxAPIKeyLookup(appPool)
	rec, err := lookup.LookupByHash(context.Background(), sha256Hex(rawKey))
	if err != nil {
		t.Fatalf("LookupByHash returned an error: %v", err)
	}
	if rec == nil {
		t.Fatal("LookupByHash returned nil for a key that was seeded")
	}
	if rec.TenantID != tenantID {
		t.Errorf("TenantID: got %q, want %q", rec.TenantID, tenantID)
	}
	if rec.ID != keyID {
		t.Errorf("ID: got %q, want %q", rec.ID, keyID)
	}
	if len(rec.Scopes) != 1 || rec.Scopes[0] != "ingest:write" {
		t.Errorf("Scopes: got %v, want [ingest:write]", rec.Scopes)
	}
	if rec.RevokedAt != nil {
		t.Errorf("expected RevokedAt to be nil for a non-revoked key, got %v", rec.RevokedAt)
	}
}

func TestPgxAPIKeyLookup_ReturnsNilForUnknownHash(t *testing.T) {
	appPool := connectOrSkip(t, testAppDSN(t))
	defer appPool.Close()

	lookup := newPgxAPIKeyLookup(appPool)
	rec, err := lookup.LookupByHash(context.Background(), sha256Hex("no-such-key-ever-seeded"))
	if err != nil {
		t.Fatalf("LookupByHash returned an error for an unknown hash: %v", err)
	}
	if rec != nil {
		t.Fatalf("expected nil for an unknown hash, got %+v", rec)
	}
}

func TestPgxAPIKeyLookup_FindsRevokedKey_AppLayerMustCheckRevokedAt(t *testing.T) {
	// The lookup function itself returns revoked keys too — it is not
	// responsible for rejecting them (see 0015's header comment and
	// APIKeyAuthenticator.Authenticate, which performs that check).
	ownerPool := connectOrSkip(t, testOwnerDSN(t))
	t.Cleanup(func() { ownerPool.Close() })
	appPool := connectOrSkip(t, testAppDSN(t))
	defer appPool.Close()

	tenantID := "a0000000-0000-0000-0000-000000000002"
	keyID := "b0000000-0000-0000-0000-000000000002"
	rawKey := "integration-test-revoked-key"
	seedTenantAndKey(t, ownerPool, tenantID, keyID, rawKey, []string{"ingest:write"}, true)

	lookup := newPgxAPIKeyLookup(appPool)
	rec, err := lookup.LookupByHash(context.Background(), sha256Hex(rawKey))
	if err != nil {
		t.Fatalf("LookupByHash returned an error: %v", err)
	}
	if rec == nil {
		t.Fatal("expected the revoked key to still be found by the lookup function")
	}
	if rec.RevokedAt == nil {
		t.Fatal("expected RevokedAt to be set for a revoked key")
	}
}

func TestSecurityDefinerFunction_DirectQuery_RLSCannotBeBypassedForOtherTables(t *testing.T) {
	// Proves the SECURITY DEFINER function does not become a general
	// RLS bypass: fddp_app querying `users` directly (unrelated to the
	// lookup function) must still be blocked by RLS as normal, with no
	// app.tenant_id set.
	appPool := connectOrSkip(t, testAppDSN(t))
	defer appPool.Close()

	rows, err := appPool.Query(context.Background(), "SELECT id FROM users")
	if err != nil {
		t.Fatalf("query failed unexpectedly: %v", err)
	}
	defer rows.Close()

	count := 0
	for rows.Next() {
		count++
	}
	if count != 0 {
		t.Fatalf("expected 0 rows from `users` with no app.tenant_id set (RLS should block it), got %d", count)
	}
}

func TestSecurityDefinerFunction_UnauthorizedRoleCannotExecute(t *testing.T) {
	ownerPool := connectOrSkip(t, testOwnerDSN(t))
	defer ownerPool.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	roleName := "test_go_unauthorized_role"

	_, err := ownerPool.Exec(ctx, fmt.Sprintf("DROP ROLE IF EXISTS %s", roleName))
	if err != nil {
		t.Fatalf("failed to pre-clean test role: %v", err)
	}
	_, err = ownerPool.Exec(ctx, fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD 'test_role_pw_local_only'", roleName))
	if err != nil {
		t.Fatalf("failed to create test role: %v", err)
	}

	func() {
		unauthorizedPool := connectOrSkip(t, "postgres://test_go_unauthorized_role:test_role_pw_local_only@localhost:5432/fddp_go_test")
		defer unauthorizedPool.Close()

		queryCtx, queryCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer queryCancel()

		rows, err := unauthorizedPool.Query(queryCtx, "SELECT * FROM lookup_api_key_by_hash($1)", sha256Hex("anything"))
		if err == nil {
			// pgx may defer surfacing the error until rows are read.
			for rows.Next() {
			}
			err = rows.Err()
			rows.Close()
		}
		if err == nil {
			t.Fatal("expected an unauthorized role to be denied EXECUTE on lookup_api_key_by_hash, but the call succeeded")
		}
	}()

	// unauthorizedPool is fully closed by the time we get here (the
	// anonymous function above returned), so DROP ROLE cannot block on
	// an active session.
	if _, err := ownerPool.Exec(ctx, fmt.Sprintf("DROP ROLE IF EXISTS %s", roleName)); err != nil {
		t.Errorf("failed to clean up test role: %v", err)
	}
}

func TestSecurityDefinerFunction_ReturnsOnlyExpectedColumns(t *testing.T) {
	// Structural proof that the function's return shape is narrow and
	// fixed — it cannot be induced to return arbitrary columns/tables
	// since its RETURNS TABLE clause is fixed at creation time, but we
	// assert on the actual column set returned to make that concrete.
	appPool := connectOrSkip(t, testAppDSN(t))
	defer appPool.Close()

	rows, err := appPool.Query(context.Background(), "SELECT * FROM lookup_api_key_by_hash($1)", sha256Hex("no-such-key"))
	if err != nil {
		t.Fatalf("query failed: %v", err)
	}
	defer rows.Close()

	fields := rows.FieldDescriptions()
	wantColumns := []string{"id", "tenant_id", "scopes", "hashed_key", "revoked_at"}
	if len(fields) != len(wantColumns) {
		t.Fatalf("expected exactly %d columns %v, got %d: %v", len(wantColumns), wantColumns, len(fields), fields)
	}
	for i, f := range fields {
		if string(f.Name) != wantColumns[i] {
			t.Errorf("column %d: got %q, want %q", i, f.Name, wantColumns[i])
		}
	}
}
