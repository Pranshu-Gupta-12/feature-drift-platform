package main

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newCacheFixture(t *testing.T) (*miniredis.Miniredis, *redisSchemaCache, *fakeRepo, *schemaResolver) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	cache := newRedisSchemaCache(rdb, 5*time.Minute)
	repo := newFakeRepo()
	return mr, cache, repo, &schemaResolver{cache: cache, repo: repo}
}

func TestSchemaCache_MissFallsBackToPostgresAndPopulatesRedis(t *testing.T) {
	mr, _, repo, res := newCacheFixture(t)
	key := schemaCacheKey(tenantA, versionA)
	if mr.Exists(key) {
		t.Fatal("precondition: cache should be empty")
	}
	s, err := res.Resolve(context.Background(), tenantA, versionA)
	if err != nil || s.ModelID != modelA {
		t.Fatalf("got (%+v, %v)", s, err)
	}
	if repo.Calls() != 1 {
		t.Fatalf("repo calls = %d, want 1 (PostgreSQL fallback)", repo.Calls())
	}
	if !mr.Exists(key) {
		t.Fatal("Redis was not populated after miss")
	}
	if ttl := mr.TTL(key); ttl != 5*time.Minute {
		t.Fatalf("TTL = %v, want 5m", ttl)
	}
}

func TestSchemaCache_HitSkipsPostgres(t *testing.T) {
	_, _, repo, res := newCacheFixture(t)
	ctx := context.Background()
	if _, err := res.Resolve(ctx, tenantA, versionA); err != nil {
		t.Fatal(err)
	}
	repo.err = errBoom // a hit must not touch PostgreSQL at all
	s, err := res.Resolve(ctx, tenantA, versionA)
	if err != nil || s.ModelVersionID != versionA {
		t.Fatalf("hit: got (%+v, %v)", s, err)
	}
	if repo.Calls() != 1 {
		t.Fatalf("repo calls = %d, want 1", repo.Calls())
	}
}

func TestSchemaCache_KeyIsTenantScoped(t *testing.T) {
	if schemaCacheKey(tenantA, versionA) == schemaCacheKey(tenantB, versionA) {
		t.Fatal("cache key must include the tenant")
	}
	mr, cache, repo, res := newCacheFixture(t)
	ctx := context.Background()
	// Tenant A's schema is cached...
	if _, err := res.Resolve(ctx, tenantA, versionA); err != nil {
		t.Fatal(err)
	}
	// ...tenant B asking for the same version id must miss the cache and
	// get RLS's answer (not found), never tenant A's cached schema.
	if _, ok, _ := cache.Get(ctx, tenantB, versionA); ok {
		t.Fatal("tenant B read tenant A's cache entry")
	}
	if _, err := res.Resolve(ctx, tenantB, versionA); err != ErrNotFound {
		t.Fatalf("tenant B: err = %v, want ErrNotFound", err)
	}
	if mr.Exists(schemaCacheKey(tenantB, versionA)) {
		t.Fatal("not-found must not be cached")
	}
	if repo.Calls() != 2 {
		t.Fatalf("repo calls = %d, want 2", repo.Calls())
	}
}

func TestSchemaCache_RedisDownFallsBackToPostgres(t *testing.T) {
	mr, _, repo, res := newCacheFixture(t)
	mr.Close()
	s, err := res.Resolve(context.Background(), tenantA, versionA)
	if err != nil || s.ModelID != modelA {
		t.Fatalf("got (%+v, %v)", s, err)
	}
	if repo.Calls() != 1 {
		t.Fatal("expected PostgreSQL fallback")
	}
}

func TestSchemaCache_CorruptEntryFallsBack(t *testing.T) {
	mr, _, repo, res := newCacheFixture(t)
	_ = mr.Set(schemaCacheKey(tenantA, versionA), `{"model_version_id":"`+versionB+`","model_id":"`+modelB+`"}`)
	s, err := res.Resolve(context.Background(), tenantA, versionA)
	if err != nil || s.ModelVersionID != versionA || repo.Calls() != 1 {
		t.Fatalf("got (%+v, %v, calls=%d)", s, err, repo.Calls())
	}
}
