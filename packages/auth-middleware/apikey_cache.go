package authmiddleware

import (
	"context"
	"encoding/json"
	"time"

	"github.com/redis/go-redis/v9"
)

// DefaultAPIKeyCacheTTL is the default cache lifetime for a validated
// API-key lookup result. EDD §22 requires Redis caching to use
// "TTL-based invalidation on revoke" — meaning a key that was cached as
// valid BEFORE being revoked remains authenticatable from cache for up
// to this TTL after revocation. That is a deliberate, EDD-accepted
// bounded staleness window, not a bug — see apikey_authenticator_test.go
// for a test that exercises this exact scenario. 5 minutes is the
// default DEVELOPMENT value (per approved Task 9 scope); production
// deployments may configure a different TTL via NewAPIKeyAuthenticator.
const DefaultAPIKeyCacheTTL = 5 * time.Minute

// DefaultAPIKeyNegativeCacheTTL is how long an UNKNOWN key hash (no row
// in PostgreSQL) is remembered, so a client retrying a bad key does not
// cost a PostgreSQL lookup per request (r7). It is short because a key
// created after a failed attempt with the same value would otherwise be
// refused for this long; keys are 32 random bytes, so that is theoretical.
const DefaultAPIKeyNegativeCacheTTL = 30 * time.Second

// cachedAPIKeyResult is what is actually stored in Redis: the
// authentication RESULT (an already-hashed key's outcome), never the
// raw API key, which this package never transmits to Redis in any
// form.
type cachedAPIKeyResult struct {
	ID       string   `json:"id"`
	TenantID string   `json:"tenant_id"`
	Scopes   []string `json:"scopes"`
	Revoked  bool     `json:"revoked"`
	// RevokeAt (Task 35): the key's revoked_at when it is still in the
	// future (a rotation window); the cached result is refused from then on.
	RevokeAt *time.Time `json:"revoke_at,omitempty"`
	// Unknown marks a negative entry: the hash matched no API key.
	Unknown bool `json:"unknown,omitempty"`
}

// apiKeyCache wraps Redis as a pure cache in front of apiKeyLookup.
// PostgreSQL remains the source of truth at all times — this type only
// ever short-circuits a lookup that would otherwise hit PostgreSQL; it
// never independently decides anything a PostgreSQL lookup wouldn't
// have decided, and a Redis error never itself causes an authentication
// failure (see apikey_authenticator.go).
type apiKeyCache struct {
	client      *redis.Client
	ttl         time.Duration
	negativeTTL time.Duration
}

func newAPIKeyCache(client *redis.Client, ttl time.Duration) *apiKeyCache {
	if ttl <= 0 {
		ttl = DefaultAPIKeyCacheTTL
	}
	neg := DefaultAPIKeyNegativeCacheTTL
	if neg > ttl {
		neg = ttl
	}
	return &apiKeyCache{client: client, ttl: ttl, negativeTTL: neg}
}

// cacheKeyFor derives the Redis key from the API key's HASH — never
// from the raw key, which is never given to Redis in any form. Matches
// the approved "apikey:<sha256>" scheme.
func cacheKeyFor(hashedKey string) string {
	return "apikey:" + hashedKey
}

// Get returns the cached result for hashedKey. The second return value
// is false on a cache miss (not an error); the error return is only
// for genuine Redis/deserialization failures.
func (c *apiKeyCache) Get(ctx context.Context, hashedKey string) (*cachedAPIKeyResult, bool, error) {
	val, err := c.client.Get(ctx, cacheKeyFor(hashedKey)).Result()
	if err == redis.Nil {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}

	var result cachedAPIKeyResult
	if err := json.Unmarshal([]byte(val), &result); err != nil {
		return nil, false, err
	}
	return &result, true, nil
}

// Set stores result under hashedKey's cache key with this cache's TTL.
func (c *apiKeyCache) Set(ctx context.Context, hashedKey string, result *cachedAPIKeyResult) error {
	data, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return c.client.Set(ctx, cacheKeyFor(hashedKey), data, c.ttl).Err()
}

// SetUnknown remembers, for negativeTTL, that hashedKey matches no API key.
func (c *apiKeyCache) SetUnknown(ctx context.Context, hashedKey string) error {
	data, err := json.Marshal(&cachedAPIKeyResult{Unknown: true})
	if err != nil {
		return err
	}
	return c.client.Set(ctx, cacheKeyFor(hashedKey), data, c.negativeTTL).Err()
}
