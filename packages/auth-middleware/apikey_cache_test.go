package authmiddleware

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// These tests connect to a REAL Redis instance (as provisioned by
// Task 3's tools/local-dev-stack). They are skipped, not failed, if no
// reachable Redis is configured.

func testRedisAddr() string {
	if addr := os.Getenv("TEST_REDIS_ADDR"); addr != "" {
		return addr
	}
	return "localhost:6379"
}

func redisClientOrSkip(t *testing.T) *redis.Client {
	t.Helper()
	client := redis.NewClient(&redis.Options{Addr: testRedisAddr()})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		client.Close()
		t.Skipf("skipping: Redis not reachable at %s: %v", testRedisAddr(), err)
	}
	return client
}

func TestAPIKeyCache_SetThenGet_CacheHit(t *testing.T) {
	client := redisClientOrSkip(t)

	cache := newAPIKeyCache(client, time.Minute)
	ctx := context.Background()
	hashedKey := sha256Hex("cache-test-key-1")

	t.Cleanup(func() {
		client.Del(context.Background(), cacheKeyFor(hashedKey))
		client.Close()
	})

	want := &cachedAPIKeyResult{
		ID:       "key-id-1",
		TenantID: "tenant-1",
		Scopes:   []string{"ingest:write"},
		Revoked:  false,
	}
	if err := cache.Set(ctx, hashedKey, want); err != nil {
		t.Fatalf("Set returned an error: %v", err)
	}

	got, ok, err := cache.Get(ctx, hashedKey)
	if err != nil {
		t.Fatalf("Get returned an error: %v", err)
	}
	if !ok {
		t.Fatal("expected a cache hit after Set, got a miss")
	}
	if got.ID != want.ID || got.TenantID != want.TenantID || got.Revoked != want.Revoked {
		t.Errorf("cached result mismatch: got %+v, want %+v", got, want)
	}
	if len(got.Scopes) != 1 || got.Scopes[0] != "ingest:write" {
		t.Errorf("cached scopes mismatch: got %v", got.Scopes)
	}
}

func TestAPIKeyCache_Get_CacheMissForUnknownKey(t *testing.T) {
	client := redisClientOrSkip(t)
	defer client.Close()

	cache := newAPIKeyCache(client, time.Minute)
	_, ok, err := cache.Get(context.Background(), sha256Hex("never-cached-key"))
	if err != nil {
		t.Fatalf("Get returned an error on a genuine miss: %v", err)
	}
	if ok {
		t.Fatal("expected a cache miss for a key that was never set")
	}
}

func TestAPIKeyCache_CacheKey_DerivedFromHashNotRawKey(t *testing.T) {
	hashedKey := sha256Hex("some-raw-key")
	got := cacheKeyFor(hashedKey)
	want := "apikey:" + hashedKey
	if got != want {
		t.Fatalf("cacheKeyFor: got %q, want %q", got, want)
	}
}

func TestAPIKeyCache_TTLExpiry(t *testing.T) {
	client := redisClientOrSkip(t)

	// A very short TTL so the test doesn't need to wait long.
	cache := newAPIKeyCache(client, 500*time.Millisecond)
	ctx := context.Background()
	hashedKey := sha256Hex("ttl-test-key")
	t.Cleanup(func() {
		client.Del(context.Background(), cacheKeyFor(hashedKey))
		client.Close()
	})

	if err := cache.Set(ctx, hashedKey, &cachedAPIKeyResult{ID: "x", TenantID: "y"}); err != nil {
		t.Fatalf("Set returned an error: %v", err)
	}

	_, ok, _ := cache.Get(ctx, hashedKey)
	if !ok {
		t.Fatal("expected a cache hit immediately after Set")
	}

	time.Sleep(700 * time.Millisecond)

	_, ok, _ = cache.Get(ctx, hashedKey)
	if ok {
		t.Fatal("expected the cache entry to have expired after its TTL elapsed")
	}
}

func TestAPIKeyCache_NeverStoresRawKey(t *testing.T) {
	// Structural proof: apiKeyCache.Set's signature only accepts a
	// cachedAPIKeyResult (ID/TenantID/Scopes/Revoked) — there is no
	// parameter through which a raw key could be passed, and
	// cachedAPIKeyResult itself has no field for one. This test
	// exercises Set/Get and inspects the raw Redis value directly to
	// confirm no raw-key-shaped data appears in what's actually stored.
	client := redisClientOrSkip(t)

	rawKey := "must-never-appear-in-redis-raw-key-XYZ123"
	hashedKey := HashKey(rawKey)
	t.Cleanup(func() {
		client.Del(context.Background(), cacheKeyFor(hashedKey))
		client.Close()
	})

	cache := newAPIKeyCache(client, time.Minute)
	ctx := context.Background()
	if err := cache.Set(ctx, hashedKey, &cachedAPIKeyResult{ID: "k1", TenantID: "t1", Scopes: []string{"ingest:write"}}); err != nil {
		t.Fatalf("Set returned an error: %v", err)
	}

	raw, err := client.Get(ctx, cacheKeyFor(hashedKey)).Result()
	if err != nil {
		t.Fatalf("failed to read raw Redis value: %v", err)
	}
	if contains(raw, rawKey) {
		t.Fatalf("raw API key value was found inside the stored Redis payload: %q", raw)
	}
}

func contains(haystack, needle string) bool {
	return len(needle) > 0 && (func() bool {
		for i := 0; i+len(needle) <= len(haystack); i++ {
			if haystack[i:i+len(needle)] == needle {
				return true
			}
		}
		return false
	})()
}
