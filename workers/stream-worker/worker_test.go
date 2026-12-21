package main

// Worker tests: the flush pipeline, the commit frontier, R3/R4/R5, poison
// records and backpressure, with in-memory fakes for Kafka, the databases
// and the bridge. The real implementations are covered by bridge_test.go,
// baseline_store_test.go, metrics_writer_test.go and e2e_test.go.

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	eventsv1 "github.com/feature-drift-platform/workers/stream-worker/gen/eventsv1"
)

type fakeBaselines struct {
	mu    sync.Mutex
	stats map[string]string // model version → stats JSON
	fail  int               // transient failures to return first
	calls int
}

func (f *fakeBaselines) Latest(_ context.Context, tenant, version string) (*baseline, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.fail > 0 {
		f.fail--
		return nil, errors.New("connection refused")
	}
	s, ok := f.stats[version]
	if !ok {
		return nil, errBaselineUnavailable
	}
	return &baseline{ID: "b-" + version[:8], Stats: []byte(s)}, nil
}

type fakeWrite struct {
	tenant, version string
	start           time.Time
	rows            []metricRow
}

type fakeMetrics struct {
	mu          sync.Mutex
	persisted   map[string]bool
	writes      []fakeWrite
	existsFail  int
	writeFail   int
	existsCalls int

	// Task 19 read-back: stored holds pre-seeded windows' rows (keyed by
	// windowID); written windows are read back from writes.
	stored    map[string][]metricRow
	readFail  int
	readCalls int
}

func windowID(tenant, version string, start time.Time) string {
	return tenant + "|" + version + "|" + start.UTC().Format(time.RFC3339)
}

func (f *fakeMetrics) Exists(_ context.Context, tenant, version string, start time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.existsCalls++
	if f.existsFail > 0 {
		f.existsFail--
		return false, errors.New("timescale unavailable")
	}
	return f.persisted[windowID(tenant, version, start)], nil
}

func (f *fakeMetrics) WriteWindow(_ context.Context, tenant, version string, start time.Time, rows []metricRow) (writeOutcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.writeFail > 0 {
		f.writeFail--
		return 0, errors.New("timescale unavailable")
	}
	id := windowID(tenant, version, start)
	if f.persisted[id] {
		return writeAlreadyPersisted, nil
	}
	if f.persisted == nil {
		f.persisted = map[string]bool{}
	}
	f.persisted[id] = true
	f.writes = append(f.writes, fakeWrite{tenant, version, start, rows})
	return writePersisted, nil
}

func (f *fakeMetrics) ReadWindow(_ context.Context, tenant, version string, start time.Time) ([]metricRow, time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readCalls++
	if f.readFail > 0 {
		f.readFail--
		return nil, time.Time{}, errors.New("timescale unavailable")
	}
	id := windowID(tenant, version, start)
	if rows, ok := f.stored[id]; ok {
		return append([]metricRow(nil), rows...), start.Add(WindowLength), nil
	}
	for _, w := range f.writes {
		if windowID(w.tenant, w.version, w.start) == id {
			return append([]metricRow(nil), w.rows...), start.Add(WindowLength), nil
		}
	}
	return nil, time.Time{}, nil
}

type fakeBridge struct {
	mu    sync.Mutex
	fn    func(features map[string]*featureBuffer) (*computeResult, error)
	calls int
	seen  []map[string]int // feature → value count, per call
}

func (f *fakeBridge) Compute(_ []byte, features map[string]*featureBuffer) (*computeResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	counts := map[string]int{}
	for n, fb := range features {
		counts[n] = fb.len()
	}
	f.seen = append(f.seen, counts)
	return f.fn(features)
}

// okBridge returns one psi row per numeric feature with sample_count = len.
func okBridge(features map[string]*featureBuffer) (*computeResult, error) {
	var rep bridgeReport
	names := make([]string, 0, len(features))
	for n := range features {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fb := features[n]
		if fb.kind != kindNumeric {
			continue
		}
		v := 0.5
		rep.Features = append(rep.Features, bridgeFeatureResult{Name: n, FeatureType: "numeric", WindowCount: int64(fb.len()),
			DetectorResults: []bridgeDetectorResult{{MetricType: "psi", Value: &v, Status: "ok"}}})
	}
	return &computeResult{Report: rep}, nil
}

type fakeKafka struct {
	mu         sync.Mutex
	commits    []map[int32]int64
	committed  map[int32]int64
	ends       map[int32]int64
	commitFail int
	paused     map[int32]bool
	pauses     int
	resumes    int
}

func (f *fakeKafka) Commit(_ context.Context, offs map[int32]int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.commitFail > 0 {
		f.commitFail--
		return errors.New("coordinator not available")
	}
	c := map[int32]int64{}
	for p, o := range offs {
		c[p] = o
		if f.committed == nil {
			f.committed = map[int32]int64{}
		}
		f.committed[p] = o
	}
	f.commits = append(f.commits, c)
	return nil
}

func (f *fakeKafka) EndOffsets(_ context.Context, parts []int32) (map[int32]int64, error) {
	out := map[int32]int64{}
	for _, p := range parts {
		out[p] = f.ends[p]
	}
	return out, nil
}

func (f *fakeKafka) CommittedOffsets(_ context.Context, parts []int32) (map[int32]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[int32]int64{}
	for _, p := range parts {
		if o, ok := f.committed[p]; ok {
			out[p] = o
		}
	}
	return out, nil
}

func (f *fakeKafka) Pause(parts []int32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.paused == nil {
		f.paused = map[int32]bool{}
	}
	for _, p := range parts {
		f.paused[p] = true
	}
	f.pauses++
}

func (f *fakeKafka) Resume(parts []int32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range parts {
		delete(f.paused, p)
	}
	f.resumes++
}

func (f *fakeKafka) lastCommit(p int32) (int64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.committed[p]
	return o, ok
}

type harness struct {
	w     *worker
	bl    *fakeBaselines
	mx    *fakeMetrics
	br    *fakeBridge
	kf    *fakeKafka
	logs  *logBuffer
	clock time.Time
}

const testStats = `{"format_version":1,"features":{}}`

func newHarness(t *testing.T, cfgMod func(*config)) *harness {
	t.Helper()
	cfg := config{WindowGracePeriod: grace, MaxBufferedValues: 1_000_000, KafkaOperationTimeout: time.Second, BridgeMaxAttempts: 3}
	if cfgMod != nil {
		cfgMod(&cfg)
	}
	h := &harness{
		bl:    &fakeBaselines{stats: map[string]string{versionA: testStats, versionB: testStats}},
		mx:    &fakeMetrics{},
		br:    &fakeBridge{fn: okBridge},
		kf:    &fakeKafka{ends: map[int32]int64{0: 0, 1: 0}},
		logs:  &logBuffer{},
		clock: t0.Add(time.Minute),
	}
	h.w = newWorker(cfg, h.bl, h.mx, h.br, h.kf, newTestLogger(h.logs))
	h.w.now = func() time.Time { return h.clock }
	h.w.shutdownBudget = 5 * time.Second
	h.w.onAssigned([]int32{0, 1})
	return h
}

func (h *harness) rec(t *testing.T, p int32, off int64, tenant, version string, occurred time.Time, f map[string]*eventsv1.FeatureValue) *kgo.Record {
	return &kgo.Record{Topic: PredictionsRawTopic, Partition: p, Offset: off,
		Value: mustMarshal(t, predEvent(tenant, version, occurred, f)), Headers: []kgo.RecordHeader{{Key: "trace_id", Value: []byte("trace-" + version[:4])}}}
}

// step runs one loop iteration body (init, records, tick) like run does.
func (h *harness) step(t *testing.T, recs ...*kgo.Record) error {
	t.Helper()
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	h.w.initPartitions(context.Background())
	if err := h.w.handleRecords(recs); err != nil {
		return err
	}
	return h.w.tick(context.Background())
}

func (h *harness) mustStep(t *testing.T, recs ...*kgo.Record) {
	t.Helper()
	if err := h.step(t, recs...); err != nil {
		t.Fatal(err)
	}
}

func TestWorker_FlushPersistsAndAdvancesFrontier(t *testing.T) {
	h := newHarness(t, nil)
	f := map[string]*eventsv1.FeatureValue{"x": num(1), "c": cat("SECRET-CATEGORY"), "e": emb(1)}
	h.clock = t0.Add(5 * time.Minute)
	h.mustStep(t,
		h.rec(t, 0, 0, tenantA, versionA, t0, f),
		h.rec(t, 0, 1, tenantA, versionA, t0.Add(time.Minute), f),
		h.rec(t, 0, 2, tenantA, versionA, t0.Add(5*time.Minute+10*time.Second), f), // next window: stays open
	)
	if len(h.mx.writes) != 0 {
		t.Fatal("flushed before close")
	}
	if _, ok := h.kf.lastCommit(0); ok {
		t.Fatal("committed while every record is in an open window")
	}
	h.clock = t0.Add(5*time.Minute + grace)
	h.mustStep(t)
	if len(h.mx.writes) != 1 {
		t.Fatalf("writes = %+v", h.mx.writes)
	}
	w := h.mx.writes[0]
	if w.tenant != tenantA || w.version != versionA || !w.start.Equal(t0) || len(w.rows) != 1 || w.rows[0].SampleCount != 2 {
		t.Fatalf("write = %+v", w)
	}
	if got := h.br.seen[0]; got["x"] != 2 || got["c"] != 2 || len(got) != 2 {
		t.Fatalf("bridge got %v (embedding must be excluded)", got)
	}
	if o, _ := h.kf.lastCommit(0); o != 2 {
		t.Fatalf("committed %d, want 2 (offset 2 is in an open window)", o)
	}
	fl := h.logs.entries("window_flushed")
	if len(fl) != 1 || fl[0]["tenant_id"] != tenantA || fl[0]["window_start"] != "2026-10-07T12:00:00Z" ||
		fl[0]["offset_min"].(float64) != 0 || fl[0]["offset_max"].(float64) != 1 || fl[0]["trace_id"] != "trace-a1a1" {
		t.Fatalf("window_flushed = %v", fl)
	}
	ex := h.logs.entries("feature_excluded")
	if len(ex) != 1 || ex[0]["feature"] != "e" || ex[0]["reason"] != "unsupported_kind" {
		t.Fatalf("feature_excluded = %v", ex)
	}
	if strings.Contains(h.logs.String(), "SECRET-CATEGORY") {
		t.Fatal("raw feature value logged")
	}
}

func TestWorker_TerminalOutcomesAdvanceFrontier(t *testing.T) {
	closeAt := t0.Add(5*time.Minute + grace)
	cases := map[string]struct {
		setup     func(h *harness)
		features  map[string]*eventsv1.FeatureValue
		event     string
		writes    int
		bridgeHit bool
	}{
		"already persisted (R2 pre-check)": {
			setup:    func(h *harness) { h.mx.persisted = map[string]bool{windowID(tenantA, versionA, t0): true} },
			features: map[string]*eventsv1.FeatureValue{"x": num(1)}, event: "window_already_persisted",
		},
		"no baseline (R4)": {
			setup:    func(h *harness) { delete(h.bl.stats, versionA) },
			features: map[string]*eventsv1.FeatureValue{"x": num(1)}, event: "window_skipped",
		},
		"engine error (R4)": {
			setup: func(h *harness) {
				h.br.fn = func(map[string]*featureBuffer) (*computeResult, error) {
					return nil, &bridgeError{kind: bridgeEngineError, errType: "InvalidBaselineError", msg: "bad edges"}
				}
			},
			features: map[string]*eventsv1.FeatureValue{"x": num(1)}, event: "window_skipped", bridgeHit: true,
		},
		"only unsupported features": {
			features: map[string]*eventsv1.FeatureValue{"e": emb(1, 2)}, event: "window_completed_empty",
		},
		"insufficient data only": {
			setup: func(h *harness) {
				h.br.fn = func(map[string]*featureBuffer) (*computeResult, error) {
					return &computeResult{Report: bridgeReport{Features: []bridgeFeatureResult{{Name: "x", DetectorResults: []bridgeDetectorResult{{MetricType: "psi", Status: "insufficient_data"}}}}}}, nil
				}
			},
			features: map[string]*eventsv1.FeatureValue{"x": num(1)}, event: "window_completed_empty", bridgeHit: true,
		},
		"write finds window already persisted (R2 in transaction)": {
			setup: func(h *harness) {
				h.br.fn = func(f map[string]*featureBuffer) (*computeResult, error) {
					h.mx.persisted = map[string]bool{windowID(tenantA, versionA, t0): true} // concurrent flush won
					return okBridge(f)
				}
			},
			features: map[string]*eventsv1.FeatureValue{"x": num(1)}, event: "window_already_persisted", bridgeHit: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			if tc.setup != nil {
				tc.setup(h)
			}
			h.mustStep(t, h.rec(t, 0, 0, tenantA, versionA, t0, tc.features), h.rec(t, 0, 1, tenantA, versionA, t0, tc.features))
			h.clock = closeAt
			h.mustStep(t)
			if len(h.logs.entries(tc.event)) != 1 {
				t.Fatalf("%s not logged:\n%s", tc.event, h.logs.String())
			}
			if len(h.mx.writes) != tc.writes || (h.br.calls > 0) != tc.bridgeHit {
				t.Fatalf("writes=%d bridge calls=%d", len(h.mx.writes), h.br.calls)
			}
			if o, _ := h.kf.lastCommit(0); o != 2 {
				t.Fatalf("committed %d, want 2", o)
			}
			if len(h.w.tr.windows) != 0 || h.w.tr.buffered != 0 {
				t.Fatal("terminal window not released")
			}
		})
	}
}

func TestWorker_OverLimitWindowSkipped(t *testing.T) {
	h := newHarness(t, nil)
	h.mustStep(t, h.rec(t, 0, 0, tenantA, versionA, t0, map[string]*eventsv1.FeatureValue{"x": num(1)}))
	for _, w := range h.w.tr.windows {
		w.overLimit = true
	}
	h.clock = t0.Add(5*time.Minute + grace)
	h.mustStep(t)
	sk := h.logs.entries("window_skipped")
	if len(sk) != 1 || sk[0]["reason"] != "feature_value_limit" || h.br.calls != 0 || h.mx.existsCalls != 0 {
		t.Fatalf("skipped = %v bridge=%d", sk, h.br.calls)
	}
	if o, _ := h.kf.lastCommit(0); o != 1 {
		t.Fatal("frontier did not advance")
	}
}

func TestWorker_R5BridgeFailuresAreBounded(t *testing.T) {
	h := newHarness(t, func(c *config) { c.BridgeMaxAttempts = 3 })
	h.br.fn = func(map[string]*featureBuffer) (*computeResult, error) {
		return nil, &bridgeError{kind: bridgeTransient, errType: "eof", msg: "bridge process closed its output"}
	}
	h.mustStep(t, h.rec(t, 0, 0, tenantA, versionA, t0, map[string]*eventsv1.FeatureValue{"x": num(1)}))
	h.clock = t0.Add(5*time.Minute + grace)
	for i := 1; i <= 2; i++ {
		h.mustStep(t)
		if h.br.calls != i {
			t.Fatalf("attempt %d: bridge calls = %d (retry must be immediate)", i, h.br.calls)
		}
		if _, ok := h.kf.lastCommit(0); ok {
			t.Fatalf("attempt %d: frontier advanced while retrying", i)
		}
	}
	h.mustStep(t)
	if h.br.calls != 3 || len(h.logs.entries("window_failed_permanent")) != 1 || len(h.mx.writes) != 0 {
		t.Fatalf("calls=%d logs=%s", h.br.calls, h.logs.String())
	}
	if n := len(h.logs.entries("transient_failure")); n != 3 {
		t.Fatalf("transient_failure logs = %d", n)
	}
	if o, _ := h.kf.lastCommit(0); o != 1 {
		t.Fatal("FAILED_PERMANENT must advance the frontier")
	}
	h.mustStep(t)
	if h.br.calls != 3 {
		t.Fatal("failed window retried")
	}
}

func TestWorker_R5SucceedsWithinAttempts(t *testing.T) {
	h := newHarness(t, func(c *config) { c.BridgeMaxAttempts = 3 })
	fails := 2
	h.br.fn = func(f map[string]*featureBuffer) (*computeResult, error) {
		if fails > 0 {
			fails--
			return nil, &bridgeError{kind: bridgeTransient, errType: "timeout", msg: "read timed out"}
		}
		return okBridge(f)
	}
	h.mustStep(t, h.rec(t, 0, 0, tenantA, versionA, t0, map[string]*eventsv1.FeatureValue{"x": num(1)}))
	h.clock = t0.Add(5*time.Minute + grace)
	h.mustStep(t)
	h.mustStep(t)
	h.mustStep(t)
	if len(h.mx.writes) != 1 || len(h.logs.entries("window_flushed")) != 1 {
		t.Fatalf("writes=%d", len(h.mx.writes))
	}
}

func TestWorker_DatabaseFailuresAreTransientAndUnbounded(t *testing.T) {
	h := newHarness(t, nil)
	h.mx.existsFail = 2
	h.bl.fail = 1
	h.mx.writeFail = 1
	h.mustStep(t, h.rec(t, 0, 0, tenantA, versionA, t0, map[string]*eventsv1.FeatureValue{"x": num(1)}))
	h.clock = t0.Add(5*time.Minute + grace)
	h.mustStep(t) // exists fails (1)
	h.mustStep(t) // in backoff: no attempt
	if h.mx.existsCalls != 1 {
		t.Fatalf("backoff ignored: exists calls = %d", h.mx.existsCalls)
	}
	h.clock = h.clock.Add(time.Second)
	h.mustStep(t) // exists fails (2), backoff 2s
	h.clock = h.clock.Add(2 * time.Second)
	h.mustStep(t) // baseline fails, backoff 4s
	h.clock = h.clock.Add(4 * time.Second)
	h.mustStep(t) // write fails, backoff 8s
	if _, ok := h.kf.lastCommit(0); ok || len(h.mx.writes) != 0 {
		t.Fatal("frontier advanced during DB failures")
	}
	h.clock = h.clock.Add(8 * time.Second)
	h.mustStep(t)
	if len(h.mx.writes) != 1 {
		t.Fatalf("writes = %d", len(h.mx.writes))
	}
	if o, _ := h.kf.lastCommit(0); o != 1 {
		t.Fatal("not committed after recovery")
	}
	tf := h.logs.entries("transient_failure")
	if len(tf) != 4 || tf[0]["stage"] != "metrics_exists" || tf[2]["stage"] != "baseline_lookup" || tf[3]["stage"] != "metrics_write" {
		t.Fatalf("transient_failure = %v", tf)
	}
	if h.w.maxDBBackoff != 30*time.Second {
		t.Fatal("backoff cap")
	}
}

func TestWorker_PoisonRecordStopsAndBlocksFrontier(t *testing.T) {
	h := newHarness(t, nil)
	good := map[string]*eventsv1.FeatureValue{"x": num(1)}
	bad := &kgo.Record{Topic: PredictionsRawTopic, Partition: 0, Offset: 2, Value: []byte{0xff, 0x01, 0x02, 'S', 'E', 'C'}}
	err := h.step(t,
		h.rec(t, 0, 0, tenantA, versionA, t0, good),
		h.rec(t, 0, 1, tenantA, versionA, t0, good),
		bad,
		h.rec(t, 0, 3, tenantA, versionA, t0, good),
	)
	var pe *poisonRecordError
	if !errors.As(err, &pe) || pe.Offset != 2 || pe.Reason != "protobuf_decode_failed" {
		t.Fatalf("err = %v", err)
	}
	if w := h.w.tr.windows[windowKey{0, tenantA, versionA, t0.Unix()}]; w == nil || w.records != 2 {
		t.Fatal("records after the poison record must not be processed")
	}
	pl := h.logs.entries("poison_record")
	if len(pl) != 1 || pl[0]["offset"].(float64) != 2 || pl[0]["partition"].(float64) != 0 {
		t.Fatalf("poison_record = %v", pl)
	}
	// Shutdown flushes the closable window and commits — but never at or past the poison offset.
	h.clock = t0.Add(5*time.Minute + grace)
	if err := h.w.shutdown("poison_record"); err != nil {
		t.Fatal(err)
	}
	if o, _ := h.kf.lastCommit(0); o != 2 {
		t.Fatalf("committed %d, want 2 (the poison offset itself is never committed)", o)
	}
}

func TestWorker_PoisonReasonsFromMetadata(t *testing.T) {
	h := newHarness(t, nil)
	ev := predEvent(tenantA, versionA, t0, nil)
	ev.Metadata.TenantId = "not-a-uuid"
	err := h.step(t, &kgo.Record{Partition: 1, Offset: 0, Value: mustMarshal(t, ev)})
	var pe *poisonRecordError
	if !errors.As(err, &pe) || pe.Reason != "invalid_tenant_id" || pe.Partition != 1 {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(h.logs.String(), "not-a-uuid") {
		t.Fatal("poison log echoes record content")
	}
}

func TestWorker_LateAndFutureLoggedAggregated(t *testing.T) {
	h := newHarness(t, nil)
	h.clock = t0.Add(time.Hour)
	f := map[string]*eventsv1.FeatureValue{"x": num(1)}
	h.mustStep(t,
		h.rec(t, 0, 0, tenantA, versionA, t0, f),
		h.rec(t, 0, 1, tenantA, versionA, t0.Add(time.Minute), f),
		h.rec(t, 0, 2, tenantA, versionA, t0.Add(3*time.Hour), f),
	)
	late := h.logs.entries("late_events")
	if len(late) != 1 || late[0]["count"].(float64) != 2 || late[0]["offset_min"].(float64) != 0 || late[0]["offset_max"].(float64) != 1 {
		t.Fatalf("late_events = %v", late)
	}
	if len(h.logs.entries("future_event")) != 1 {
		t.Fatal("future_event not logged")
	}
	if o, _ := h.kf.lastCommit(0); o != 3 {
		t.Fatalf("dropped records are terminal: committed %d, want 3", o)
	}
}

func TestWorker_CommitFailureRetriedNextCycle(t *testing.T) {
	h := newHarness(t, nil)
	h.kf.commitFail = 1
	h.mustStep(t, h.rec(t, 0, 0, tenantA, versionA, t0, map[string]*eventsv1.FeatureValue{"x": num(1)}))
	h.clock = t0.Add(5*time.Minute + grace)
	h.mustStep(t)
	if len(h.logs.entries("commit_failed")) != 1 {
		t.Fatal("commit_failed not logged")
	}
	if _, ok := h.kf.lastCommit(0); ok {
		t.Fatal("commit should have failed")
	}
	h.mustStep(t)
	if o, _ := h.kf.lastCommit(0); o != 1 {
		t.Fatal("commit not retried")
	}
}

func TestWorker_BackpressurePausesAndResumes(t *testing.T) {
	h := newHarness(t, func(c *config) { c.MaxBufferedValues = 3 })
	h.kf.ends = map[int32]int64{0: 0, 1: 10} // partition 1 is replaying
	f := map[string]*eventsv1.FeatureValue{"x": num(1), "y": num(2)}
	h.mustStep(t,
		h.rec(t, 0, 0, tenantA, versionA, t0, f),
		h.rec(t, 0, 1, tenantA, versionA, t0, f),
		h.rec(t, 1, 0, tenantB, versionA, t0, f),
	)
	pl := h.logs.entries("backpressure_paused")
	if len(pl) != 1 || !h.kf.paused[0] || h.kf.paused[1] {
		t.Fatalf("paused = %v logs=%v (only caught-up partitions are paused)", h.kf.paused, pl)
	}
	h.clock = t0.Add(5*time.Minute + grace)
	h.mustStep(t)
	if len(h.logs.entries("backpressure_resumed")) != 1 || h.kf.paused[0] {
		t.Fatalf("not resumed: buffered=%d", h.w.tr.buffered)
	}
}

func TestWorker_RevokeFlushesClosableCommitsAndDropsOpen(t *testing.T) {
	h := newHarness(t, nil)
	f := map[string]*eventsv1.FeatureValue{"x": num(1)}
	h.clock = t0.Add(5 * time.Minute)
	h.mustStep(t,
		h.rec(t, 0, 0, tenantA, versionA, t0, f),                    // closable at revoke time
		h.rec(t, 0, 1, tenantA, versionA, t0.Add(5*time.Minute), f), // open
		h.rec(t, 1, 0, tenantB, versionA, t0, f),                    // other partition, kept
	)
	h.clock = t0.Add(5*time.Minute + grace)
	h.w.onRevoked(context.Background(), []int32{0})
	if len(h.mx.writes) != 1 || h.mx.writes[0].tenant != tenantA {
		t.Fatalf("writes = %+v", h.mx.writes)
	}
	if o, _ := h.kf.lastCommit(0); o != 1 {
		t.Fatalf("committed %d, want 1 (open window not committed)", o)
	}
	if _, ok := h.kf.lastCommit(1); ok {
		t.Fatal("revoke of partition 0 committed partition 1")
	}
	if len(h.w.tr.windows) != 1 || h.w.tr.partitions[0] != nil {
		t.Fatal("partition 0 state not dropped")
	}
	h.w.onLost([]int32{1})
	if len(h.w.tr.windows) != 0 || len(h.mx.writes) != 1 {
		t.Fatal("lost partition must be dropped without flushing")
	}
	if _, ok := h.kf.lastCommit(1); ok {
		t.Fatal("lost partition committed")
	}
}

func TestWorker_ShutdownFlushesOnlyClosableWindows(t *testing.T) {
	h := newHarness(t, nil)
	f := map[string]*eventsv1.FeatureValue{"x": num(1)}
	h.clock = t0.Add(5 * time.Minute)
	h.mustStep(t,
		h.rec(t, 0, 0, tenantA, versionA, t0, f),
		h.rec(t, 0, 1, tenantA, versionA, t0.Add(5*time.Minute), f),
	)
	// A CLOSING window in DB backoff gets one final attempt at shutdown.
	h.mx.existsFail = 1
	h.clock = t0.Add(5*time.Minute + grace)
	h.mustStep(t)
	if len(h.mx.writes) != 0 {
		t.Fatal("unexpected write")
	}
	if err := h.w.shutdown("signal"); err != nil {
		t.Fatal(err)
	}
	if len(h.mx.writes) != 1 {
		t.Fatalf("closable window not flushed at shutdown: %d", len(h.mx.writes))
	}
	if o, _ := h.kf.lastCommit(0); o != 1 {
		t.Fatalf("committed %d, want 1", o)
	}
	sd := h.logs.entries("shutdown")
	if len(sd) == 0 || sd[len(sd)-1]["uncommitted_open_windows"].(float64) != 1 {
		t.Fatalf("shutdown log = %v", sd)
	}
}

func TestWorker_FatalBridgeStopsTheWorker(t *testing.T) {
	h := newHarness(t, nil)
	fatal := &bridgeError{kind: bridgeFatal, errType: "handshake_failed", msg: "no handshake"}
	h.br.fn = func(map[string]*featureBuffer) (*computeResult, error) { return nil, fatal }
	h.mustStep(t, h.rec(t, 0, 0, tenantA, versionA, t0, map[string]*eventsv1.FeatureValue{"x": num(1)}))
	h.clock = t0.Add(5*time.Minute + grace)
	if err := h.step(t); !errors.Is(err, fatal) {
		t.Fatalf("err = %v", err)
	}
	// No further flush is attempted afterwards (e.g. from a revoke during client close).
	h.w.onRevoked(context.Background(), []int32{0})
	if h.br.calls != 1 {
		t.Fatalf("bridge calls = %d", h.br.calls)
	}
	if _, ok := h.kf.lastCommit(0); ok {
		t.Fatal("window of a fatal flush committed")
	}
}

func TestWorker_ReplayEndFromKafkaAtAssignment(t *testing.T) {
	h := newHarness(t, nil)
	h.kf.ends = map[int32]int64{0: 2, 1: 0}
	h.kf.committed = map[int32]int64{0: 0}
	h.clock = t0.Add(time.Hour) // every record below is far past its window close
	f := map[string]*eventsv1.FeatureValue{"x": num(1)}
	h.mustStep(t, h.rec(t, 0, 0, tenantA, versionA, t0, f))
	if len(h.logs.entries("late_events")) != 0 || len(h.mx.writes) != 0 {
		t.Fatal("replay record dropped or window closed before catch-up")
	}
	h.mustStep(t, h.rec(t, 0, 1, tenantA, versionA, t0, f))
	if len(h.mx.writes) != 1 || h.mx.writes[0].rows[0].SampleCount != 2 {
		t.Fatalf("writes after catch-up = %+v", h.mx.writes)
	}
	h.mustStep(t, h.rec(t, 0, 2, tenantA, versionA, t0, f))
	if len(h.logs.entries("late_events")) != 1 {
		t.Fatal("live record past close not dropped as late")
	}
}
