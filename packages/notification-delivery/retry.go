package delivery

import (
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Retry policy (OD-10, approved scope §9).
const (
	// MaxAttempts includes the first send: at most 7 retries.
	MaxAttempts = 8
	BaseDelay   = 30 * time.Second
	MaxDelay    = time.Hour
)

// RetryDelay returns the delay after failed attempt n (1-based):
// full jitter over [0, min(MaxDelay, BaseDelay·2^(n−1))]; a usable
// Retry-After raises it to at most MaxDelay. rnd(n) must return a value in
// [0, n); nil uses math/rand/v2.
func RetryDelay(failedAttempt int, retryAfter time.Duration, hasRetryAfter bool, rnd func(int64) int64) time.Duration {
	if failedAttempt < 1 {
		failedAttempt = 1
	}
	ceiling := BaseDelay
	for i := 1; i < failedAttempt && ceiling < MaxDelay; i++ {
		ceiling *= 2
	}
	if ceiling > MaxDelay {
		ceiling = MaxDelay
	}
	if rnd == nil {
		rnd = rand.Int64N
	}
	d := time.Duration(rnd(int64(ceiling) + 1))
	if hasRetryAfter && retryAfter > 0 {
		ra := min(retryAfter, MaxDelay)
		d = max(d, ra)
	}
	return d
}

// ParseRetryAfter accepts delta-seconds or an HTTP-date. Negative,
// unparseable or past values are ignored (ok = false).
func ParseRetryAfter(v string, now time.Time) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		if n <= 0 {
			return 0, false
		}
		if n > int64(MaxDelay/time.Second) {
			n = int64(MaxDelay / time.Second)
		}
		return time.Duration(n) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		d := t.Sub(now)
		if d <= 0 {
			return 0, false
		}
		return min(d, MaxDelay), true
	}
	return 0, false
}
