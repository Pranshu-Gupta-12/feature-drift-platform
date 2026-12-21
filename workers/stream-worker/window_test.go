package main

import (
	"testing"
	"time"

	eventsv1 "github.com/feature-drift-platform/workers/stream-worker/gen/eventsv1"
)

const grace = 30 * time.Second

func feats(v float64) map[string]*eventsv1.FeatureValue {
	return map[string]*eventsv1.FeatureValue{"x": num(v), "c": cat("a")}
}

// liveTracker returns a tracker whose partition 0 is caught up at offset
// start (no backlog), so every record observed is live.
func liveTracker(start int64) *tracker {
	tr := newTracker(grace, 1_000_000)
	tr.assign([]int32{0})
	tr.setReplayEnd(0, start)
	tr.setStartOffset(0, start)
	return tr
}

func mustFrontier(t *testing.T, tr *tracker, p int32) int64 {
	t.Helper()
	f, ok := tr.frontier(p)
	if !ok {
		t.Fatalf("frontier(%d) unknown", p)
	}
	return f
}

func TestWindow_BoundaryAssignment(t *testing.T) {
	tr := liveTracker(0)
	now := t0.Add(5 * time.Minute) // within grace of the first window
	cases := []struct {
		occurred time.Time
		start    time.Time
	}{
		{t0, t0},
		{t0.Add(4*time.Minute + 59*time.Second + 999*time.Millisecond), t0},
		{t0.Add(5 * time.Minute), t0.Add(5 * time.Minute)},
	}
	for i, c := range cases {
		if out := tr.observe(0, int64(i), decoded(t, tenantA, versionA, c.occurred, feats(1)), now); out != outcomeJoined {
			t.Fatalf("record %d: outcome %d", i, out)
		}
	}
	w0 := tr.windows[windowKey{0, tenantA, versionA, t0.Unix()}]
	w1 := tr.windows[windowKey{0, tenantA, versionA, t0.Add(5 * time.Minute).Unix()}]
	if w0 == nil || w0.records != 2 || w1 == nil || w1.records != 1 || len(tr.windows) != 2 {
		t.Fatalf("windows = %+v", tr.windows)
	}
	if !w0.endTime().Equal(t0.Add(5*time.Minute)) || w0.minOffset != 0 || w0.maxOffset != 1 {
		t.Fatalf("w0 bounds = %s, offsets %d..%d", w0.endTime(), w0.minOffset, w0.maxOffset)
	}
}

func TestWindow_SeparatesTenantsAndVersions(t *testing.T) {
	tr := liveTracker(0)
	now := t0.Add(time.Minute)
	tr.observe(0, 0, decoded(t, tenantA, versionA, t0, feats(1)), now)
	tr.observe(0, 1, decoded(t, tenantA, versionB, t0, feats(1)), now)
	tr.observe(0, 2, decoded(t, tenantB, versionA, t0, feats(1)), now)
	tr.observe(0, 3, decoded(t, tenantA, versionA, t0, feats(2)), now)
	if len(tr.windows) != 3 {
		t.Fatalf("windows = %d, want 3", len(tr.windows))
	}
	if w := tr.windows[windowKey{0, tenantA, versionA, t0.Unix()}]; w.records != 2 || len(w.features["x"].nums) != 2 {
		t.Fatalf("tenantA/versionA = %+v", w)
	}
}

func TestWindow_GraceControlsClose(t *testing.T) {
	tr := liveTracker(0)
	tr.observe(0, 0, decoded(t, tenantA, versionA, t0.Add(time.Minute), feats(1)), t0.Add(time.Minute))
	end := t0.Add(5 * time.Minute)
	if due := tr.closeDue(end); len(due) != 0 {
		t.Fatal("closed at window end, before grace")
	}
	if due := tr.closeDue(end.Add(grace - time.Millisecond)); len(due) != 0 {
		t.Fatal("closed before grace elapsed")
	}
	due := tr.closeDue(end.Add(grace))
	if len(due) != 1 || due[0].state != stateClosing {
		t.Fatalf("not closed at end+grace: %v", due)
	}

	// Grace 0 closes exactly at window end.
	tr0 := newTracker(0, 1_000_000)
	tr0.assign([]int32{0})
	tr0.setReplayEnd(0, 0)
	tr0.observe(0, 0, decoded(t, tenantA, versionA, t0, feats(1)), t0)
	if due := tr0.closeDue(end); len(due) != 1 {
		t.Fatal("grace 0: not closed at window end")
	}
}

func TestWindow_LiveLateAndFutureDrops(t *testing.T) {
	tr := liveTracker(10)
	now := t0.Add(10 * time.Minute)
	// Window [t0, t0+5m) closed at t0+5m30s < now: late.
	if out := tr.observe(0, 10, decoded(t, tenantA, versionA, t0.Add(time.Minute), feats(1)), now); out != outcomeDroppedLate {
		t.Fatalf("outcome %d, want late", out)
	}
	// Window [t0+5m, t0+10m) closes at t0+10m30s > now: joins.
	if out := tr.observe(0, 11, decoded(t, tenantA, versionA, t0.Add(9*time.Minute), feats(1)), now); out != outcomeJoined {
		t.Fatalf("outcome %d, want joined", out)
	}
	// occurred_at exactly now+grace is accepted; beyond it is future.
	if out := tr.observe(0, 12, decoded(t, tenantA, versionA, now.Add(grace), feats(1)), now); out != outcomeJoined {
		t.Fatalf("now+grace: outcome %d, want joined", out)
	}
	if out := tr.observe(0, 13, decoded(t, tenantA, versionA, now.Add(grace+time.Millisecond), feats(1)), now); out != outcomeDroppedFuture {
		t.Fatalf("outcome %d, want future", out)
	}
	tr.observe(0, 14, decoded(t, tenantA, versionA, t0.Add(2*time.Minute), feats(1)), now)

	late, future := tr.drainAggregates()
	lk := aggKey{0, tenantA, versionA, t0.Unix()}
	if a := late[lk]; a == nil || a.count != 2 || a.firstOffset != 10 || a.lastOffset != 14 {
		t.Fatalf("late aggregate = %+v", late)
	}
	if len(future) != 1 {
		t.Fatalf("future aggregate = %+v", future)
	}
	if l2, f2 := tr.drainAggregates(); len(l2) != 0 || len(f2) != 0 {
		t.Fatal("drain did not clear")
	}
	// Dropped records are terminal: the frontier is the open window's first record.
	if f := mustFrontier(t, tr, 0); f != 11 {
		t.Fatalf("frontier = %d, want 11", f)
	}
}

func TestWindow_ReplayRecordsNeverDroppedAndNoCloseBeforeCatchUp(t *testing.T) {
	tr := newTracker(grace, 1_000_000)
	tr.assign([]int32{0})
	tr.setStartOffset(0, 0)
	tr.setReplayEnd(0, 3)
	now := t0.Add(time.Hour) // every window below is long past its close time

	// Offsets 0..1 are replay (< replay_end=3): old and future records join.
	if out := tr.observe(0, 0, decoded(t, tenantA, versionA, t0, feats(1)), now); out != outcomeJoined {
		t.Fatalf("old replay record outcome %d", out)
	}
	if out := tr.observe(0, 1, decoded(t, tenantA, versionA, now.Add(time.Hour), feats(1)), now); out != outcomeJoined {
		t.Fatalf("future replay record outcome %d", out)
	}
	if !tr.replaying() {
		t.Fatal("should be replaying")
	}
	if due := tr.closeDue(now); len(due) != 0 {
		t.Fatal("window closed before replay catch-up")
	}
	if p := tr.pausable(); len(p) != 0 {
		t.Fatal("replaying partition must not be pausable")
	}
	tr.observe(0, 2, decoded(t, tenantA, versionA, t0.Add(time.Minute), feats(2)), now)
	if tr.replaying() {
		t.Fatal("caught up after replay_end-1")
	}
	due := tr.closeDue(now)
	if len(due) != 1 || due[0].records != 2 || due[0].key.start != t0.Unix() {
		t.Fatalf("due = %+v", due)
	}
	// The record at replay_end is live: late is dropped.
	if out := tr.observe(0, 3, decoded(t, tenantA, versionA, t0, feats(1)), now); out != outcomeDroppedLate {
		t.Fatalf("live record outcome %d, want late", out)
	}
}

func TestWindow_ReplayEndUnknownTreatsRecordsAsReplay(t *testing.T) {
	tr := newTracker(grace, 1_000_000)
	tr.assign([]int32{0})
	now := t0.Add(time.Hour)
	if out := tr.observe(0, 0, decoded(t, tenantA, versionA, t0, feats(1)), now); out != outcomeJoined {
		t.Fatal("record before replay_end is known must be treated as replay")
	}
	if len(tr.closeDue(now)) != 0 {
		t.Fatal("closed with unknown replay_end")
	}
	if got := tr.needsReplayEnd(); len(got) != 1 || got[0] != 0 {
		t.Fatalf("needsReplayEnd = %v", got)
	}
	tr.setReplayEnd(0, 1)
	tr.setReplayEnd(0, 99) // first value wins
	if tr.partitions[0].replayEnd != 1 || len(tr.needsReplayEnd()) != 0 {
		t.Fatal("replay_end not fixed at assignment value")
	}
	if len(tr.closeDue(now)) != 1 {
		t.Fatal("not closed after catch-up")
	}
}

func TestWindow_EmptyBacklogIsCaughtUpImmediately(t *testing.T) {
	tr := newTracker(grace, 1_000_000)
	tr.assign([]int32{0, 1})
	tr.setReplayEnd(0, 50)
	tr.setStartOffset(0, 50)
	tr.setReplayEnd(1, 0)
	tr.setStartOffset(1, 0)
	if tr.replaying() {
		t.Fatal("partitions with no backlog are caught up")
	}
	if c := tr.committable(nil); len(c) != 0 {
		t.Fatalf("idle partitions must not commit: %v", c)
	}
}

func TestWindow_ValueMappingAndExclusions(t *testing.T) {
	tr := liveTracker(0)
	now := t0.Add(time.Minute)
	tr.observe(0, 0, decoded(t, tenantA, versionA, t0, map[string]*eventsv1.FeatureValue{
		"n": num(1), "c": cat("a"), "b": boolean(true), "e": emb(1), "m": num(1),
	}), now)
	tr.observe(0, 1, decoded(t, tenantA, versionA, t0, map[string]*eventsv1.FeatureValue{
		"n": num(2), "c": cat("b"), "b": boolean(false), "e": emb(2), "m": cat("x"),
	}), now)
	w := tr.windows[windowKey{0, tenantA, versionA, t0.Unix()}]
	if fb := w.features["n"]; fb.kind != kindNumeric || len(fb.nums) != 2 || fb.nums[1] != 2 {
		t.Errorf("n = %+v", fb)
	}
	if fb := w.features["c"]; fb.kind != kindCategorical || len(fb.strs) != 2 {
		t.Errorf("c = %+v", fb)
	}
	if fb := w.features["b"]; fb.kind != kindBoolean || len(fb.bools) != 2 || fb.bools[0] != true {
		t.Errorf("b = %+v", fb)
	}
	if fb := w.features["m"]; !fb.mixed || fb.len() != 0 {
		t.Errorf("mixed feature not excluded: %+v", fb)
	}
	if _, ok := w.unsupported["e"]; !ok || w.features["e"] != nil {
		t.Errorf("embedding not excluded")
	}
	// n,c,b: 2 each; m released.
	if w.buffered != 6 || tr.buffered != 6 {
		t.Fatalf("buffered window=%d tracker=%d, want 6", w.buffered, tr.buffered)
	}
	tr.markTerminal(w, statePersisted)
	if tr.buffered != 0 || len(tr.windows) != 0 {
		t.Fatalf("terminal window not released: buffered=%d", tr.buffered)
	}
}

func TestWindow_PerFeatureLimitMarksOverLimit(t *testing.T) {
	tr := liveTracker(0)
	now := t0.Add(time.Minute)
	ev := decoded(t, tenantA, versionA, t0, map[string]*eventsv1.FeatureValue{"x": num(1)})
	tr.observe(0, 0, ev, now)
	w := tr.windows[windowKey{0, tenantA, versionA, t0.Unix()}]
	// Fill to the engine limit directly (observing 1M records is slow).
	fb := w.features["x"]
	extra := MaxFeatureWindowValues - fb.len()
	fb.nums = append(fb.nums, make([]float64, extra)...)
	w.buffered += int64(extra)
	tr.buffered += int64(extra)
	if w.overLimit {
		t.Fatal("at the limit is still allowed")
	}
	tr.observe(0, 1, ev, now)
	if !w.overLimit || tr.buffered != 0 || w.buffered != 0 || w.records != 2 {
		t.Fatalf("overLimit=%v buffered=%d/%d records=%d", w.overLimit, w.buffered, tr.buffered, w.records)
	}
	tr.observe(0, 2, ev, now)
	if tr.buffered != 0 {
		t.Fatal("over-limit window kept buffering")
	}
}

func TestWindow_Backpressure(t *testing.T) {
	tr := newTracker(grace, 4)
	tr.assign([]int32{0, 1})
	tr.setStartOffset(0, 0)
	tr.setReplayEnd(0, 0)
	tr.setStartOffset(1, 0)
	tr.setReplayEnd(1, 5) // partition 1 is replaying
	now := t0.Add(time.Minute)
	tr.observe(0, 0, decoded(t, tenantA, versionA, t0, feats(1)), now) // 2 values
	if tr.overCap() {
		t.Fatal("2 < 4")
	}
	tr.observe(0, 1, decoded(t, tenantA, versionA, t0, feats(1)), now) // 4 values
	if !tr.overCap() {
		t.Fatal("4 >= 4 must be over cap")
	}
	p := tr.pausable()
	if len(p) != 1 || p[0] != 0 {
		t.Fatalf("pausable = %v, want only the caught-up partition [0]", p)
	}
	tr.setPaused(p, true)
	if got := tr.pausedPartitions(); len(got) != 1 || got[0] != 0 || len(tr.pausable()) != 0 {
		t.Fatalf("paused = %v", got)
	}
	// Flushing frees memory and allows resume.
	due := tr.closeDue(t0.Add(5*time.Minute + grace))
	if len(due) != 1 {
		t.Fatalf("due = %v", due)
	}
	tr.markTerminal(due[0], statePersisted)
	if tr.overCap() {
		t.Fatal("still over cap after flush")
	}
	tr.setPaused(tr.pausedPartitions(), false)
	if len(tr.pausedPartitions()) != 0 {
		t.Fatal("not resumed")
	}
}

func TestFrontier_Rules(t *testing.T) {
	// At t0+5m both [t0, t0+5m) (closes t0+5m30s) and [t0+5m, t0+10m) accept
	// live records without either being late or future.
	now := t0.Add(5 * time.Minute)
	t.Run("unreceived offsets block", func(t *testing.T) {
		tr := newTracker(grace, 100)
		tr.assign([]int32{0})
		if _, ok := tr.frontier(0); ok {
			t.Fatal("frontier known before any record or start offset")
		}
		if len(tr.committable(nil)) != 0 {
			t.Fatal("nothing received → nothing committable")
		}
	})
	t.Run("open window blocks", func(t *testing.T) {
		tr := liveTracker(5)
		tr.observe(0, 5, decoded(t, tenantA, versionA, t0, feats(1)), now)
		tr.observe(0, 6, decoded(t, tenantA, versionA, t0.Add(5*time.Minute), feats(1)), now)
		if f := mustFrontier(t, tr, 0); f != 5 {
			t.Fatalf("frontier = %d, want 5", f)
		}
		if len(tr.committable(nil)) != 0 {
			t.Fatal("open window must block commit")
		}
	})
	t.Run("closing and transient failure block; terminal advances", func(t *testing.T) {
		tr := liveTracker(5)
		tr.observe(0, 5, decoded(t, tenantA, versionA, t0, feats(1)), now)
		tr.observe(0, 6, decoded(t, tenantA, versionA, t0.Add(5*time.Minute), feats(1)), now)
		tr.observe(0, 7, decoded(t, tenantA, versionA, t0, feats(1)), now)
		closeAt := t0.Add(5*time.Minute + grace)
		due := tr.closeDue(closeAt)
		if len(due) != 1 || due[0].state != stateClosing {
			t.Fatalf("due = %v", due)
		}
		if mustFrontier(t, tr, 0) != 5 {
			t.Fatal("closing window must block")
		}
		// Transient failure: retry later, still CLOSING, still blocking.
		due[0].dbFailures++
		due[0].nextAttempt = closeAt.Add(time.Second)
		if len(tr.closeDue(closeAt)) != 0 || len(tr.closeDue(closeAt.Add(time.Second))) != 1 {
			t.Fatal("retry backoff not honored")
		}
		if mustFrontier(t, tr, 0) != 5 {
			t.Fatal("transient failure must block")
		}
		tr.markTerminal(due[0], statePersisted)
		// The window holding 5 and 7 is terminal; 6 is in an open window.
		if f := mustFrontier(t, tr, 0); f != 6 {
			t.Fatalf("frontier = %d, want 6", f)
		}
		c := tr.committable(nil)
		if c[0] != 6 {
			t.Fatalf("committable = %v", c)
		}
		tr.markCommitted(c)
		if len(tr.committable(nil)) != 0 {
			t.Fatal("re-commit of same offset")
		}
	})
	for _, s := range []windowState{stateCompletedEmpty, stateAlreadyPersisted, stateSkipped, stateFailedPermanent} {
		t.Run("terminal "+s.String()+" advances", func(t *testing.T) {
			tr := liveTracker(0)
			tr.observe(0, 0, decoded(t, tenantA, versionA, t0, feats(1)), now)
			tr.observe(0, 1, decoded(t, tenantB, versionA, t0, feats(1)), now)
			due := tr.closeDue(t0.Add(5*time.Minute + grace))
			tr.markTerminal(due[0], s) // R4 (SKIPPED) / R5 (FAILED_PERMANENT) advance like any terminal state
			tr.markTerminal(due[1], s)
			if f := mustFrontier(t, tr, 0); f != 2 {
				t.Fatalf("frontier = %d, want 2", f)
			}
		})
	}
	t.Run("non-terminal markTerminal panics", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic")
			}
		}()
		tr := liveTracker(0)
		tr.observe(0, 0, decoded(t, tenantA, versionA, t0, feats(1)), now)
		for _, w := range tr.windows {
			tr.markTerminal(w, stateClosing)
		}
	})
	t.Run("poison blocks", func(t *testing.T) {
		tr := liveTracker(0)
		tr.observe(0, 0, decoded(t, tenantA, versionA, t0, feats(1)), now)
		tr.poison(0, 1)
		due := tr.closeDue(t0.Add(5*time.Minute + grace))
		tr.markTerminal(due[0], statePersisted)
		if f := mustFrontier(t, tr, 0); f != 1 {
			t.Fatalf("frontier = %d, must stop at the poison offset 1", f)
		}
		tr.poison(0, 3) // a later poison does not move it
		if f := mustFrontier(t, tr, 0); f != 1 {
			t.Fatalf("frontier = %d", f)
		}
	})
	t.Run("partitions are independent", func(t *testing.T) {
		tr := newTracker(grace, 100)
		tr.assign([]int32{0, 1})
		for _, p := range []int32{0, 1} {
			tr.setStartOffset(p, 0)
			tr.setReplayEnd(p, 0)
		}
		tr.observe(0, 0, decoded(t, tenantA, versionA, t0, feats(1)), now)
		tr.observe(1, 0, decoded(t, tenantB, versionA, t0.Add(5*time.Minute), feats(1)), now)
		due := tr.closeDue(t0.Add(5*time.Minute + grace))
		if len(due) != 1 || due[0].key.partition != 0 {
			t.Fatalf("due = %v", due)
		}
		tr.markTerminal(due[0], statePersisted)
		c := tr.committable(nil)
		if len(c) != 1 || c[0] != 1 {
			t.Fatalf("committable = %v, want {0:1}", c)
		}
		if len(tr.committable(map[int32]bool{1: true})) != 0 {
			t.Fatal("filter ignored")
		}
	})
}

func TestWindow_ShutdownAndDropPartitions(t *testing.T) {
	tr := newTracker(grace, 100)
	tr.assign([]int32{0, 1})
	for _, p := range []int32{0, 1} {
		tr.setStartOffset(p, 0)
		tr.setReplayEnd(p, 0)
	}
	now := t0.Add(5 * time.Minute)
	tr.observe(0, 0, decoded(t, tenantA, versionA, t0, feats(1)), now)                    // closable at shutdown
	tr.observe(0, 1, decoded(t, tenantA, versionA, t0.Add(5*time.Minute), feats(1)), now) // still open
	tr.observe(1, 0, decoded(t, tenantB, versionA, t0, feats(1)), now)
	tr.observe(1, 1, decoded(t, tenantB, versionA, t0, feats(1)), t0.Add(time.Hour)) // late → aggregate

	shutdownAt := t0.Add(5*time.Minute + grace)
	got := tr.closingForShutdown(shutdownAt, map[int32]bool{0: true})
	if len(got) != 1 || got[0].key.partition != 0 || got[0].key.start != t0.Unix() {
		t.Fatalf("closingForShutdown = %v", got)
	}
	// A CLOSING window in backoff is still returned for the final attempt.
	got[0].nextAttempt = shutdownAt.Add(time.Hour)
	if again := tr.closingForShutdown(shutdownAt, nil); len(again) != 2 {
		t.Fatalf("closingForShutdown(all) = %d windows, want 2", len(again))
	}

	before := tr.buffered
	if n := tr.dropPartitions([]int32{1}); n != 1 {
		t.Fatalf("dropped %d windows", n)
	}
	if tr.buffered != before-2 || tr.partitions[1] != nil || len(tr.late) != 0 {
		t.Fatalf("partition 1 state not dropped: buffered=%d late=%v", tr.buffered, tr.late)
	}
	if _, ok := tr.frontier(1); ok {
		t.Fatal("dropped partition still has a frontier")
	}
	if len(tr.windows) != 2 {
		t.Fatalf("partition 0 windows affected: %d", len(tr.windows))
	}
}
