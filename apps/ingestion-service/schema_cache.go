package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/redis/go-redis/v9"
)

// DefaultSchemaCacheTTL matches packages/auth-middleware's
// DefaultAPIKeyCacheTTL (5 minutes) — the project's existing TTL for
// hot-path Redis config caching (EDD §17, §22). Schemas are effectively
// immutable per model version (the registry's PATCH only changes
// status). Since r7 the entry also carries that status, so a version
// deprecated in the registry stops accepting predictions within the TTL.
const DefaultSchemaCacheTTL = 5 * time.Minute

// schemaCacheKey is tenant-scoped: the tenant id is part of the key, so
// a lookup made under tenant B can never read an entry written under
// tenant A even for the same model_version_id. Both components are
// validated UUIDs before reaching here, so neither can contain ':'.
func schemaCacheKey(tenantID, modelVersionID string) string {
	// v2 (r7): entries now carry the version status; v1 entries are ignored.
	return "ingestion:schema:v2:" + tenantID + ":" + modelVersionID
}

// SchemaCache is the Redis-backed read-through cache contract.
type SchemaCache interface {
	Get(ctx context.Context, tenantID, modelVersionID string) (*ModelVersionSchema, bool, error)
	Set(ctx context.Context, tenantID, modelVersionID string, schema *ModelVersionSchema) error
}

// redisSchemaCache uses the same go-redis v9 client conventions as
// packages/auth-middleware/apikey_cache.go (JSON value, SET with TTL,
// redis.Nil == miss).
type redisSchemaCache struct {
	client *redis.Client
	ttl    time.Duration
}

func newRedisSchemaCache(client *redis.Client, ttl time.Duration) *redisSchemaCache {
	if ttl <= 0 {
		ttl = DefaultSchemaCacheTTL
	}
	return &redisSchemaCache{client: client, ttl: ttl}
}

func (c *redisSchemaCache) Get(ctx context.Context, tenantID, modelVersionID string) (*ModelVersionSchema, bool, error) {
	val, err := c.client.Get(ctx, schemaCacheKey(tenantID, modelVersionID)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var s ModelVersionSchema
	if err := json.Unmarshal(val, &s); err != nil {
		return nil, false, fmt.Errorf("decode cached schema: %w", err)
	}
	// Defense in depth: the key already binds the version id; a value
	// that disagrees is treated as corrupt rather than trusted.
	if s.ModelVersionID != modelVersionID {
		return nil, false, errors.New("cached schema does not match its key")
	}
	return &s, true, nil
}

func (c *redisSchemaCache) Set(ctx context.Context, tenantID, modelVersionID string, schema *ModelVersionSchema) error {
	data, err := json.Marshal(schema)
	if err != nil {
		return err
	}
	return c.client.Set(ctx, schemaCacheKey(tenantID, modelVersionID), data, c.ttl).Err()
}

// schemaResolver implements cache-first lookup with PostgreSQL as the
// source of truth:
//
//	Redis hit  → use cached schema
//	Redis miss → PostgreSQL (RLS-scoped) → populate Redis → use schema
//
// A Redis error is treated as a miss (fall through to PostgreSQL) so a
// cache outage degrades latency, not availability. Not-found results
// are never cached, so a newly registered version is usable immediately.
type schemaResolver struct {
	cache SchemaCache
	repo  Repository
}

func (r *schemaResolver) Resolve(ctx context.Context, tenantID, modelVersionID string) (*ModelVersionSchema, error) {
	if r.cache != nil {
		s, ok, err := r.cache.Get(ctx, tenantID, modelVersionID)
		if err != nil {
			log.Printf("ingestion-service: schema cache read failed, falling back to PostgreSQL: %v", err)
		} else if ok {
			return s, nil
		}
	}

	s, err := r.repo.GetModelVersionSchema(ctx, tenantID, modelVersionID)
	if err != nil {
		return nil, err
	}

	if r.cache != nil {
		if err := r.cache.Set(ctx, tenantID, modelVersionID, s); err != nil {
			log.Printf("ingestion-service: schema cache populate failed: %v", err)
		}
	}
	return s, nil
}
