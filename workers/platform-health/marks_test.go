package main

import (
	"fmt"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

func at(seconds int) time.Time { return t0.Add(time.Duration(seconds) * time.Second) }

// The oldest waiting record is the first one the program has not confirmed;
// each workspace has its own.
func TestMarks_OldestWaitingPerWorkspace(t *testing.T) {
	m := newMarks()
	m.add("a", 0, at(0))
	m.add("b", 1, at(30))
	m.add("a", 2, at(60))
	m.add("b", 3, at(90))
	for _, c := range []struct {
		confirmed int64
		a, b      time.Time
	}{
		{0, at(0), at(30)},
		{1, at(60), at(30)},
		{2, at(60), at(90)},
		{3, time.Time{}, at(90)},
		{4, time.Time{}, time.Time{}},
	} {
		got := m.oldest(c.confirmed)
		if len(got) != 2 || !got["a"].Equal(c.a) || !got["b"].Equal(c.b) {
			t.Errorf("confirmed up to %d: %v, want a=%v b=%v", c.confirmed, got, c.a, c.b)
		}
	}
}

// Many records of one moment take the place of one: a mark covers up to 10
// seconds, so an answer is at most 10 seconds too old, never too young.
func TestMarks_RecordsOfOneMomentShareAMark(t *testing.T) {
	m := newMarks()
	for i := 0; i < 10_000; i++ {
		m.add("a", int64(i), t0.Add(time.Duration(i)*time.Millisecond)) // 10 seconds
	}
	if n := len(m.of["a"]); n != 1 {
		t.Fatalf("%d marks for 10 seconds, want 1", n)
	}
	m.add("a", 10_000, at(10))
	if n := len(m.of["a"]); n != 2 {
		t.Fatalf("%d marks after 10 seconds, want 2", n)
	}
	if got := m.oldest(9_999)["a"]; !got.Equal(t0) {
		t.Errorf("oldest = %v, want the mark's start %v", got, t0)
	}
}

// A program that is stopped for a long time must not fill the memory: old
// marks are joined, which only makes them longer.
func TestMarks_MemoryIsBounded(t *testing.T) {
	m := newMarks()
	const n = 50_000
	for i := 0; i < n; i++ {
		m.add("a", int64(i), at(i*20))
	}
	if got := len(m.of["a"]); got > maxMarks {
		t.Errorf("%d marks, want at most %d", got, maxMarks)
	}
	if got := m.oldest(0)["a"]; !got.Equal(t0) {
		t.Errorf("oldest = %v, want %v", got, t0)
	}
	if got := m.oldest(n)["a"]; !got.IsZero() {
		t.Errorf("nothing waits, yet oldest = %v", got)
	}
	for c := int64(0); c < n; c += 997 {
		if got := m.oldest(c)["a"]; got.After(at(int(c) * 20)) {
			t.Fatalf("confirmed up to %d: %v is younger than the oldest waiting record %v", c, got, at(int(c)*20))
		}
	}
}

// Confirmed marks are forgotten; the workspace stays known, with nothing waiting.
func TestMarks_ForgetsConfirmed(t *testing.T) {
	m := newMarks()
	for i := 0; i < 5; i++ {
		m.add(fmt.Sprint("w", i%2), int64(i), at(i*20))
	}
	m.forget(4)
	if a, b := len(m.of["w0"]), len(m.of["w1"]); a != 1 || b != 0 {
		t.Errorf("marks left: w0 %d, w1 %d, want 1 and 0", a, b)
	}
	if got, ok := m.oldest(4)["w1"]; !ok || !got.IsZero() {
		t.Errorf("w1: %v %v, want known with nothing waiting", got, ok)
	}
}
