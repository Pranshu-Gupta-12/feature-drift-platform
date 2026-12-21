package main

// Task 19 publication tests: deterministic chunking (AE-56), publication
// after the metrics commit and before the window is terminal (AE-36),
// read-back of already-persisted windows, the permanent-failure policy
// (AE-57) and the publication-ordering gate (AE-69, AE-70). Unit tests use
// the in-memory harness of worker_test.go; the e2e tests use kfake (NOT a
// real broker) with the real TimescaleDB-schema table and Python bridge.

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/feature-drift-platform/workers/stream-worker/gen/eventsv1"
)

// ---- helpers ----

func decodeMetricsEvent(t testing.TB, rec *kgo.Record) *eventsv1.DriftMetricsComputedEvent {
	t.Helper()
	var ev eventsv1.DriftMetricsComputedEvent
	if err := proto.Unmarshal(rec.Value, &ev); err != nil {
		t.Fatalf("decode published record: %v", err)
	}
	return &ev
}

func recordWindowID(t testing.TB, rec *kgo.Record) string {
	ev := decodeMetricsEvent(t, rec)
	return windowID(ev.GetMetadata().GetTenantId(), ev.GetModelVersionId(), ev.GetWindowStart().AsTime())
}

// fakePublisher records every Publish call. failFor[windowID] transient
// failures are returned before a window's first success; permanent, when
// set, is returned for every call.
type fakePublisher struct {
	mu        sync.Mutex
	failFor   map[string]int
	permanent error
	attempts  [][]*kgo.Record
	published [][]*kgo.Record
}

func (f *fakePublisher) Publish(_ context.Context, recs []*kgo.Record) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts = append(f.attempts, recs)
	if f.permanent != nil {
		return f.permanent
	}
	var ev eventsv1.DriftMetricsComputedEvent
	if err := proto.Unmarshal(recs[0].Value, &ev); err != nil {
		return err
	}
	id := windowID(ev.GetMetadata().GetTenantId(), ev.GetModelVersionId(), ev.GetWindowStart().AsTime())
	if f.failFor[id] > 0 {
		f.failFor[id]--
		return errors.New("broker not available")
	}
	f.published = append(f.published, recs)
	return nil
}

// publishedWindows returns the window ids in publication order.
func (f *fakePublisher) publishedWindows(t testing.TB) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, recs := range f.published {
		out = append(out, recordWindowID(t, recs[0]))
	}
	return out
}

func newPublishingHarness(t *testing.T) (*harness, *fakePublisher) {
	h := newHarness(t, nil)
	p := &fakePublisher{failFor: map[string]int{}}
	h.w.publisher = p
	return h, p
}

// feed delivers recs as live records at clock at (every window still open),
// then moves the clock to closeAt and runs one loop iteration.
func feed(t *testing.T, h *harness, at, closeAt time.Time, recs ...*kgo.Record) {
	t.Helper()
	h.clock = at
	h.mustStep(t, recs...)
	h.clock = closeAt
	h.mustStep(t)
}

// replayHarness is a restarted process over the same stores: offsets below
// end are replay records (never dropped as late), as after a crash.
func replayHarness(t *testing.T, prev *harness, end int64) (*harness, *fakePublisher) {
	h, p := newPublishingHarness(t)
	h.mx, h.w.metrics = prev.mx, prev.mx
	h.kf.ends = map[int32]int64{0: end, 1: 0}
	h.w.tr = newTracker(grace, 1_000_000)
	h.w.onAssigned([]int32{0, 1})
	h.clock = prev.clock
	return h, p
}

func numericFeatures() map[string]*eventsv1.FeatureValue {
	return map[string]*eventsv1.FeatureValue{"x": num(1), "y": num(2)}
}

func rowsN(n int) []metricRow {
	rows := make([]metricRow, n)
	for i := range rows {
		rows[i] = metricRow{FeatureName: fmt.Sprintf("f%05d", i/2), MetricType: []string{"ks", "psi"}[i%2], Value: float64(i) / 10000, SampleCount: int64(i)}
	}
	return rows
}

// ---- AE-56: deterministic chunking ----

func TestPublisher_ChunkingIsDeterministicAndComplete(t *testing.T) {
	rows := rowsN(2501)
	end := t0.Add(WindowLength)
	a, err := buildWindowRecords(tenantA, versionA, t0, end, "trace-1", rows)
	if err != nil {
		t.Fatal(err)
	}
	shuffled := append([]metricRow(nil), rows...)
	rand.New(rand.NewSource(7)).Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
	b, err := buildWindowRecords(strings.ToUpper(tenantA), strings.ToUpper(versionA), t0, end, "trace-1", shuffled)
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != 3 || len(b) != 3 {
		t.Fatalf("chunks = %d/%d, want 3", len(a), len(b))
	}
	seen := map[string]bool{}
	ids := map[string]bool{}
	var prev string
	for i := range a {
		if string(a[i].Value) != string(b[i].Value) || string(a[i].Key) != string(b[i].Key) {
			t.Fatalf("chunk %d differs between input orders / id case", i)
		}
		if string(a[i].Key) != string(metricsRecordKey(tenantA, versionA)) || a[i].Topic != DriftMetricsTopic {
			t.Fatalf("chunk %d key/topic", i)
		}
		if len(a[i].Headers) != 1 || a[i].Headers[0].Key != "trace_id" || string(a[i].Headers[0].Value) != "trace-1" {
			t.Fatalf("chunk %d headers %v", i, a[i].Headers)
		}
		ev := decodeMetricsEvent(t, a[i])
		want := []int{1000, 1000, 501}[i]
		if ev.GetChunkIndex() != int32(i) || ev.GetChunkCount() != 3 || len(ev.GetMeasurements()) != want {
			t.Fatalf("chunk %d: index %d count %d measurements %d", i, ev.GetChunkIndex(), ev.GetChunkCount(), len(ev.GetMeasurements()))
		}
		md := ev.GetMetadata()
		if md.GetTenantId() != tenantA || ev.GetModelVersionId() != versionA || ev.GetComputedBy() != "stream" ||
			!ev.GetWindowStart().AsTime().Equal(t0) || !ev.GetWindowEnd().AsTime().Equal(end) || !md.GetOccurredAt().AsTime().Equal(end) {
			t.Fatalf("chunk %d metadata %+v", i, ev)
		}
		if ids[md.GetEventId()] {
			t.Fatalf("duplicate event id across chunks")
		}
		ids[md.GetEventId()] = true
		for _, m := range ev.GetMeasurements() {
			k := m.GetFeatureName() + "/" + m.GetMetricType()
			if seen[k] {
				t.Fatalf("pair %s in two chunks", k)
			}
			if k <= prev {
				t.Fatalf("measurements not in (feature, metric) order: %s after %s", k, prev)
			}
			seen[k], prev = true, k
		}
	}
	if len(seen) != len(rows) {
		t.Fatalf("published %d pairs, want %d", len(seen), len(rows))
	}
	// Exactly 1000 is one chunk; duplicates are refused.
	if one, _ := buildWindowRecords(tenantA, versionA, t0, end, "", rowsN(1000)); len(one) != 1 || len(one[0].Headers) != 0 {
		t.Fatal("1000 rows must be one chunk without a trace header")
	}
	if _, err := buildWindowRecords(tenantA, versionA, t0, end, "", append(rowsN(2), rowsN(1)...)); err == nil {
		t.Fatal("duplicate (feature, metric) accepted")
	}
	if _, err := buildWindowRecords(tenantA, versionA, t0, end, "", nil); err == nil {
		t.Fatal("empty window accepted")
	}
}

func TestPublisher_EventIDsAreStableAndDistinct(t *testing.T) {
	end := t0.Add(WindowLength)
	a, _ := buildWindowRecords(tenantA, versionA, t0, end, "", rowsN(4))
	b, _ := buildWindowRecords(tenantA, versionA, t0, end, "", rowsN(4))
	other, _ := buildWindowRecords(tenantA, versionA, t0.Add(WindowLength), end.Add(WindowLength), "", rowsN(4))
	otherVersion, _ := buildWindowRecords(tenantA, versionB, t0, end, "", rowsN(4))
	id := func(r []*kgo.Record) string { return decodeMetricsEvent(t, r[0]).GetMetadata().GetEventId() }
	if id(a) != id(b) {
		t.Fatal("same window gave different event ids")
	}
	if id(a) == id(other) || id(a) == id(otherVersion) {
		t.Fatal("different windows share an event id")
	}
	if !isUUIDv5(id(a)) {
		t.Fatalf("event id %q is not a version-5 UUID", id(a))
	}
}

func isUUIDv5(s string) bool {
	return len(s) == 36 && s[14] == '5' && strings.ContainsAny(s[19:20], "89ab")
}

// ---- AE-57: classification of produce errors ----

func TestPublisher_ProduceErrorClassification(t *testing.T) {
	for _, e := range []error{kerr.TopicAuthorizationFailed, kerr.ClusterAuthorizationFailed, kerr.InvalidTopicException,
		kerr.MessageTooLarge, kerr.RecordListTooLarge, kerr.InvalidRecord, kerr.CorruptMessage} {
		if !errors.Is(classifyProduceError(fmt.Errorf("produce: %w", e)), errPublishPermanent) {
			t.Fatalf("%v must be permanent", e)
		}
	}
	for _, e := range []error{kerr.NotLeaderForPartition, kerr.RequestTimedOut, kerr.UnknownTopicOrPartition, context.DeadlineExceeded, errors.New("dial tcp: refused")} {
		if errors.Is(classifyProduceError(e), errPublishPermanent) {
			t.Fatalf("%v must be transient", e)
		}
	}
}

// ---- publication through the flush pipeline ----

// AE-36 (unit): a persisted window is published, then becomes terminal and
// committable; the event carries exactly the committed rows.
func TestPublisher_PersistedWindowPublishedBeforeTerminal(t *testing.T) {
	h, p := newPublishingHarness(t)
	feed(t, h, t0.Add(time.Minute), t0.Add(WindowLength+grace),
		h.rec(t, 0, 0, tenantA, versionA, t0, numericFeatures()), h.rec(t, 0, 1, tenantA, versionA, t0.Add(time.Minute), numericFeatures()))
	if len(p.published) != 1 || len(h.mx.writes) != 1 {
		t.Fatalf("published %d, writes %d", len(p.published), len(h.mx.writes))
	}
	ev := decodeMetricsEvent(t, p.published[0][0])
	if len(ev.GetMeasurements()) != len(h.mx.writes[0].rows) || ev.GetMetadata().GetTraceId() != "trace-a1a1" {
		t.Fatalf("event %+v vs rows %+v", ev, h.mx.writes[0].rows)
	}
	for i, m := range ev.GetMeasurements() {
		r := h.mx.writes[0].rows[i]
		if m.GetFeatureName() != r.FeatureName || m.GetMetricType() != r.MetricType || m.GetValue() != r.Value || m.GetSampleCount() != r.SampleCount {
			t.Fatalf("measurement %d = %+v, row %+v", i, m, r)
		}
	}
	if o, _ := h.kf.lastCommit(0); o != 2 {
		t.Fatalf("committed %d, want 2", o)
	}
	if fl := h.logs.entries("window_flushed"); len(fl) != 1 || fl[0]["published_chunks"].(float64) != 1 {
		t.Fatalf("window_flushed = %v", fl)
	}
	if h.mx.readCalls != 0 {
		t.Fatal("a just-committed window must not be read back")
	}
}

// An already-persisted window is published from the rows read back from
// the store, never recomputed (no baseline lookup, no bridge call).
func TestPublisher_AlreadyPersistedWindowReadBack(t *testing.T) {
	h, p := newPublishingHarness(t)
	id := windowID(tenantA, versionA, t0)
	stored := []metricRow{{FeatureName: "x", MetricType: "psi", Value: 0.42, SampleCount: 9}, {FeatureName: "x", MetricType: "ks", Value: 0.2, SampleCount: 9}}
	h.mx.persisted = map[string]bool{id: true}
	h.mx.stored = map[string][]metricRow{id: stored}
	feed(t, h, t0.Add(time.Minute), t0.Add(WindowLength+grace), h.rec(t, 0, 0, tenantA, versionA, t0, numericFeatures()))
	if h.br.calls != 0 || h.bl.calls != 0 || h.mx.readCalls != 1 {
		t.Fatalf("bridge %d, baseline %d, read-back %d", h.br.calls, h.bl.calls, h.mx.readCalls)
	}
	if len(p.published) != 1 {
		t.Fatalf("published %d", len(p.published))
	}
	ev := decodeMetricsEvent(t, p.published[0][0])
	if len(ev.GetMeasurements()) != 2 || ev.GetMeasurements()[0].GetMetricType() != "ks" || ev.GetMeasurements()[1].GetValue() != 0.42 {
		t.Fatalf("read-back event %+v", ev.GetMeasurements())
	}
	if ap := h.logs.entries("window_already_persisted"); len(ap) != 1 {
		t.Fatalf("window_already_persisted = %v", ap)
	}
}

// A transient publication failure keeps the window non-terminal: the
// frontier does not pass it, and the retry publishes the same events.
func TestPublisher_TransientFailureBlocksFrontierAndRetries(t *testing.T) {
	h, p := newPublishingHarness(t)
	p.failFor[windowID(tenantA, versionA, t0)] = 2
	feed(t, h, t0.Add(WindowLength+time.Second), t0.Add(WindowLength+grace),
		h.rec(t, 0, 0, tenantA, versionA, t0, numericFeatures()), h.rec(t, 0, 1, tenantA, versionA, t0.Add(WindowLength+time.Second), numericFeatures()))
	if len(p.published) != 0 || len(h.mx.writes) != 1 {
		t.Fatalf("published %d writes %d", len(p.published), len(h.mx.writes))
	}
	if _, ok := h.kf.lastCommit(0); ok {
		t.Fatal("frontier passed an unpublished persisted window")
	}
	if tf := h.logs.entries("transient_failure"); len(tf) != 1 || tf[0]["stage"] != "publish" {
		t.Fatalf("transient_failure = %v", tf)
	}
	for i := 0; i < 2; i++ {
		h.clock = h.clock.Add(3 * time.Second)
		h.mustStep(t)
	}
	if len(p.published) != 1 || len(p.attempts) != 3 || len(h.mx.writes) != 1 {
		t.Fatalf("published %d attempts %d writes %d", len(p.published), len(p.attempts), len(h.mx.writes))
	}
	for _, a := range p.attempts {
		if string(a[0].Value) != string(p.attempts[0][0].Value) {
			t.Fatal("retry published different bytes")
		}
	}
	if o, _ := h.kf.lastCommit(0); o != 1 {
		t.Fatalf("committed %d, want 1 (offset 1 is in an open window)", o)
	}
}

// AE-57 (unit): a permanent publication failure stops the worker without
// making the window terminal or committing it.
func TestPublisher_PermanentFailureIsFatal(t *testing.T) {
	h, p := newPublishingHarness(t)
	p.permanent = fmt.Errorf("%w: %w", errPublishPermanent, kerr.TopicAuthorizationFailed)
	h.clock = t0.Add(time.Minute)
	h.mustStep(t, h.rec(t, 0, 0, tenantA, versionA, t0, numericFeatures()))
	h.clock = t0.Add(WindowLength + grace)
	err := h.step(t)
	if !errors.Is(err, errPublishPermanent) {
		t.Fatalf("step error = %v", err)
	}
	if _, ok := h.kf.lastCommit(0); ok {
		t.Fatal("committed after a permanent publication failure")
	}
	if len(h.w.tr.windows) != 1 {
		t.Fatal("window must stay non-terminal for replay")
	}
	if fl := h.logs.entries("publication_failed_permanent"); len(fl) != 1 {
		t.Fatalf("publication_failed_permanent = %v", fl)
	}
	// Shutdown makes no further attempt.
	n := len(p.attempts)
	if err := h.w.shutdown("test"); err != nil {
		t.Fatal(err)
	}
	if len(p.attempts) != n {
		t.Fatal("shutdown retried publication after a permanent failure")
	}
}

// ---- AE-69: publication-ordering gate ----

// Window N fails transiently while N+1 becomes ready: N+1 is persisted but
// not published until N succeeds; then N, N+1 are published in order.
func TestPublisher_OrderingGate_LaterWindowWaitsForEarlier(t *testing.T) {
	h, p := newPublishingHarness(t)
	n0, n1 := t0, t0.Add(WindowLength)
	p.failFor[windowID(tenantA, versionA, n0)] = 1
	feed(t, h, n1.Add(time.Second), n1.Add(WindowLength+grace),
		h.rec(t, 0, 0, tenantA, versionA, n0, numericFeatures()),
		h.rec(t, 0, 1, tenantA, versionA, n1, numericFeatures()),
	)
	if len(p.published) != 0 {
		t.Fatalf("published %v while N is pending", p.publishedWindows(t))
	}
	if len(h.mx.writes) != 2 {
		t.Fatalf("writes = %d, want both windows persisted", len(h.mx.writes))
	}
	if d := h.logs.entries("publication_deferred"); len(d) != 1 || d[0]["window_start"] != n1.Format(time.RFC3339) ||
		d[0]["earlier_window_start"] != n0.Format(time.RFC3339) {
		t.Fatalf("publication_deferred = %v", d)
	}
	if _, ok := h.kf.lastCommit(0); ok {
		t.Fatal("committed while N is unpublished")
	}
	h.clock = h.clock.Add(2 * time.Second)
	h.mustStep(t)
	got := p.publishedWindows(t)
	want := []string{windowID(tenantA, versionA, n0), windowID(tenantA, versionA, n1)}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("publication order %v, want %v", got, want)
	}
	if o, _ := h.kf.lastCommit(0); o != 2 {
		t.Fatalf("committed %d, want 2", o)
	}
}

// The process restarts while N is waiting to retry: nothing was committed,
// the replay re-forms both windows, and they are published in order from
// the stored rows with the same event ids the first process built.
func TestPublisher_OrderingGate_RestartWhileWaiting(t *testing.T) {
	h1, p1 := newPublishingHarness(t)
	n0, n1 := t0, t0.Add(WindowLength)
	p1.failFor[windowID(tenantA, versionA, n0)] = 100
	recs := func(h *harness) []*kgo.Record {
		return []*kgo.Record{
			h.rec(t, 0, 0, tenantA, versionA, n0, numericFeatures()),
			h.rec(t, 0, 1, tenantA, versionA, n1, numericFeatures()),
		}
	}
	feed(t, h1, n1.Add(time.Second), n1.Add(WindowLength+grace), recs(h1)...)
	if len(p1.published) != 0 || len(h1.mx.writes) != 2 {
		t.Fatalf("phase 1: published %d writes %d", len(p1.published), len(h1.mx.writes))
	}
	firstAttemptN := p1.attempts[0]

	// Crash: a new process with the same stores, nothing committed; every
	// record is replayed.
	h2, p2 := replayHarness(t, h1, 2)
	h2.mustStep(t, recs(h2)...)
	got := p2.publishedWindows(t)
	if len(got) != 2 || got[0] != windowID(tenantA, versionA, n0) || got[1] != windowID(tenantA, versionA, n1) {
		t.Fatalf("after restart published %v", got)
	}
	if string(p2.published[0][0].Value) != string(firstAttemptN[0].Value) {
		t.Fatal("event ids/bytes changed across the restart")
	}
	if h1.mx.readCalls != 2 || len(h1.mx.writes) != 2 {
		t.Fatalf("restart: read-backs %d, writes %d (no recompute, no rewrite)", h1.mx.readCalls, len(h1.mx.writes))
	}
	if o, _ := h2.kf.lastCommit(0); o != 2 {
		t.Fatalf("committed %d, want 2", o)
	}
}

// Model versions progress independently: B publishes while A's N waits.
func TestPublisher_OrderingGate_VersionsIndependent(t *testing.T) {
	h, p := newPublishingHarness(t)
	p.failFor[windowID(tenantA, versionA, t0)] = 1
	feed(t, h, t0.Add(WindowLength+time.Second), t0.Add(2*WindowLength+grace),
		h.rec(t, 0, 0, tenantA, versionA, t0, numericFeatures()),
		h.rec(t, 0, 1, tenantA, versionB, t0, numericFeatures()),
		h.rec(t, 0, 2, tenantA, versionB, t0.Add(WindowLength), numericFeatures()),
		h.rec(t, 0, 3, tenantA, versionA, t0.Add(WindowLength), numericFeatures()),
	)
	got := p.publishedWindows(t)
	want := []string{windowID(tenantA, versionB, t0), windowID(tenantA, versionB, t0.Add(WindowLength))}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("published %v, want only version B %v", got, want)
	}
	h.clock = h.clock.Add(2 * time.Second)
	h.mustStep(t)
	got = p.publishedWindows(t)
	if len(got) != 4 || got[2] != windowID(tenantA, versionA, t0) || got[3] != windowID(tenantA, versionA, t0.Add(WindowLength)) {
		t.Fatalf("published %v", got)
	}
}

// Terminal windows that need no event — empty, skipped by the engine or
// permanently failed — never block a later window.
func TestPublisher_OrderingGate_TerminalWithoutEventDoesNotBlock(t *testing.T) {
	cases := map[string]struct {
		features map[string]*eventsv1.FeatureValue
		event    string
		steps    int
	}{
		"completed empty":  {map[string]*eventsv1.FeatureValue{"c": cat("u")}, "window_completed_empty", 1},
		"engine error":     {map[string]*eventsv1.FeatureValue{"boom": num(1)}, "window_skipped", 1},
		"bridge exhausted": {map[string]*eventsv1.FeatureValue{"flaky": num(1)}, "window_failed_permanent", 3},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h, p := newPublishingHarness(t)
			h.br.fn = func(features map[string]*featureBuffer) (*computeResult, error) {
				if _, ok := features["boom"]; ok {
					return nil, &bridgeError{kind: bridgeEngineError, errType: "InputLimitError", msg: "x"}
				}
				if _, ok := features["flaky"]; ok {
					return nil, &bridgeError{kind: bridgeTransient, errType: "timeout", msg: "x"}
				}
				return okBridge(features)
			}
			n0, n1 := t0, t0.Add(WindowLength)
			feed(t, h, n1.Add(time.Second), n1.Add(WindowLength+grace),
				h.rec(t, 0, 0, tenantA, versionA, n0, c.features), h.rec(t, 0, 1, tenantA, versionA, n1, numericFeatures()))
			for i := 1; i < c.steps; i++ {
				h.mustStep(t)
			}
			if len(h.logs.entries(c.event)) != 1 {
				t.Fatalf("%s not reached: %s", c.event, h.logs.String())
			}
			if got := p.publishedWindows(t); len(got) != 1 || got[0] != windowID(tenantA, versionA, n1) {
				t.Fatalf("published %v, want N+1", got)
			}
			if o, _ := h.kf.lastCommit(0); o != 2 {
				t.Fatalf("committed %d, want 2", o)
			}
		})
	}
}

// Duplicate publication (operator rewind) carries the same event ids and
// bytes, so downstream deduplication by event_id holds.
func TestPublisher_DuplicatePublicationKeepsEventIDs(t *testing.T) {
	h1, p1 := newPublishingHarness(t)
	feed(t, h1, t0.Add(time.Minute), t0.Add(WindowLength+grace), h1.rec(t, 0, 0, tenantA, versionA, t0, numericFeatures()))
	h2, p2 := replayHarness(t, h1, 1)
	h2.mustStep(t, h2.rec(t, 0, 0, tenantA, versionA, t0, numericFeatures()))
	if len(p1.published) != 1 || len(p2.published) != 1 || string(p1.published[0][0].Value) != string(p2.published[0][0].Value) {
		t.Fatal("republished window differs")
	}
}

// ---- e2e with kfake (NOT a real broker) ----

// failNPublisher fails the first n Publish calls, then delegates.
type failNPublisher struct {
	n     atomic.Int64
	inner windowPublisher
	calls atomic.Int64
}

func (f *failNPublisher) Publish(ctx context.Context, recs []*kgo.Record) error {
	f.calls.Add(1)
	if f.n.Add(-1) >= 0 {
		return errors.New("simulated broker outage")
	}
	return f.inner.Publish(ctx, recs)
}

func (env *e2eEnv) startPublishing(t *testing.T, now time.Time, wrapKafka func(kafkaOps) kafkaOps, wrapPub func(windowPublisher) windowPublisher) *runningWorker {
	t.Helper()
	logs := &logBuffer{}
	log := newTestLogger(logs)
	cfg := config{
		KafkaBootstrapServers: env.addrs, KafkaOperationTimeout: 5 * time.Second,
		WindowGracePeriod: 30 * time.Second, DBOperationTimeout: 10 * time.Second,
		BridgeRequestTimeout: 30 * time.Second, BridgeMaxAttempts: 3, MaxBufferedValues: 10_000_000,
		PublishTimeout: 5 * time.Second, MetricsTopicPartitions: 3, MetricsTopicReplicationFactor: 1,
	}
	br := newBridge(env.python, bridgeScriptPath, cfg.BridgeRequestTimeout, log)
	if err := br.Start(); err != nil {
		t.Fatal(err)
	}
	prod, err := newProducerClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ops := &kgoOps{}
	var k kafkaOps = ops
	if wrapKafka != nil {
		k = wrapKafka(ops)
	}
	w := newWorker(cfg, &baselineStore{pool: serviceOLTPPool(t), timeout: cfg.DBOperationTimeout},
		&metricsWriter{pool: env.metrics, timeout: cfg.DBOperationTimeout}, br, k, log)
	var pub windowPublisher = &kafkaPublisher{cl: prod, timeout: cfg.PublishTimeout}
	if wrapPub != nil {
		pub = wrapPub(pub)
	}
	w.publisher = pub
	// The clock runs in real time from now, so publication retries (whose
	// backoff is measured on this clock) actually come due.
	started := time.Now()
	w.now = func() time.Time { return now.Add(time.Since(started)).UTC() }
	cl, err := newConsumerClient(cfg, w, kgo.FetchMaxWait(200*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	ops.cl, ops.adm = cl, kadm.NewClient(cl)
	ctx, cancel := context.WithCancel(context.Background())
	rw := &runningWorker{w: w, logs: logs, cancel: cancel, done: make(chan error, 1), cl: cl}
	go func() {
		err := w.run(ctx, cl)
		cl.Close()
		prod.Close()
		br.Close()
		rw.done <- err
	}()
	t.Cleanup(func() { rw.stop(t) })
	return rw
}

// consumeMetrics reads every record currently on drift.metrics.computed.
func (env *e2eEnv) consumeMetrics(t *testing.T, want int) []*kgo.Record {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(env.addrs...), kgo.ConsumeTopics(DriftMetricsTopic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()), kgo.FetchMaxWait(200*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	var out []*kgo.Record
	deadline := time.Now().Add(30 * time.Second)
	for len(out) < want && time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		cl.PollFetches(ctx).EachRecord(func(r *kgo.Record) { out = append(out, r) })
		cancel()
	}
	return out
}

func TestE2E_PublishTopicCreatedOnceAndLeftUntouched(t *testing.T) {
	env := newE2E(t)
	cl, err := kgo.NewClient(kgo.SeedBrokers(env.addrs...))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	created, err := ensureMetricsTopic(context.Background(), cl, 3, 1)
	if err != nil || !created {
		t.Fatalf("first ensure: created=%v err=%v", created, err)
	}
	created, err = ensureMetricsTopic(context.Background(), cl, 9, 1)
	if err != nil || created {
		t.Fatalf("second ensure: created=%v err=%v", created, err)
	}
	td, err := kadm.NewClient(cl).ListTopics(context.Background(), DriftMetricsTopic)
	if err != nil || len(td[DriftMetricsTopic].Partitions) != 3 {
		t.Fatalf("topic partitions = %d (err %v), want 3 (never reconfigured)", len(td[DriftMetricsTopic].Partitions), err)
	}
}

// AE-36 / AE-70 (e2e, kfake): the first process persists window N and
// window N+1 but every publication fails, then it "crashes" without
// committing. The restarted process publishes N then N+1 from the stored
// TimescaleDB rows, and the published measurements equal the stored rows.
func TestE2E_CrashAfterCommitBeforePublishLosesNothing(t *testing.T) {
	env := newE2E(t)
	s := seedVersion(t, env.oltp)
	insertBaseline(t, env.oltp, s, newUUID(t), ptr(e2eBaseline), time.Now().Add(-time.Hour))
	cl, err := kgo.NewClient(kgo.SeedBrokers(env.addrs...))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ensureMetricsTopic(context.Background(), cl, 3, 1); err != nil {
		t.Fatal(err)
	}
	cl.Close()
	w1, w2 := t0, t0.Add(WindowLength)
	env.produce(t, append(makeEvents(s, w1, 20, 4), makeEvents(s, w2, 15, 5)...))

	failing := &failNPublisher{}
	failing.n.Store(1 << 40)
	rw1 := env.startPublishing(t, t0.Add(time.Hour), func(k kafkaOps) kafkaOps { return failingCommits{k} },
		func(p windowPublisher) windowPublisher { failing.inner = p; return failing })
	waitFor(t, "both windows persisted, N retrying, N+1 deferred", func() bool {
		return len(env.rows(t, s)) == 12 && failing.calls.Load() >= 2 && len(rw1.logs.entries("publication_deferred")) >= 1
	})
	if err := rw1.stop(t); err != nil {
		t.Fatal(err)
	}
	if c := env.committed(t); len(c) != 0 {
		t.Fatalf("offsets committed with unpublished windows: %v", c)
	}
	if n := len(env.consumeMetrics(t, 1)); n != 0 {
		t.Fatalf("%d records published by the failing process", n)
	}
	stored := env.rows(t, s)

	rw2 := env.startPublishing(t, t0.Add(time.Hour), nil, nil)
	ends := env.endOffsets(t)
	waitFor(t, "replayed, published and committed", func() bool {
		return len(rw2.logs.entries("window_already_persisted")) == 2 && sameOffsets(env.committed(t), ends)
	})
	if err := rw2.stop(t); err != nil {
		t.Fatal(err)
	}
	recs := env.consumeMetrics(t, 2)
	if len(recs) != 2 {
		t.Fatalf("published %d records, want 2", len(recs))
	}
	var starts []time.Time
	got := map[string]storedRow{}
	for _, r := range recs {
		if string(r.Key) != string(metricsRecordKey(s.tenant, s.version)) {
			t.Fatal("unexpected record key")
		}
		ev := decodeMetricsEvent(t, r)
		starts = append(starts, ev.GetWindowStart().AsTime())
		for _, m := range ev.GetMeasurements() {
			got[ev.GetWindowStart().AsTime().Format(time.RFC3339)+"/"+m.GetFeatureName()+"/"+m.GetMetricType()] = storedRow{
				Value: m.GetValue(), SampleCount: m.GetSampleCount()}
		}
	}
	if !starts[0].Equal(w1) || !starts[1].Equal(w2) {
		t.Fatalf("publication order %v", starts)
	}
	if len(got) != len(stored) {
		t.Fatalf("published %d measurements, stored %d", len(got), len(stored))
	}
	for _, r := range stored {
		g := got[r.Start.Format(time.RFC3339)+"/"+r.Feature+"/"+r.Metric]
		if g.Value != r.Value || g.SampleCount != r.SampleCount {
			t.Fatalf("published %s/%s = %+v, stored %+v", r.Feature, r.Metric, g, r)
		}
	}
	if len(rw2.logs.entries("window_flushed")) != 0 {
		t.Fatal("restart recomputed a persisted window")
	}
}

// Read-back against the real drift_metrics table: exactly the stored stream
// rows of the window, in (feature, metric) order, visible only under the
// window's own tenant.
func TestMetricsWriter_ReadWindowReturnsStoredRowsUnderTenant(t *testing.T) {
	pool := metricsPool(t)
	m := &metricsWriter{pool: pool, timeout: 10 * time.Second}
	tenant, other, version := newUUID(t), newUUID(t), newUUID(t)
	rows := []metricRow{{"z", "psi", 0.3, 4}, {"a", "js_divergence", 0.1, 4}, {"a", "chi_squared", 2.5, 4}}
	ctx := context.Background()
	if out, err := m.WriteWindow(ctx, tenant, version, t0, rows); err != nil || out != writePersisted {
		t.Fatalf("write: %v %v", out, err)
	}
	got, end, err := m.ReadWindow(ctx, tenant, version, t0)
	if err != nil {
		t.Fatal(err)
	}
	if !end.Equal(t0.Add(WindowLength)) || len(got) != 3 || got[0].MetricType != "chi_squared" || got[1].MetricType != "js_divergence" ||
		got[2].FeatureName != "z" || got[2].Value != 0.3 || got[2].SampleCount != 4 {
		t.Fatalf("read back %+v end %v", got, end)
	}
	if none, _, err := m.ReadWindow(ctx, other, version, t0); err != nil || len(none) != 0 {
		t.Fatalf("other tenant read %d rows (err %v)", len(none), err)
	}
	if none, _, err := m.ReadWindow(ctx, tenant, version, t0.Add(WindowLength)); err != nil || len(none) != 0 {
		t.Fatalf("other window read %d rows (err %v)", len(none), err)
	}
	if _, _, err := m.ReadWindow(ctx, "not-a-uuid", version, t0); !errors.Is(err, errInvalidTenant) {
		t.Fatalf("non-UUID tenant: err = %v", err)
	}
}
