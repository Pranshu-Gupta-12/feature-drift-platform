package delivery

import (
	"net/http"
	"testing"
	"time"
)

// NS-41: full jitter within [0, min(1h, 30s·2^(n−1))]; bounded Retry-After.
func TestRetryDelay(t *testing.T) {
	maxRnd := func(n int64) int64 { return n - 1 }
	zero := func(int64) int64 { return 0 }
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour}
	var sum time.Duration
	for i, w := range want {
		got := RetryDelay(i+1, 0, false, maxRnd)
		if got != w {
			t.Errorf("attempt %d: upper bound %v, want %v", i+1, got, w)
		}
		if RetryDelay(i+1, 0, false, zero) != 0 {
			t.Errorf("attempt %d: full jitter must reach 0", i+1)
		}
		if i < MaxAttempts-1 {
			sum += got
		}
	}
	if sum != 3810*time.Second {
		t.Fatalf("sum of upper bounds for 7 retries = %v, want 3810s", sum)
	}
	for i := 0; i < 1000; i++ {
		if d := RetryDelay(3, 0, false, nil); d < 0 || d > 2*time.Minute {
			t.Fatalf("random delay out of range: %v", d)
		}
	}
	if d := RetryDelay(1, 10*time.Minute, true, zero); d != 10*time.Minute {
		t.Fatalf("Retry-After raises the delay: %v", d)
	}
	if d := RetryDelay(1, 5*time.Hour, true, zero); d != time.Hour {
		t.Fatalf("Retry-After capped at 1h: %v", d)
	}
	if d := RetryDelay(5, time.Second, true, maxRnd); d != 8*time.Minute {
		t.Fatalf("a small Retry-After never lowers the delay: %v", d)
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	cases := map[string]struct {
		d  time.Duration
		ok bool
	}{
		"120":   {120 * time.Second, true},
		"0":     {0, false},
		"-3":    {0, false},
		"abc":   {0, false},
		"":      {0, false},
		"99999": {time.Hour, true},
		now.Add(90 * time.Second).Format(http.TimeFormat): {90 * time.Second, true},
		now.Add(-time.Minute).Format(http.TimeFormat):     {0, false},
		now.Add(48 * time.Hour).Format(http.TimeFormat):   {time.Hour, true},
	}
	for in, w := range cases {
		d, ok := ParseRetryAfter(in, now)
		if d != w.d || ok != w.ok {
			t.Errorf("%q: %v %v, want %v %v", in, d, ok, w.d, w.ok)
		}
	}
}
