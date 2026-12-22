package authmiddleware

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

// ErrAuthenticationFailed is returned by APIKeyAuthenticator.Authenticate
// for EVERY failure case — missing header, key not found, and revoked
// key all return this exact same error value. This implements the
// approved requirement not to "expose whether a supplied key exists
// through different error messages": no caller of Authenticate can
// distinguish "wrong key" from "revoked key" from "no key supplied" by
// inspecting the returned error.
var ErrAuthenticationFailed = errors.New("authmiddleware: authentication failed")

// apiKeyHeader is the header this Authenticator reads the raw API key
// from. Fixed by packages/schema-contracts/openapi/openapi.yaml's
// securitySchemes.ApiKeyAuth (Task 4) — not a new decision made here.
const apiKeyHeader = "X-Api-Key"

// APIKeyAuthenticator is the concrete Authenticator (see
// authenticator.go) for machine/service credentials (EDD §22). It
// implements exactly the approved flow:
//
//	X-Api-Key header -> extract raw key -> SHA-256 -> Redis lookup
//	-> cache miss -> PostgreSQL lookup via the narrow SECURITY DEFINER
//	function -> constant-time verification -> revoked_at check
//	-> construct Principal
//
// It satisfies the Authenticator interface Task 8 already defines and
// does not modify or duplicate Principal, Authenticator, Middleware, or
// the context helpers.
type APIKeyAuthenticator struct {
	lookup apiKeyLookup
	cache  *apiKeyCache
	now    func() time.Time // nil: time.Now (tests may replace)
}

// revokedAt reports whether a key whose revoked_at is t is revoked at now.
// Task 35 (ADR-0025): a rotated key keeps working until its revoked_at, the
// end of the rotation window (EDD §22 "two active keys during rotation
// window"); a revoked key has revoked_at = the time of revocation.
func (a *APIKeyAuthenticator) revokedAt(t *time.Time) bool {
	if t == nil {
		return false
	}
	now := time.Now
	if a.now != nil {
		now = a.now
	}
	return !now().Before(*t)
}

// NewAPIKeyAuthenticator constructs an APIKeyAuthenticator backed by a
// real PostgreSQL connection pool and a real Redis client. ttl is the
// Redis cache TTL for validated results; pass 0 to use
// DefaultAPIKeyCacheTTL (5 minutes, the approved development default).
func NewAPIKeyAuthenticator(pool *pgxpool.Pool, redisClient *redis.Client, ttl time.Duration) *APIKeyAuthenticator {
	return &APIKeyAuthenticator{
		lookup: newPgxAPIKeyLookup(pool),
		cache:  newAPIKeyCache(redisClient, ttl),
	}
}

// newAPIKeyAuthenticatorForTest constructs an APIKeyAuthenticator over
// an arbitrary apiKeyLookup (typically a fake) and an optional cache,
// for unit tests that should not require a real PostgreSQL connection.
// Unexported: this is test-support wiring, not part of the package's
// public surface.
func newAPIKeyAuthenticatorForTest(lookup apiKeyLookup, cache *apiKeyCache) *APIKeyAuthenticator {
	return &APIKeyAuthenticator{lookup: lookup, cache: cache}
}

// Authenticate implements Authenticator (authenticator.go).
func (a *APIKeyAuthenticator) Authenticate(r *http.Request) (*Principal, error) {
	rawKey := r.Header.Get(apiKeyHeader)
	if rawKey == "" {
		return nil, ErrAuthenticationFailed
	}

	hashedKey := HashKey(rawKey)
	ctx := r.Context()

	// Cache-first (EDD §22: API-key validation on the hot path is
	// "cache-first (Redis, TTL-based invalidation on revoke) — never a
	// synchronous Postgres lookup per ingestion request").
	if a.cache != nil {
		if cached, ok, err := a.cache.Get(ctx, hashedKey); err == nil && ok {
			if cached.Revoked || cached.Unknown || a.revokedAt(cached.RevokeAt) {
				return nil, ErrAuthenticationFailed
			}
			return &Principal{
				TenantID:   cached.TenantID,
				Subject:    cached.ID,
				Role:       "", // API keys never carry a human RBAC role — see README.md
				Scopes:     cached.Scopes,
				AuthMethod: "api_key",
			}, nil
		}
		// A cache error or miss falls straight through to PostgreSQL.
		// A cache error must never itself cause an authentication
		// failure — Redis is a pure performance cache; PostgreSQL
		// remains the source of truth regardless of cache health.
	}

	record, err := a.lookup.LookupByHash(ctx, hashedKey)
	if err != nil {
		return nil, ErrAuthenticationFailed // lookup errors are never cached
	}
	if record == nil {
		// r7: remember the miss briefly so repeated bad keys do not each
		// cost a PostgreSQL lookup. Best effort, like Set below.
		if a.cache != nil {
			_ = a.cache.SetUnknown(ctx, hashedKey)
		}
		return nil, ErrAuthenticationFailed
	}

	// Constant-time verification: the lookup already matched by exact
	// hash equality (SQL WHERE hashed_key = ...), but this explicit,
	// application-level comparison is the authoritative security
	// decision required by the EDD ("verified via constant-time
	// comparison"), not the SQL equality operator's own timing
	// behavior.
	if subtle.ConstantTimeCompare([]byte(hashedKey), []byte(record.HashedKey)) != 1 {
		return nil, ErrAuthenticationFailed
	}

	revoked := a.revokedAt(record.RevokedAt)

	if a.cache != nil {
		// Cache the RESULT (valid or revoked) regardless of outcome.
		// Caching a revoked result lets a repeated request against an
		// already-known-revoked key fail fast from cache. Caching a
		// valid result is what later produces the documented bounded
		// staleness window if the key is revoked afterward — see
		// DefaultAPIKeyCacheTTL's comment.
		_ = a.cache.Set(ctx, hashedKey, &cachedAPIKeyResult{
			ID:       record.ID,
			TenantID: record.TenantID,
			Scopes:   record.Scopes,
			Revoked:  revoked,
			// Task 35: a key in its rotation window is cached as valid with
			// the window's end, so the cache stops it on time.
			RevokeAt: record.RevokedAt,
		})
		// A cache WRITE failure must not fail authentication either —
		// same reasoning as the read path above.
	}

	if revoked {
		return nil, ErrAuthenticationFailed
	}

	return &Principal{
		TenantID:   record.TenantID,
		Subject:    record.ID,
		Role:       "",
		Scopes:     record.Scopes,
		AuthMethod: "api_key",
	}, nil
}
