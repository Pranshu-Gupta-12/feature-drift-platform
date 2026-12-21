package authmiddleware

import (
	"context"
	"testing"
	"time"
)

// An unknown key is remembered for the short negative TTL: the second
// attempt fails without a PostgreSQL lookup (real Redis; skipped if
// unavailable).
func TestAPIKeyAuthenticator_UnknownKeyIsNegativelyCached(t *testing.T) {
	client := redisClientOrSkip(t)
	rawKey := "negative-cache-test-key"
	hashed := HashKey(rawKey)
	t.Cleanup(func() {
		client.Del(context.Background(), cacheKeyFor(hashed))
		client.Close()
	})
	client.Del(context.Background(), cacheKeyFor(hashed))

	cache := newAPIKeyCache(client, time.Minute)
	lookup := &fakeAPIKeyLookup{records: map[string]*apiKeyRecord{}}
	auth := newAPIKeyAuthenticatorForTest(lookup, cache)

	for i := 0; i < 3; i++ {
		if _, err := auth.Authenticate(newRequestWithKey(rawKey)); err != ErrAuthenticationFailed {
			t.Fatalf("attempt %d: expected ErrAuthenticationFailed, got %v", i, err)
		}
	}
	if lookup.calls != 1 {
		t.Fatalf("expected 1 PostgreSQL lookup for repeated unknown keys, got %d", lookup.calls)
	}
	ttl := client.TTL(context.Background(), cacheKeyFor(hashed)).Val()
	if ttl <= 0 || ttl > DefaultAPIKeyNegativeCacheTTL {
		t.Fatalf("negative entry TTL = %s, want (0, %s]", ttl, DefaultAPIKeyNegativeCacheTTL)
	}
}

func TestNewAPIKeyCache_NegativeTTLNeverExceedsTTL(t *testing.T) {
	if c := newAPIKeyCache(nil, 10*time.Second); c.negativeTTL != 10*time.Second {
		t.Fatalf("negativeTTL = %s, want 10s", c.negativeTTL)
	}
	if c := newAPIKeyCache(nil, time.Hour); c.negativeTTL != DefaultAPIKeyNegativeCacheTTL {
		t.Fatalf("negativeTTL = %s, want %s", c.negativeTTL, DefaultAPIKeyNegativeCacheTTL)
	}
}
