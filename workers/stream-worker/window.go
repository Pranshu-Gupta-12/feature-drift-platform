package main

import (
	"sort"
	"time"
)

// This file is the worker's pure state machine: windows, per-partition
// replay/commit bookkeeping and the commit frontier. It performs no I/O
// and takes the clock as an argument, so every rule below is unit-tested
// directly. All access is serialized by the worker (one mutex, §3).

// windowState is the lifecycle of one window (ADR-0003, contract §6).
type windowState uint8

const (
	stateOpen             windowState = iota + 1 // accepting records
	stateClosing                                 // close condition met; flush pending/in progress/awaiting retry
	statePersisted                               // flush transaction committed >= 1 row
	stateCompletedEmpty                          // flush finished with nothing to write
	stateAlreadyPersisted                        // R2: an earlier flush of this window committed
	stateSkipped                                 // R4: permanent skip
	stateFailedPermanent                         // R5: bridge attempts exhausted
)

func (s windowState) String() string {
	return [...]string{"", "OPEN", "CLOSING", "PERSISTED", "COMPLETED_EMPTY", "ALREADY_PERSISTED", "SKIPPED", "FAILED_PERMANENT"}[s]
}

// terminal reports whether every record of a window in this state is a
// terminal handled record (contract §12).
func (s windowState) terminal() bool { return s >= statePersisted }

// windowKey identifies a window's buffer. The logical window identity
// (used for persistence, the advisory lock and R2) is (tenant, version,
// start); the buffer is additionally scoped to the Kafka partition that
// delivered it. Under Task 12's hash(tenant_id, model_id) keying every
// logical window lives in exactly one partition, so the two are
// identical; the partition scope guarantees a buffer never spans
// partitions even if that assumption were broken (e.g. after a partition
// count change), which keeps per-partition commit frontiers and
// revoke/lost handling exact.
type windowKey struct {
	partition      int32
	tenantID       string
	modelVersionID string
	start          int64 // Unix seconds, a multiple of 300
}

// featureBuffer holds the raw values of one feature in one window.
type featureBuffer struct {
	kind  valueKind
	mixed bool // the feature appeared with more than one kind (excluded, D8)
	nums  []float64
	strs  []string
	bools []bool
}

func (f *featureBuffer) len() int { return len(f.nums) + len(f.strs) + len(f.bools) }

func (f *featureBuffer) release() int {
	n := f.len()
	f.nums, f.strs, f.bools = nil, nil, nil
	return n
}

// window is one 5-minute tumbling window for one (tenant, model version).
type window struct {
	key          windowKey
	state        windowState
	minOffset    int64 // lowest offset of any record in the window
	maxOffset    int64
	records      int
	firstTraceID string
	features     map[string]*featureBuffer
	unsupported  map[string]struct{} // names seen only as embedding/unset
	buffered     int64               // values currently held for this window
	overLimit    bool                // some feature exceeded MaxFeatureWindowValues (R4)

	// Flush bookkeeping (meaningful in CLOSING).
	bridgeAttempts   int       // failed bridge attempts so far (R5)
	dbFailures       int       // consecutive transient DB failures (backoff)
	nextAttempt      time.Time // earliest time of the next flush attempt
	exclusionsLogged bool      // worker-side feature exclusions were logged
}

func (w *window) startTime() time.Time { return time.Unix(w.key.start, 0).UTC() }
func (w *window) endTime() time.Time   { return w.startTime().Add(WindowLength) }

// partitionState is the per-partition bookkeeping for R1 and the frontier.
type partitionState struct {
	replayEnd      int64 // log-end offset at assignment (R1)
	replayEndKnown bool

	hasNext    bool
	nextOffset int64 // one past the highest record classified so far

	hasCommitted bool
	committed    int64 // last committed (or assumed starting) offset

	poisoned     bool
	poisonOffset int64

	paused bool // fetching paused by backpressure
}

// caughtUp reports whether R1 replay catch-up is complete: the partition's
// windows may close only once the worker has consumed through replay_end.
// Task 12's producer is non-transactional and the topic is not compacted,
// so offsets are contiguous and nextOffset >= replayEnd means every record
// below replay_end has been received.
func (p *partitionState) caughtUp() bool {
	return p.replayEndKnown && p.hasNext && p.nextOffset >= p.replayEnd
}

// recordOutcome is how one record was classified.
type recordOutcome uint8

const (
	outcomeJoined        recordOutcome = iota + 1 // added to a window (handled when the window terminates)
	outcomeDroppedLate                            // live record for a window whose close time passed (terminal)
	outcomeDroppedFuture                          // live record with occurred_at > now + grace (terminal)
)

// aggKey groups late/future logs per logical window.
type aggKey struct {
	partition      int32
	tenantID       string
	modelVersionID string
	start          int64
}

type aggCount struct {
	count        int
	firstTraceID string
	firstOffset  int64
	lastOffset   int64
}

// tracker owns all window, partition and frontier state.
type tracker struct {
	grace       time.Duration
	maxBuffered int64

	partitions map[int32]*partitionState
	windows    map[windowKey]*window
	buffered   int64

	late   map[aggKey]*aggCount
	future map[aggKey]*aggCount
}

func newTracker(grace time.Duration, maxBuffered int64) *tracker {
	return &tracker{
		grace:       grace,
		maxBuffered: maxBuffered,
		partitions:  map[int32]*partitionState{},
		windows:     map[windowKey]*window{},
		late:        map[aggKey]*aggCount{},
		future:      map[aggKey]*aggCount{},
	}
}

// assign registers partitions; their replay_end is unknown until set.
func (t *tracker) assign(parts []int32) {
	for _, p := range parts {
		if _, ok := t.partitions[p]; !ok {
			t.partitions[p] = &partitionState{}
		}
	}
}

// needsReplayEnd lists partitions whose replay_end is still unknown.
func (t *tracker) needsReplayEnd() []int32 {
	var out []int32
	for p, ps := range t.partitions {
		if !ps.replayEndKnown {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func (t *tracker) setReplayEnd(p int32, end int64) {
	ps := t.partition(p)
	if !ps.replayEndKnown {
		ps.replayEnd, ps.replayEndKnown = end, true
	}
}

// setStartOffset records the offset the group resumes from on partition p
// (its committed offset, or the log start for a new group), determined at
// assignment. With it, a partition whose backlog is empty (start >=
// replay_end) is caught up before any record arrives, and the frontier of
// an idle partition equals its committed offset (nothing to commit).
func (t *tracker) setStartOffset(p int32, off int64) {
	ps := t.partition(p)
	if !ps.hasNext {
		ps.nextOffset, ps.hasNext = off, true
	}
	if !ps.hasCommitted {
		ps.committed, ps.hasCommitted = off, true
	}
}

func (t *tracker) partition(p int32) *partitionState {
	ps, ok := t.partitions[p]
	if !ok {
		ps = &partitionState{}
		t.partitions[p] = ps
	}
	return ps
}

// observe classifies one decoded record (contract §5, R1, D6) and, if it
// joins a window, buffers its supported feature values (D8). Records must
// be observed in offset order per partition.
func (t *tracker) observe(p int32, offset int64, ev *decodedEvent, now time.Time) recordOutcome {
	ps := t.partition(p)
	if !ps.hasCommitted {
		// The first record fetched sits at the group's committed position
		// (or the log start for a new group): nothing before it is ours.
		ps.committed, ps.hasCommitted = offset, true
	}
	if !ps.hasNext || offset+1 > ps.nextOffset {
		ps.nextOffset, ps.hasNext = offset+1, true
	}

	start := windowStartFor(ev.OccurredAt)
	end := start.Add(WindowLength)
	ak := aggKey{p, ev.TenantID, ev.ModelVersionID, start.Unix()}

	// R1: records below replay_end (or while it is still unknown) are
	// replay records and are never dropped as late or future.
	live := ps.replayEndKnown && offset >= ps.replayEnd
	if live {
		if !now.Before(end.Add(t.grace)) {
			addAgg(t.late, ak, offset, ev.TraceID)
			return outcomeDroppedLate
		}
		if ev.OccurredAt.After(now.Add(t.grace)) {
			addAgg(t.future, ak, offset, ev.TraceID)
			return outcomeDroppedFuture
		}
	}

	key := windowKey{p, ev.TenantID, ev.ModelVersionID, start.Unix()}
	w, ok := t.windows[key]
	if !ok {
		w = &window{
			key:          key,
			state:        stateOpen,
			minOffset:    offset,
			firstTraceID: ev.TraceID,
			features:     map[string]*featureBuffer{},
			unsupported:  map[string]struct{}{},
		}
		t.windows[key] = w
	}
	if offset < w.minOffset {
		w.minOffset = offset
	}
	if offset > w.maxOffset {
		w.maxOffset = offset
	}
	w.records++
	for _, nv := range ev.Features {
		t.addValue(w, nv)
	}
	return outcomeJoined
}

func addAgg(m map[aggKey]*aggCount, k aggKey, offset int64, trace string) {
	a, ok := m[k]
	if !ok {
		a = &aggCount{firstTraceID: trace, firstOffset: offset}
		m[k] = a
	}
	a.count++
	a.lastOffset = offset
}

func (t *tracker) addValue(w *window, nv namedValue) {
	if !nv.supported {
		if _, seen := w.features[nv.name]; !seen {
			w.unsupported[nv.name] = struct{}{}
		}
		return
	}
	if w.overLimit {
		return
	}
	delete(w.unsupported, nv.name)
	fb, ok := w.features[nv.name]
	if !ok {
		fb = &featureBuffer{kind: nv.value.kind}
		w.features[nv.name] = fb
	}
	if fb.mixed {
		return
	}
	if fb.kind != nv.value.kind {
		// D8: a feature with more than one kind in a window is excluded.
		fb.mixed = true
		t.release(w, int64(fb.release()))
		return
	}
	if fb.len() >= MaxFeatureWindowValues {
		// The engine would raise InputLimitError; do not compute a partial
		// result. The window is SKIPPED at flush (R4); free its values now.
		w.overLimit = true
		for _, f := range w.features {
			t.release(w, int64(f.release()))
		}
		return
	}
	switch nv.value.kind {
	case kindNumeric:
		fb.nums = append(fb.nums, nv.value.num)
	case kindCategorical:
		fb.strs = append(fb.strs, nv.value.str)
	case kindBoolean:
		fb.bools = append(fb.bools, nv.value.b)
	}
	w.buffered++
	t.buffered++
}

func (t *tracker) release(w *window, n int64) {
	w.buffered -= n
	t.buffered -= n
}

// closeDue moves every OPEN window whose close condition holds into
// CLOSING (contract §6: wall clock >= window_end + grace AND the
// partition has finished replay catch-up) and returns, in deterministic
// order, the CLOSING windows whose next flush attempt is due.
func (t *tracker) closeDue(now time.Time) []*window {
	var out []*window
	for _, w := range t.windows {
		if w.state == stateOpen && t.closable(w, now) {
			w.state = stateClosing
			w.nextAttempt = now
		}
		if w.state == stateClosing && !now.Before(w.nextAttempt) {
			out = append(out, w)
		}
	}
	sortWindows(out)
	return out
}

// closable reports the close condition for one window.
func (t *tracker) closable(w *window, now time.Time) bool {
	ps := t.partitions[w.key.partition]
	return ps != nil && ps.caughtUp() && !now.Before(w.endTime().Add(t.grace))
}

// closingForShutdown is closeDue for R3: it closes every closable window
// and returns all CLOSING windows of the given partitions (nil = all)
// regardless of retry backoff, for one final attempt each.
func (t *tracker) closingForShutdown(now time.Time, parts map[int32]bool) []*window {
	var out []*window
	for _, w := range t.windows {
		if parts != nil && !parts[w.key.partition] {
			continue
		}
		if w.state == stateOpen && t.closable(w, now) {
			w.state = stateClosing
		}
		if w.state == stateClosing {
			out = append(out, w)
		}
	}
	sortWindows(out)
	return out
}

func sortWindows(ws []*window) {
	sort.Slice(ws, func(i, j int) bool {
		a, b := ws[i].key, ws[j].key
		if a.start != b.start {
			return a.start < b.start
		}
		if a.partition != b.partition {
			return a.partition < b.partition
		}
		if a.tenantID != b.tenantID {
			return a.tenantID < b.tenantID
		}
		return a.modelVersionID < b.modelVersionID
	})
}

// markTerminal records a terminal outcome and forgets the window. This
// always happens BEFORE the frontier is next computed (contract §12 E):
// the frontier is derived from the remaining non-terminal windows.
func (t *tracker) markTerminal(w *window, s windowState) {
	if !s.terminal() {
		panic("markTerminal with non-terminal state " + s.String())
	}
	w.state = s
	for _, f := range w.features {
		t.release(w, int64(f.release()))
	}
	w.features = nil
	delete(t.windows, w.key)
}

// poison records a poison record; the frontier never passes it.
func (t *tracker) poison(p int32, offset int64) {
	ps := t.partition(p)
	if !ps.poisoned || offset < ps.poisonOffset {
		ps.poisoned, ps.poisonOffset = true, offset
	}
}

// frontier is the first offset of partition p whose record has not
// reached a terminal handled state (contract §12 B):
//
//	min( lowest offset of any record in a non-terminal window of p,
//	     offset of a poison record in p,
//	     one past the highest record received from p )
//
// ok is false while nothing has been received from p.
func (t *tracker) frontier(p int32) (int64, bool) {
	ps, exists := t.partitions[p]
	if !exists || !ps.hasNext {
		return 0, false
	}
	f := ps.nextOffset
	for _, w := range t.windows {
		if w.key.partition == p && !w.state.terminal() && w.minOffset < f {
			f = w.minOffset
		}
	}
	if ps.poisoned && ps.poisonOffset < f {
		f = ps.poisonOffset
	}
	return f, true
}

// committable returns the partitions whose frontier advanced past the last
// committed offset.
func (t *tracker) committable(parts map[int32]bool) map[int32]int64 {
	out := map[int32]int64{}
	for p, ps := range t.partitions {
		if parts != nil && !parts[p] {
			continue
		}
		f, ok := t.frontier(p)
		if ok && (!ps.hasCommitted || f > ps.committed) {
			out[p] = f
		}
	}
	return out
}

func (t *tracker) markCommitted(offs map[int32]int64) {
	for p, o := range offs {
		if ps, ok := t.partitions[p]; ok && (!ps.hasCommitted || o > ps.committed) {
			ps.committed, ps.hasCommitted = o, true
		}
	}
}

// dropPartitions forgets every window and all state of the given
// partitions (revoke after the final commit, or lost). Nothing is
// committed here; un-terminated records are replayed by the next owner.
func (t *tracker) dropPartitions(parts []int32) (droppedWindows int) {
	set := map[int32]bool{}
	for _, p := range parts {
		set[p] = true
	}
	for k, w := range t.windows {
		if set[k.partition] {
			for _, f := range w.features {
				t.release(w, int64(f.release()))
			}
			delete(t.windows, k)
			droppedWindows++
		}
	}
	for _, p := range parts {
		delete(t.partitions, p)
	}
	for k := range t.late {
		if set[k.partition] {
			delete(t.late, k)
		}
	}
	for k := range t.future {
		if set[k.partition] {
			delete(t.future, k)
		}
	}
	return droppedWindows
}

// overCap reports whether buffered values reached STREAM_MAX_BUFFERED_VALUES.
func (t *tracker) overCap() bool { return t.buffered >= t.maxBuffered }

// pausable lists caught-up, not-yet-paused partitions. Backpressure pauses
// only caught-up partitions: a partition still in R1 replay catch-up
// cannot close any window until it has read through replay_end, so
// pausing it could never free memory and would deadlock the worker.
func (t *tracker) pausable() []int32 {
	var out []int32
	for p, ps := range t.partitions {
		if !ps.paused && ps.caughtUp() {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func (t *tracker) pausedPartitions() []int32 {
	var out []int32
	for p, ps := range t.partitions {
		if ps.paused {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func (t *tracker) setPaused(parts []int32, paused bool) {
	for _, p := range parts {
		if ps, ok := t.partitions[p]; ok {
			ps.paused = paused
		}
	}
}

// replaying reports whether any partition is still in R1 catch-up.
func (t *tracker) replaying() bool {
	for _, ps := range t.partitions {
		if !ps.caughtUp() {
			return true
		}
	}
	return false
}

// drainAggregates returns and clears the aggregated late/future records.
func (t *tracker) drainAggregates() (late, future map[aggKey]*aggCount) {
	late, future = t.late, t.future
	t.late, t.future = map[aggKey]*aggCount{}, map[aggKey]*aggCount{}
	return late, future
}
