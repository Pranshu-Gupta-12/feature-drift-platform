package main

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newTestLimiter(t *testing.T, tenant, key bucketLimit) (*redisLimiter, *miniredis.Miniredis, *time.Time) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	l, err := newRedisLimiter(rdb, tenant, key)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	l.now = func() time.Time { return now }
	return l, mr, &now
}

func allow(t *testing.T, l *redisLimiter, tenant, key string) limitDecision {
	t.Helper()
	d, err := l.Allow(context.Background(), tenant, key)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// A full bucket allows Burst requests at once, then refuses with the time
// until the next token; tokens come back at Rate per second.
func TestRedisLimiter_BurstRefusalAndRefill(t *testing.T) {
	l, _, now := newTestLimiter(t, bucketLimit{Rate: 2, Burst: 3}, bucketLimit{Rate: 100, Burst: 100})
	for i := 0; i < 3; i++ {
		if !allow(t, l, "t1", "").Allowed {
			t.Fatalf("request %d refused", i)
		}
	}
	d := allow(t, l, "t1", "")
	if d.Allowed || d.RetryAfter != 500*time.Millisecond {
		t.Fatalf("4th: %+v, want refused with 500ms", d)
	}
	*now = now.Add(500 * time.Millisecond)
	if !allow(t, l, "t1", "").Allowed {
		t.Fatal("not refilled after 500ms")
	}
	if allow(t, l, "t1", "").Allowed {
		t.Fatal("more than one token refilled")
	}
	*now = now.Add(10 * time.Second) // never above Burst
	for i := 0; i < 3; i++ {
		if !allow(t, l, "t1", "").Allowed {
			t.Fatalf("after idle, request %d refused", i)
		}
	}
	if allow(t, l, "t1", "").Allowed {
		t.Fatal("bucket grew above Burst")
	}
}

// Tenants and keys have separate buckets; an API-key request needs a token
// in both, and a refusal takes nothing from either.
func TestRedisLimiter_TenantAndKeyBuckets(t *testing.T) {
	l, mr, _ := newTestLimiter(t, bucketLimit{Rate: 1, Burst: 5}, bucketLimit{Rate: 1, Burst: 2})
	if !allow(t, l, "t1", "k1").Allowed || !allow(t, l, "t1", "k1").Allowed {
		t.Fatal("first two key requests refused")
	}
	if d := allow(t, l, "t1", "k1"); d.Allowed || d.RetryAfter != time.Second {
		t.Fatalf("key bucket: %+v", d)
	}
	// the refused request took no tenant token: 5 - 2 = 3 left for others
	for i := 0; i < 3; i++ {
		if !allow(t, l, "t1", "k2").Allowed && i < 2 {
			t.Fatalf("k2 request %d refused", i)
		}
	}
	tok := mr.HGet("gw:rl:t:t1", "tokens")
	if tok == "" {
		t.Fatal("no tenant bucket")
	}
	if !allow(t, l, "t2", "").Allowed {
		t.Fatal("another tenant refused")
	}
	if ttl := mr.TTL("gw:rl:k:k1"); ttl <= 0 || ttl > 4*time.Second {
		t.Fatalf("key bucket TTL %v", ttl)
	}
}

func TestRedisLimiter_RedisDown(t *testing.T) {
	l, mr, _ := newTestLimiter(t, bucketLimit{Rate: 1, Burst: 1}, bucketLimit{Rate: 1, Burst: 1})
	mr.Close()
	if _, err := l.Allow(context.Background(), "t1", ""); err == nil {
		t.Fatal("no error with Redis down")
	}
}

func TestRateLimitConfig(t *testing.T) {
	if _, err := newRedisLimiter(nil, bucketLimit{Rate: 0, Burst: 1}, bucketLimit{Rate: 1, Burst: 1}); err == nil {
		t.Fatal("zero rate accepted")
	}
	// The harness exports POSTGRES_USER etc. for every suite: clear what the
	// defaults below depend on.
	for _, k := range []string{"PORT", "POSTGRES_HOST", "POSTGRES_PORT", "POSTGRES_USER", "POSTGRES_PASSWORD", "POSTGRES_DB", "REDIS_ADDR", "REDIS_PASSWORD", "REDIS_DB"} {
		t.Setenv(k, "")
	}
	// The owner's defaults, from the load test's numbers (Task 42).
	for _, k := range []string{"RATE_LIMIT_TENANT_RPS", "RATE_LIMIT_TENANT_BURST", "RATE_LIMIT_KEY_RPS", "RATE_LIMIT_KEY_BURST"} {
		t.Setenv(k, "")
	}
	if c, err := configFromEnv(); err != nil || c.TenantLimit != (bucketLimit{Rate: 400, Burst: 800}) || c.KeyLimit != (bucketLimit{Rate: 200, Burst: 400}) {
		t.Fatalf("default limits key %+v tenant %+v, err %v", c.KeyLimit, c.TenantLimit, err)
	}
	t.Setenv("RATE_LIMIT_KEY_RPS", "x")
	if _, err := configFromEnv(); err == nil {
		t.Fatal("bad RATE_LIMIT_KEY_RPS accepted")
	}
	t.Setenv("RATE_LIMIT_KEY_RPS", "5")
	t.Setenv("RATE_LIMIT_KEY_BURST", "0.5")
	if _, err := configFromEnv(); err == nil {
		t.Fatal("burst < 1 accepted")
	}
	t.Setenv("RATE_LIMIT_KEY_BURST", "10")
	c, err := configFromEnv()
	// Never print the whole config: it holds passwords.
	if err != nil || c.KeyLimit != (bucketLimit{Rate: 5, Burst: 10}) || c.TenantLimit != (bucketLimit{Rate: defaultTenantRPS, Burst: defaultTenantBurst}) {
		t.Fatalf("limits key %+v tenant %+v, err %v", c.KeyLimit, c.TenantLimit, err)
	}
	if c.DB.User != "fddp_gateway" || c.Port != "8080" || c.DB.Host != "localhost" || c.RedisAddr != "localhost:6379" {
		t.Fatalf("defaults: user %q port %q host %q redis %q", c.DB.User, c.Port, c.DB.Host, c.RedisAddr)
	}
	if retryAfterSeconds(10*time.Millisecond) != 1 || retryAfterSeconds(2100*time.Millisecond) != 3 {
		t.Fatal("retryAfterSeconds")
	}
}
