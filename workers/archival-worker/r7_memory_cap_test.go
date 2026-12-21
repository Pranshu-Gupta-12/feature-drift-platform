package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

// r7 ticket 18: many small buffers (one per tenant/date/partition) are
// flushed once the overall cap is reached, even though no single buffer
// is full, and the offsets are then committed.
func TestWorker_OverallBufferCapFlushesAllBuffers(t *testing.T) {
	w, st, cm, lb, _ := testWorker(t, 100, time.Hour)
	w.maxBuffered = 3
	recs := []*kgo.Record{
		rec(t, 0, 0, fullEvent(tenantA, day1, "a0")),
		rec(t, 0, 1, fullEvent(tenantB, day1, "b0")),
		rec(t, 0, 2, fullEvent(tenantA, day1.Add(48*time.Hour), "a1")),
	}
	if err := w.handleRecords(context.Background(), recs); err != nil {
		t.Fatal(err)
	}
	if w.b.pending() != 0 {
		t.Fatalf("pending = %d, want 0 after reaching the cap", w.b.pending())
	}
	if len(st.keys()) != 3 {
		t.Fatalf("objects = %v, want 3 (one per buffer)", st.keys())
	}
	if off, ok := cm.at(0); !ok || off != 3 {
		t.Fatalf("committed offset = %d (ok=%v), want 3", off, ok)
	}
	if !strings.Contains(lb.String(), "ARCHIVE_MAX_BUFFERED_EVENTS") {
		t.Fatal("cap flush was not logged")
	}
}

func TestBatcher_PendingCounterTracksRemoveAndDrop(t *testing.T) {
	b := newBatcher(100, time.Hour)
	ka := bufferKey{TenantID: tenantA, Date: "2026-10-04", Partition: 0}
	kb := bufferKey{TenantID: tenantB, Date: "2026-10-04", Partition: 1}
	b.add(ka, archiveRow{}, 0, day1)
	b.add(ka, archiveRow{}, 1, day1)
	b.add(kb, archiveRow{}, 0, day1)
	if b.pending() != 3 {
		t.Fatalf("pending = %d, want 3", b.pending())
	}
	b.remove(ka)
	b.remove(ka) // removing twice must not go negative
	if b.pending() != 1 {
		t.Fatalf("after remove: pending = %d, want 1", b.pending())
	}
	b.dropPartitions(map[int32]bool{1: true})
	if b.pending() != 0 {
		t.Fatalf("after drop: pending = %d, want 0", b.pending())
	}
}

func TestLoadConfig_MaxBufferedEvents(t *testing.T) {
	c, err := loadConfig(envOf(baseEnv()))
	if err != nil || c.MaxBufferedEvents != defaultMaxBufferedEvents {
		t.Fatalf("default: %d %v", c.MaxBufferedEvents, err)
	}
	for _, bad := range []string{"0", "-5", "x", "10000001"} {
		env := baseEnv()
		env["ARCHIVE_MAX_BUFFERED_EVENTS"] = bad
		if _, err := loadConfig(envOf(env)); err == nil {
			t.Fatalf("ARCHIVE_MAX_BUFFERED_EVENTS=%q accepted", bad)
		}
	}
	env := baseEnv()
	env["ARCHIVE_MAX_BUFFERED_EVENTS"] = "500"
	if c, err := loadConfig(envOf(env)); err != nil || c.MaxBufferedEvents != 500 {
		t.Fatalf("500: %d %v", c.MaxBufferedEvents, err)
	}
}
