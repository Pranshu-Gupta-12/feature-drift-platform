package authmiddleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// fakeAPIKeyLookup is a TEST-ONLY apiKeyLookup implementation. Not used
// outside this test file, and not a real credential store.
type fakeAPIKeyLookup struct {
	records map[string]*apiKeyRecord // keyed by hashed key
	calls   int
}

func (f *fakeAPIKeyLookup) LookupByHash(ctx context.Context, hashedKey string) (*apiKeyRecord, error) {
	f.calls++
	rec, ok := f.records[hashedKey]
	if !ok {
		return nil, nil
	}
	return rec, nil
}

func newRequestWithKey(rawKey string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/predictions", nil)
	if rawKey != "" {
		r.Header.Set(apiKeyHeader, rawKey)
	}
	return r
}

// --- Unit tests: fake lookup, no cache (isolates Authenticate's logic
// from any real infrastructure) ---

func TestAPIKeyAuthenticator_MissingHeader_Fails(t *testing.T) {
	auth := newAPIKeyAuthenticatorForTest(&fakeAPIKeyLookup{records: map[string]*apiKeyRecord{}}, nil)

	_, err := auth.Authenticate(newRequestWithKey(""))
	if err != ErrAuthenticationFailed {
		t.Fatalf("expected ErrAuthenticationFailed for a missing header, got %v", err)
	}
}

func TestAPIKeyAuthenticator_UnknownKey_Fails(t *testing.T) {
	auth := newAPIKeyAuthenticatorForTest(&fakeAPIKeyLookup{records: map[string]*apiKeyRecord{}}, nil)

	_, err := auth.Authenticate(newRequestWithKey("some-key-that-does-not-exist"))
	if err != ErrAuthenticationFailed {
		t.Fatalf("expected ErrAuthenticationFailed for an unknown key, got %v", err)
	}
}

func TestAPIKeyAuthenticator_MalformedInput_FailsWithoutPanic(t *testing.T) {
	auth := newAPIKeyAuthenticatorForTest(&fakeAPIKeyLookup{records: map[string]*apiKeyRecord{}}, nil)

	malformed := []string{
		"", "   ", "\x00\x01\x02", "'; DROP TABLE api_keys; --",
		string(make([]byte, 10000)), // very long garbage
	}
	for _, m := range malformed {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("Authenticate panicked on malformed input %q: %v", m, r)
				}
			}()
			_, err := auth.Authenticate(newRequestWithKey(m))
			if m == "" {
				return // covered by the missing-header test; header won't even be set
			}
			if err != ErrAuthenticationFailed {
				t.Errorf("expected ErrAuthenticationFailed for malformed input %q, got %v", m, err)
			}
		}()
	}
}

func TestAPIKeyAuthenticator_ValidKey_ProducesCorrectPrincipal(t *testing.T) {
	rawKey := "valid-raw-key-abc"
	hashed := HashKey(rawKey)
	lookup := &fakeAPIKeyLookup{records: map[string]*apiKeyRecord{
		hashed: {
			ID:        "key-id-42",
			TenantID:  "tenant-42",
			Scopes:    []string{"ingest:write", "ingest:read"},
			HashedKey: hashed,
			RevokedAt: nil,
		},
	}}
	auth := newAPIKeyAuthenticatorForTest(lookup, nil)

	principal, err := auth.Authenticate(newRequestWithKey(rawKey))
	if err != nil {
		t.Fatalf("expected successful authentication, got error: %v", err)
	}
	if principal.TenantID != "tenant-42" {
		t.Errorf("TenantID: got %q, want %q", principal.TenantID, "tenant-42")
	}
	if principal.Subject != "key-id-42" {
		t.Errorf("Subject: got %q, want %q", principal.Subject, "key-id-42")
	}
	if principal.Role != "" {
		t.Errorf("Role: expected empty for an API-key-authenticated principal, got %q", principal.Role)
	}
	if principal.AuthMethod != "api_key" {
		t.Errorf("AuthMethod: got %q, want %q", principal.AuthMethod, "api_key")
	}
	if len(principal.Scopes) != 2 || principal.Scopes[0] != "ingest:write" || principal.Scopes[1] != "ingest:read" {
		t.Errorf("Scopes: got %v, want [ingest:write ingest:read]", principal.Scopes)
	}
}

func TestAPIKeyAuthenticator_RevokedKey_Fails(t *testing.T) {
	rawKey := "revoked-raw-key"
	hashed := HashKey(rawKey)
	revokedTime := time.Now()
	lookup := &fakeAPIKeyLookup{records: map[string]*apiKeyRecord{
		hashed: {ID: "key-id-1", TenantID: "tenant-1", HashedKey: hashed, RevokedAt: &revokedTime},
	}}
	auth := newAPIKeyAuthenticatorForTest(lookup, nil)

	_, err := auth.Authenticate(newRequestWithKey(rawKey))
	if err != ErrAuthenticationFailed {
		t.Fatalf("expected ErrAuthenticationFailed for a revoked key, got %v", err)
	}
}

func TestAPIKeyAuthenticator_ErrorMessagesDoNotDistinguishFailureReasons(t *testing.T) {
	// EDD requirement: do not expose whether a supplied key exists
	// through different error messages. Missing header, unknown key,
	// and revoked key must all produce the exact same error value.
	revokedTime := time.Now()
	rawRevokedKey := "revoked-for-uniformity-test"
	hashedRevoked := HashKey(rawRevokedKey)
	lookup := &fakeAPIKeyLookup{records: map[string]*apiKeyRecord{
		hashedRevoked: {ID: "k", TenantID: "t", HashedKey: hashedRevoked, RevokedAt: &revokedTime},
	}}
	auth := newAPIKeyAuthenticatorForTest(lookup, nil)

	_, errMissing := auth.Authenticate(newRequestWithKey(""))
	_, errUnknown := auth.Authenticate(newRequestWithKey("totally-unknown-key"))
	_, errRevoked := auth.Authenticate(newRequestWithKey(rawRevokedKey))

	if errMissing != ErrAuthenticationFailed || errUnknown != ErrAuthenticationFailed || errRevoked != ErrAuthenticationFailed {
		t.Fatalf("expected identical ErrAuthenticationFailed for all three cases, got missing=%v unknown=%v revoked=%v",
			errMissing, errUnknown, errRevoked)
	}
	// All three are literally the same error value (==), not just
	// equal-looking strings — a caller cannot distinguish them even by
	// comparing error text.
	if errMissing != errUnknown || errUnknown != errRevoked {
		t.Fatal("error values differ across failure reasons — this would let a caller distinguish them")
	}
}

func TestAPIKeyAuthenticator_TenantIsolation_TwoKeysProduceDistinctTenants(t *testing.T) {
	rawKeyA := "tenant-a-key"
	rawKeyB := "tenant-b-key"
	hashedA := HashKey(rawKeyA)
	hashedB := HashKey(rawKeyB)
	lookup := &fakeAPIKeyLookup{records: map[string]*apiKeyRecord{
		hashedA: {ID: "key-a", TenantID: "tenant-A", HashedKey: hashedA},
		hashedB: {ID: "key-b", TenantID: "tenant-B", HashedKey: hashedB},
	}}
	auth := newAPIKeyAuthenticatorForTest(lookup, nil)

	principalA, err := auth.Authenticate(newRequestWithKey(rawKeyA))
	if err != nil {
		t.Fatalf("unexpected error authenticating tenant A's key: %v", err)
	}
	principalB, err := auth.Authenticate(newRequestWithKey(rawKeyB))
	if err != nil {
		t.Fatalf("unexpected error authenticating tenant B's key: %v", err)
	}

	if principalA.TenantID != "tenant-A" {
		t.Errorf("key A produced TenantID %q, want %q", principalA.TenantID, "tenant-A")
	}
	if principalB.TenantID != "tenant-B" {
		t.Errorf("key B produced TenantID %q, want %q", principalB.TenantID, "tenant-B")
	}
	if principalA.TenantID == principalB.TenantID {
		t.Fatal("two different tenants' keys produced the same TenantID")
	}
}

func TestAPIKeyAuthenticator_ConstantTimeComparisonRejectsHashMismatch(t *testing.T) {
	// Simulates a lookup returning a row whose stored hash does NOT
	// match the computed hash of the presented key (should not happen
	// via the real SQL equality lookup, but proves the explicit
	// application-level comparison is a real, enforced check and not a
	// no-op — if it were removed or short-circuited, this would
	// incorrectly succeed).
	rawKey := "some-key"
	hashed := HashKey(rawKey)
	lookup := &fakeAPIKeyLookup{records: map[string]*apiKeyRecord{
		hashed: {ID: "k", TenantID: "t", HashedKey: "deliberately-different-stored-hash"},
	}}
	auth := newAPIKeyAuthenticatorForTest(lookup, nil)

	_, err := auth.Authenticate(newRequestWithKey(rawKey))
	if err != ErrAuthenticationFailed {
		t.Fatalf("expected the constant-time comparison to reject a hash mismatch, got %v", err)
	}
}

// --- Cache interaction tests (real Redis; skipped if unavailable) ---

func TestAPIKeyAuthenticator_CacheHit_DoesNotCallPostgresLookup(t *testing.T) {
	client := redisClientOrSkip(t)

	rawKey := "cache-hit-test-key"
	hashed := HashKey(rawKey)
	t.Cleanup(func() {
		client.Del(context.Background(), cacheKeyFor(hashed))
		client.Close()
	})

	cache := newAPIKeyCache(client, time.Minute)
	if err := cache.Set(context.Background(), hashed, &cachedAPIKeyResult{
		ID: "cached-id", TenantID: "cached-tenant", Scopes: []string{"ingest:write"}, Revoked: false,
	}); err != nil {
		t.Fatalf("failed to pre-populate cache: %v", err)
	}

	lookup := &fakeAPIKeyLookup{records: map[string]*apiKeyRecord{}} // deliberately empty
	auth := newAPIKeyAuthenticatorForTest(lookup, cache)

	principal, err := auth.Authenticate(newRequestWithKey(rawKey))
	if err != nil {
		t.Fatalf("expected a cache hit to authenticate successfully even with an empty Postgres lookup, got: %v", err)
	}
	if principal.TenantID != "cached-tenant" {
		t.Errorf("expected the cached tenant to be used, got %q", principal.TenantID)
	}
	if lookup.calls != 0 {
		t.Errorf("expected 0 PostgreSQL lookup calls on a cache hit, got %d", lookup.calls)
	}
}

func TestAPIKeyAuthenticator_CacheMiss_FallsBackToPostgresAndPopulatesCache(t *testing.T) {
	client := redisClientOrSkip(t)

	rawKey := "cache-miss-test-key"
	hashed := HashKey(rawKey)
	t.Cleanup(func() {
		client.Del(context.Background(), cacheKeyFor(hashed))
		client.Close()
	})

	cache := newAPIKeyCache(client, time.Minute)
	lookup := &fakeAPIKeyLookup{records: map[string]*apiKeyRecord{
		hashed: {ID: "pg-id", TenantID: "pg-tenant", Scopes: []string{"ingest:write"}, HashedKey: hashed},
	}}
	auth := newAPIKeyAuthenticatorForTest(lookup, cache)

	principal, err := auth.Authenticate(newRequestWithKey(rawKey))
	if err != nil {
		t.Fatalf("expected successful authentication via Postgres fallback, got: %v", err)
	}
	if principal.TenantID != "pg-tenant" {
		t.Errorf("expected the Postgres-sourced tenant, got %q", principal.TenantID)
	}
	if lookup.calls != 1 {
		t.Errorf("expected exactly 1 PostgreSQL lookup call on a cache miss, got %d", lookup.calls)
	}

	// Cache should now be populated from the fallback.
	cached, ok, err := cache.Get(context.Background(), hashed)
	if err != nil || !ok {
		t.Fatalf("expected the cache to be populated after a Postgres fallback, ok=%v err=%v", ok, err)
	}
	if cached.TenantID != "pg-tenant" {
		t.Errorf("cached entry has wrong tenant: got %q", cached.TenantID)
	}
}

func TestAPIKeyAuthenticator_BoundedStalenessAfterRevocation_DocumentedBehavior(t *testing.T) {
	// Proves the EDD-documented "TTL-based invalidation on revoke"
	// behavior for real: a key cached as VALID continues to
	// authenticate successfully even after it becomes revoked in
	// PostgreSQL, until the cache entry's TTL naturally expires. This
	// is an intentional, bounded security window — not a bug — and
	// this test exists specifically to prove it behaves as documented
	// rather than silently regressing to either "instant revocation"
	// (a correctness change) or "never expires" (a security bug).
	client := redisClientOrSkip(t)

	rawKey := "bounded-staleness-test-key"
	hashed := HashKey(rawKey)
	t.Cleanup(func() {
		client.Del(context.Background(), cacheKeyFor(hashed))
		client.Close()
	})

	shortTTL := 400 * time.Millisecond
	cache := newAPIKeyCache(client, shortTTL)
	lookup := &fakeAPIKeyLookup{records: map[string]*apiKeyRecord{
		hashed: {ID: "k", TenantID: "t", Scopes: []string{"ingest:write"}, HashedKey: hashed, RevokedAt: nil},
	}}
	auth := newAPIKeyAuthenticatorForTest(lookup, cache)

	// First call: cache miss, Postgres says valid, result cached as valid.
	if _, err := auth.Authenticate(newRequestWithKey(rawKey)); err != nil {
		t.Fatalf("expected the first authentication to succeed, got: %v", err)
	}

	// Simulate revocation happening in "PostgreSQL" without touching
	// the cache — exactly what a real revocation does (no active
	// cache invalidation, per the approved TTL-based-only design).
	revokedTime := time.Now()
	lookup.records[hashed].RevokedAt = &revokedTime

	// Immediately after "revocation," the STALE cache entry still
	// authenticates successfully — this is the documented bounded
	// staleness window, proven here rather than assumed.
	if _, err := auth.Authenticate(newRequestWithKey(rawKey)); err != nil {
		t.Fatalf("expected the request to still succeed from stale cache immediately after revocation (documented TTL-bounded window), got: %v", err)
	}
	if lookup.calls != 1 {
		t.Errorf("expected the second call to be served from cache (still 1 total Postgres lookup), got %d calls", lookup.calls)
	}

	// After the TTL elapses, the cache entry expires and the next
	// request must fall through to PostgreSQL, which now reports the
	// key as revoked — authentication must fail.
	time.Sleep(shortTTL + 200*time.Millisecond)

	if _, err := auth.Authenticate(newRequestWithKey(rawKey)); err != ErrAuthenticationFailed {
		t.Fatalf("expected authentication to fail once the stale cache entry expired and Postgres's revoked state was consulted, got: %v", err)
	}
	if lookup.calls != 2 {
		t.Errorf("expected a second PostgreSQL lookup after cache expiry, got %d total calls", lookup.calls)
	}
}

func TestAPIKeyAuthenticator_RevokedResult_IsCached(t *testing.T) {
	client := redisClientOrSkip(t)

	rawKey := "revoked-caching-test-key"
	hashed := HashKey(rawKey)
	t.Cleanup(func() {
		client.Del(context.Background(), cacheKeyFor(hashed))
		client.Close()
	})

	revokedTime := time.Now()
	cache := newAPIKeyCache(client, time.Minute)
	lookup := &fakeAPIKeyLookup{records: map[string]*apiKeyRecord{
		hashed: {ID: "k", TenantID: "t", HashedKey: hashed, RevokedAt: &revokedTime},
	}}
	auth := newAPIKeyAuthenticatorForTest(lookup, cache)

	// First call: cache miss, Postgres says revoked, fails.
	if _, err := auth.Authenticate(newRequestWithKey(rawKey)); err != ErrAuthenticationFailed {
		t.Fatalf("expected the first call to fail (revoked), got: %v", err)
	}
	if lookup.calls != 1 {
		t.Fatalf("expected 1 Postgres lookup call, got %d", lookup.calls)
	}

	// Second call: should be served from cache (revoked=true cached),
	// still fails, and does NOT call Postgres again.
	if _, err := auth.Authenticate(newRequestWithKey(rawKey)); err != ErrAuthenticationFailed {
		t.Fatalf("expected the second call to also fail (cached revoked), got: %v", err)
	}
	if lookup.calls != 1 {
		t.Errorf("expected the revoked result to be served from cache (still 1 total Postgres lookup), got %d calls", lookup.calls)
	}
}

func TestAPIKeyAuthenticator_CacheErrorFallsBackToPostgres(t *testing.T) {
	// A cache with a client pointed at nothing reachable must not
	// itself cause an authentication failure — PostgreSQL (here, the
	// fake) remains authoritative regardless of cache health.
	unreachableClient := newAPIKeyCacheWithUnreachableRedis(t)
	rawKey := "cache-down-test-key"
	hashed := HashKey(rawKey)
	lookup := &fakeAPIKeyLookup{records: map[string]*apiKeyRecord{
		hashed: {ID: "k", TenantID: "t", Scopes: []string{"ingest:write"}, HashedKey: hashed},
	}}
	auth := newAPIKeyAuthenticatorForTest(lookup, unreachableClient)

	principal, err := auth.Authenticate(newRequestWithKey(rawKey))
	if err != nil {
		t.Fatalf("expected authentication to succeed via Postgres despite an unreachable cache, got: %v", err)
	}
	if principal.TenantID != "t" {
		t.Errorf("expected TenantID %q, got %q", "t", principal.TenantID)
	}
}

// newAPIKeyCacheWithUnreachableRedis returns an apiKeyCache backed by a
// Redis client deliberately pointed at a port nothing listens on, with
// short, explicit timeouts so tests using it fail FAST (a refused TCP
// connection returns near-instantly) rather than hanging or waiting out
// a long default timeout. Used only by
// TestAPIKeyAuthenticator_CacheErrorFallsBackToPostgres to prove a dead
// cache never blocks or fails authentication.
func newAPIKeyCacheWithUnreachableRedis(t *testing.T) *apiKeyCache {
	t.Helper()
	client := redis.NewClient(&redis.Options{
		Addr:         "127.0.0.1:1", // no listener on this port -> immediate connection refused
		DialTimeout:  200 * time.Millisecond,
		ReadTimeout:  200 * time.Millisecond,
		WriteTimeout: 200 * time.Millisecond,
	})
	t.Cleanup(func() { client.Close() })
	return newAPIKeyCache(client, time.Minute)
}
