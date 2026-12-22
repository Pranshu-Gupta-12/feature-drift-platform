package authmiddleware

// Task 35 (ADR-0025): a rotated key keeps working until its revoked_at, the
// end of the rotation window (EDD §22 "two active keys during rotation
// window"), from PostgreSQL and from the cache; from that instant on it is
// refused. A key revoked "now" is refused at once, as before.

import (
	"context"
	"testing"
	"time"
)

func TestAPIKeyRotation_KeyWorksUntilItsRevokedAt(t *testing.T) {
	raw := "rotating-raw-key"
	hashed := HashKey(raw)
	clock := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	end := clock.Add(24 * time.Hour)
	lookup := &fakeAPIKeyLookup{records: map[string]*apiKeyRecord{
		hashed: {ID: "old-key", TenantID: "tenant-1", Scopes: []string{"ingest"}, HashedKey: hashed, RevokedAt: &end},
	}}
	auth := newAPIKeyAuthenticatorForTest(lookup, nil)
	auth.now = func() time.Time { return clock }

	if p, err := auth.Authenticate(newRequestWithKey(raw)); err != nil || p.Subject != "old-key" {
		t.Fatalf("inside the window: %v %+v", err, p)
	}
	clock = end.Add(-time.Second)
	if _, err := auth.Authenticate(newRequestWithKey(raw)); err != nil {
		t.Fatalf("one second before the end: %v", err)
	}
	clock = end
	if _, err := auth.Authenticate(newRequestWithKey(raw)); err != ErrAuthenticationFailed {
		t.Fatalf("at the end of the window: %v", err)
	}
}

func TestAPIKeyRotation_CachedResultStopsAtTheWindowEnd(t *testing.T) {
	client := redisClientOrSkip(t)
	raw := "rotating-cached-raw-key"
	hashed := HashKey(raw)
	t.Cleanup(func() {
		client.Del(context.Background(), cacheKeyFor(hashed))
		client.Close()
	})
	cache := newAPIKeyCache(client, time.Hour)
	clock := time.Now()
	end := clock.Add(time.Minute)
	lookup := &fakeAPIKeyLookup{records: map[string]*apiKeyRecord{
		hashed: {ID: "old-key", TenantID: "tenant-1", Scopes: []string{"ingest"}, HashedKey: hashed, RevokedAt: &end},
	}}
	auth := newAPIKeyAuthenticatorForTest(lookup, cache)
	auth.now = func() time.Time { return clock }

	if _, err := auth.Authenticate(newRequestWithKey(raw)); err != nil {
		t.Fatalf("first request (from PostgreSQL): %v", err)
	}
	calls := lookup.calls
	if _, err := auth.Authenticate(newRequestWithKey(raw)); err != nil || lookup.calls != calls {
		t.Fatalf("second request should be a cache hit: %v, lookups %d -> %d", err, calls, lookup.calls)
	}
	clock = end
	if _, err := auth.Authenticate(newRequestWithKey(raw)); err != ErrAuthenticationFailed || lookup.calls != calls {
		t.Fatalf("the cached result outlived the window: %v (lookups %d -> %d)", err, calls, lookup.calls)
	}
}
