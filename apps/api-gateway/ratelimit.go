package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/redis/go-redis/v9"
)

// Rate limiting (Task 23, ADR-0013; EDD §27.4, §28.5): token buckets in
// Redis, one per tenant and one per API key. A request needs one token in
// every bucket that applies to it; when any bucket is empty nothing is
// taken and the caller is told how long to wait.

// bucketLimit is a token bucket: Rate tokens per second, at most Burst.
type bucketLimit struct {
	Rate  float64
	Burst float64
}

func (l bucketLimit) valid() bool { return l.Rate > 0 && l.Burst >= 1 }

// limitDecision is the outcome of one rate-limit check.
type limitDecision struct {
	Allowed    bool
	RetryAfter time.Duration // set when !Allowed
}

// rateLimiter checks the buckets for one request.
type rateLimiter interface {
	Allow(ctx context.Context, tenantID, apiKeyID string) (limitDecision, error)
}

// tokenBucketScript refills and takes atomically, across every gateway
// replica. KEYS: bucket keys. ARGV: now (ms), then rate (tokens/s) and
// burst per key. Each bucket is a hash {tokens, ts}; it expires after it
// would be full again, so idle tenants cost nothing. Returns {1, 0} when a
// token was taken from every bucket, else {0, wait_ms} and takes nothing.
const tokenBucketScript = `
local now = tonumber(ARGV[1])
local tokens = {}
local wait = 0
for i, key in ipairs(KEYS) do
  local rate = tonumber(ARGV[2 * i])
  local burst = tonumber(ARGV[2 * i + 1])
  local state = redis.call('HMGET', key, 'tokens', 'ts')
  local t = tonumber(state[1])
  local ts = tonumber(state[2])
  if t == nil or ts == nil then
    t = burst
    ts = now
  end
  local elapsed = now - ts
  if elapsed < 0 then elapsed = 0 end
  t = math.min(burst, t + elapsed * rate / 1000)
  tokens[i] = t
  if t < 1 then
    local w = math.ceil((1 - t) * 1000 / rate)
    if w > wait then wait = w end
  end
end
if wait > 0 then
  return {0, wait}
end
for i, key in ipairs(KEYS) do
  local rate = tonumber(ARGV[2 * i])
  local burst = tonumber(ARGV[2 * i + 1])
  local t = tokens[i] - 1
  redis.call('HSET', key, 'tokens', tostring(t), 'ts', tostring(now))
  redis.call('PEXPIRE', key, math.ceil((burst - t) * 1000 / rate) + 1000)
end
return {1, 0}
`

// redisLimiter is the production rateLimiter.
type redisLimiter struct {
	client *redis.Client
	script *redis.Script
	tenant bucketLimit
	key    bucketLimit
	now    func() time.Time
}

func newRedisLimiter(client *redis.Client, tenant, key bucketLimit) (*redisLimiter, error) {
	if !tenant.valid() || !key.valid() {
		return nil, errors.New("rate limits must have rate > 0 and burst >= 1")
	}
	return &redisLimiter{client: client, script: redis.NewScript(tokenBucketScript), tenant: tenant, key: key, now: time.Now}, nil
}

// Allow checks the tenant bucket, and the API key's bucket when the
// principal is an API key (apiKeyID non-empty).
func (l *redisLimiter) Allow(ctx context.Context, tenantID, apiKeyID string) (limitDecision, error) {
	keys := []string{"gw:rl:t:" + tenantID}
	args := []interface{}{l.now().UnixMilli(), l.tenant.Rate, l.tenant.Burst}
	if apiKeyID != "" {
		keys = append(keys, "gw:rl:k:"+apiKeyID)
		args = append(args, l.key.Rate, l.key.Burst)
	}
	res, err := l.script.Run(ctx, l.client, keys, args...).Int64Slice()
	if err != nil {
		return limitDecision{}, fmt.Errorf("rate limit: %w", err)
	}
	if len(res) != 2 {
		return limitDecision{}, errors.New("rate limit: unexpected script result")
	}
	if res[0] == 1 {
		return limitDecision{Allowed: true}, nil
	}
	return limitDecision{RetryAfter: time.Duration(res[1]) * time.Millisecond}, nil
}

// retryAfterSeconds is the Retry-After value: whole seconds, at least 1.
func retryAfterSeconds(d time.Duration) int {
	s := int(math.Ceil(d.Seconds()))
	if s < 1 {
		return 1
	}
	return s
}
