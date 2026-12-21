package main

// End-to-end tests: an in-process Kafka (kfake — NOT a real broker), REAL
// PostgreSQL (baselines under RLS as fddp_app; drift_metrics from
// timeseries migration 0001 as fddp_metrics_app — a plain table, since the
// TimescaleDB extension is not available here) and the REAL Python bridge
// running the frozen drift_engine. Results are compared with a direct
// drift_engine.compute call on the same values.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"

	eventsv1 "github.com/feature-drift-platform/workers/stream-worker/gen/eventsv1"
)

const e2eBaseline = `{"format_version":1,"features":{
 "age":{"feature_type":"numeric","bin_edges":[0,18,40,65],"counts":[2,30,40,25,3]},
 "country":{"feature_type":"categorical","counts":{"SE":40,"US":35,"IN":25}},
 "member":{"feature_type":"categorical","counts":{"true":60,"false":40}}}}`

const e2eBaselineV2 = `{"format_version":1,"features":{
 "age":{"feature_type":"numeric","bin_edges":[0,30,60],"counts":[1,10,80,9]},
 "country":{"feature_type":"categorical","counts":{"SE":1,"US":98,"IN":1}},
 "member":{"feature_type":"categorical","counts":{"true":5,"false":95}}}}`

type e2eEnv struct {
	oltp, metrics *pgxpool.Pool
	python        string
	cluster       *kfake.Cluster
	addrs         []string
}

func newE2E(t *testing.T) *e2eEnv {
	t.Helper()
	env := &e2eEnv{python: testPython(t), oltp: oltpPool(t), metrics: metricsPool(t)}
	c, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(2, PredictionsRawTopic))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	env.cluster, env.addrs = c, c.ListenAddrs()
	return env
}

// e2eEvent is one produced event, kept for the direct-compute reference.
type e2eEvent struct {
	s        seededVersion
	occurred time.Time
	age      float64
	country  string
	member   bool
}

func (env *e2eEnv) produce(t *testing.T, events []e2eEvent) {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(env.addrs...), kgo.DefaultProduceTopic(PredictionsRawTopic))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	for i, e := range events {
		ev := predEvent(e.s.tenant, e.s.version, e.occurred, map[string]*eventsv1.FeatureValue{
			"age": num(e.age), "country": cat(e.country), "member": boolean(e.member),
			"embedding": emb(1, 2), "ghost": num(7), // excluded: unsupported / not in baseline
		})
		ev.ModelId = e.s.model
		rec := &kgo.Record{
			Key:     []byte(e.s.tenant + "|" + e.s.model), // Task 12 keying
			Value:   mustMarshal(t, ev),
			Headers: []kgo.RecordHeader{{Key: "trace_id", Value: []byte(fmt.Sprintf("trace-%d", i))}},
		}
		if err := cl.ProduceSync(context.Background(), rec).FirstErr(); err != nil {
			t.Fatal(err)
		}
	}
}

// failingCommits simulates a crash: nothing is ever committed.
type failingCommits struct{ kafkaOps }

func (failingCommits) Commit(context.Context, map[int32]int64) error {
	return errors.New("simulated crash: commit never reached the broker")
}

type runningWorker struct {
	w      *worker
	logs   *logBuffer
	cancel context.CancelFunc
	done   chan error
	cl     *kgo.Client
}

func (env *e2eEnv) start(t *testing.T, now time.Time, wrap func(kafkaOps) kafkaOps) *runningWorker {
	t.Helper()
	logs := &logBuffer{}
	log := newTestLogger(logs)
	cfg := config{
		KafkaBootstrapServers: env.addrs, KafkaOperationTimeout: 5 * time.Second,
		WindowGracePeriod: 30 * time.Second, DBOperationTimeout: 10 * time.Second,
		BridgeRequestTimeout: 30 * time.Second, BridgeMaxAttempts: 3, MaxBufferedValues: 10_000_000,
	}
	br := newBridge(env.python, bridgeScriptPath, cfg.BridgeRequestTimeout, log)
	if err := br.Start(); err != nil {
		t.Fatal(err)
	}
	ops := &kgoOps{}
	var k kafkaOps = ops
	if wrap != nil {
		k = wrap(ops)
	}
	w := newWorker(cfg, &baselineStore{pool: serviceOLTPPool(t), timeout: cfg.DBOperationTimeout},
		&metricsWriter{pool: env.metrics, timeout: cfg.DBOperationTimeout}, br, k, log)
	var clock atomic.Int64
	clock.Store(now.UnixNano())
	w.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	cl, err := newConsumerClient(cfg, w, kgo.FetchMaxWait(200*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	ops.cl, ops.adm = cl, kadm.NewClient(cl)
	ctx, cancel := context.WithCancel(context.Background())
	rw := &runningWorker{w: w, logs: logs, cancel: cancel, done: make(chan error, 1), cl: cl}
	go func() {
		err := w.run(ctx, cl)
		cl.Close() // leave the group (revoke callback runs)
		br.Close()
		rw.done <- err
	}()
	t.Cleanup(func() { rw.stop(t) })
	return rw
}

func (rw *runningWorker) stop(t *testing.T) error {
	t.Helper()
	if rw.cancel == nil {
		return nil
	}
	rw.cancel()
	rw.cancel = nil
	select {
	case err := <-rw.done:
		return err
	case <-time.After(60 * time.Second):
		t.Fatal("worker did not stop")
	}
	return nil
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

type storedRow struct {
	Feature, Metric string
	Start, End      time.Time
	Value           float64
	SampleCount     int64
	ComputedBy      string
}

func (env *e2eEnv) rows(t *testing.T, s seededVersion) []storedRow {
	t.Helper()
	var out []storedRow
	// Read as the TSDB owner: since Task 22 the writer login has no SELECT.
	err := tenantTx(t, metricsOwnerPool(t), s.tenant, func(ctx context.Context, tx pgx.Tx) error {
		r, err := tx.Query(ctx, `SELECT feature_name, metric_type, window_start, window_end, value, sample_count, computed_by
			FROM drift_metrics WHERE tenant_id = $1::uuid AND model_version_id = $2::uuid
			ORDER BY window_start, feature_name, metric_type`, s.tenant, s.version)
		if err != nil {
			return err
		}
		defer r.Close()
		for r.Next() {
			var x storedRow
			if err := r.Scan(&x.Feature, &x.Metric, &x.Start, &x.End, &x.Value, &x.SampleCount, &x.ComputedBy); err != nil {
				return err
			}
			out = append(out, x)
		}
		return r.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (env *e2eEnv) committed(t *testing.T) map[int32]int64 {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(env.addrs...))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	resp, err := kadm.NewClient(cl).FetchOffsets(context.Background(), ConsumerGroup)
	out := map[int32]int64{}
	if err != nil {
		return out
	}
	resp.Each(func(o kadm.OffsetResponse) {
		if o.Topic == PredictionsRawTopic && o.Err == nil && o.At >= 0 {
			out[o.Partition] = o.At
		}
	})
	return out
}

func (env *e2eEnv) endOffsets(t *testing.T) map[int32]int64 {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(env.addrs...))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	listed, err := kadm.NewClient(cl).ListEndOffsets(context.Background(), PredictionsRawTopic)
	if err != nil {
		t.Fatal(err)
	}
	out := map[int32]int64{}
	listed.Each(func(o kadm.ListedOffset) { out[o.Partition] = o.Offset })
	return out
}

func sameOffsets(a, b map[int32]int64) bool {
	for p, o := range b {
		if o == 0 {
			continue // idle partition: nothing to commit
		}
		if a[p] != o {
			return false
		}
	}
	return true
}

// expectedRows computes the reference rows of one window with a direct
// drift_engine.compute call.
func expectedRows(t *testing.T, baselineJSON string, events []e2eEvent, s seededVersion, start time.Time) map[string]storedRow {
	t.Helper()
	var ages []float64
	var countries []string
	var members []bool
	for _, e := range events {
		if e.s == s && windowStartFor(e.occurred).Equal(start) {
			ages = append(ages, e.age)
			countries = append(countries, e.country)
			members = append(members, e.member)
		}
	}
	window := map[string]any{
		"age":     map[string]any{"kind": "numeric", "values": ages},
		"country": map[string]any{"kind": "categorical", "values": countries},
		"member":  map[string]any{"kind": "boolean", "values": members},
	}
	wj, _ := json.Marshal(window)
	var rep bridgeReport
	if err := json.Unmarshal(directCompute(t, baselineJSON, string(wj)), &rep); err != nil {
		t.Fatal(err)
	}
	out := map[string]storedRow{}
	for _, r := range rowsFromReport(rep) {
		out[r.FeatureName+"/"+r.MetricType] = storedRow{Feature: r.FeatureName, Metric: r.MetricType, Start: start,
			End: start.Add(WindowLength), Value: r.Value, SampleCount: r.SampleCount, ComputedBy: "stream"}
	}
	return out
}

func checkWindow(t *testing.T, got []storedRow, start time.Time, want map[string]storedRow) {
	t.Helper()
	n := 0
	for _, r := range got {
		if !r.Start.Equal(start) {
			continue
		}
		n++
		w, ok := want[r.Feature+"/"+r.Metric]
		if !ok {
			t.Errorf("unexpected row %+v", r)
			continue
		}
		if r.Value != w.Value || r.SampleCount != w.SampleCount || !r.End.Equal(w.End) || r.ComputedBy != "stream" {
			t.Errorf("row %s/%s = %+v, want %+v", r.Feature, r.Metric, r, w)
		}
	}
	if n != len(want) {
		t.Errorf("window %s: %d rows, want %d", start.Format(time.RFC3339), n, len(want))
	}
}

func makeEvents(s seededVersion, start time.Time, n int, salt int) []e2eEvent {
	countries := []string{"SE", "US", "IN", "FR"}
	out := make([]e2eEvent, n)
	for i := range out {
		out[i] = e2eEvent{
			s:        s,
			occurred: start.Add(time.Duration(i*(290/n)) * time.Second),
			age:      float64((i*37+salt)%90) + 0.25,
			country:  countries[(i+salt)%len(countries)],
			member:   (i+salt)%3 == 0,
		}
	}
	return out
}

func TestE2E_StreamPipelineMatchesDirectCompute(t *testing.T) {
	env := newE2E(t)
	a := seedVersion(t, env.oltp)
	b := seedVersion(t, env.oltp)
	insertBaseline(t, env.oltp, a, newUUID(t), ptr(e2eBaseline), time.Now())
	insertBaseline(t, env.oltp, b, newUUID(t), ptr(e2eBaselineV2), time.Now())

	start := t0
	var events []e2eEvent
	events = append(events, makeEvents(a, start, 25, 1)...)
	events = append(events, makeEvents(a, start.Add(WindowLength), 10, 2)...)
	events = append(events, makeEvents(b, start, 12, 3)...)
	// Exact boundaries: :04:59.999 belongs to the first window, :05:00 to the next.
	events = append(events,
		e2eEvent{s: a, occurred: start.Add(5*time.Minute - time.Millisecond), age: 50, country: "IN", member: true},
		e2eEvent{s: a, occurred: start.Add(5 * time.Minute), age: 10, country: "SE", member: false},
	)
	env.produce(t, events)

	rw := env.start(t, start.Add(time.Hour), nil)
	ends := env.endOffsets(t)
	waitFor(t, "all windows flushed and committed", func() bool {
		return len(rw.logs.entries("window_flushed")) == 3 && sameOffsets(env.committed(t), ends)
	})
	if err := rw.stop(t); err != nil {
		t.Fatalf("worker: %v", err)
	}

	gotA := env.rows(t, a)
	checkWindow(t, gotA, start, expectedRows(t, e2eBaseline, events, a, start))
	checkWindow(t, gotA, start.Add(WindowLength), expectedRows(t, e2eBaseline, events, a, start.Add(WindowLength)))
	checkWindow(t, env.rows(t, b), start, expectedRows(t, e2eBaselineV2, events, b, start))
	if len(gotA) != 12 {
		t.Fatalf("tenant a rows = %d, want 2 windows × 6 metrics", len(gotA))
	}

	ex := rw.logs.entries("feature_excluded")
	reasons := map[string]bool{}
	for _, e := range ex {
		reasons[e["feature"].(string)+"/"+e["reason"].(string)] = true
	}
	if !reasons["embedding/unsupported_kind"] || !reasons["ghost/no_baseline_feature"] {
		t.Fatalf("feature_excluded = %v", ex)
	}
	if len(rw.logs.entries("bridge_started")) != 1 {
		t.Fatal("bridge_started not logged")
	}
	for _, secret := range []string{"\"SE\"", "\"FR\"", "50.25"} {
		if strings.Contains(rw.logs.String(), secret) {
			t.Fatalf("logs contain a raw feature value %s", secret)
		}
	}
	if len(rw.logs.entries("late_events"))+len(rw.logs.entries("future_event")) != 0 {
		t.Fatal("replay records must never be dropped")
	}
}

func TestE2E_CrashReplayNoDuplicatesNoPartialOverwrite(t *testing.T) {
	env := newE2E(t)
	s := seedVersion(t, env.oltp)
	insertBaseline(t, env.oltp, s, newUUID(t), ptr(e2eBaseline), time.Now().Add(-time.Hour))

	w1, w2 := t0, t0.Add(WindowLength)
	events := append(makeEvents(s, w1, 20, 4), makeEvents(s, w2, 15, 5)...)
	env.produce(t, events)

	// Phase 1: W1 is closable, W2 is not yet. W1 is persisted, then the
	// worker "crashes": no offset is ever committed.
	rw1 := env.start(t, w1.Add(WindowLength+31*time.Second), func(k kafkaOps) kafkaOps { return failingCommits{k} })
	waitFor(t, "first window flushed", func() bool { return len(rw1.logs.entries("window_flushed")) == 1 })
	if err := rw1.stop(t); err != nil {
		t.Fatal(err)
	}
	if c := env.committed(t); len(c) != 0 {
		t.Fatalf("offsets committed during the simulated crash: %v", c)
	}
	if len(rw1.logs.entries("commit_failed")) == 0 {
		t.Fatal("commit failures not logged")
	}
	before := env.rows(t, s)
	wantW1 := expectedRows(t, e2eBaseline, events, s, w1)
	checkWindow(t, before, w1, wantW1)
	if len(before) != 6 {
		t.Fatalf("rows after phase 1 = %d", len(before))
	}

	// A newer baseline appears: recomputing W1 now would give different values.
	insertBaseline(t, env.oltp, s, newUUID(t), ptr(e2eBaselineV2), time.Now())

	// Phase 2: restart. Everything is replayed from offset 0. W1 is already
	// persisted (R2) and must not be rewritten; W2 is flushed with the new
	// baseline.
	rw2 := env.start(t, t0.Add(time.Hour), nil)
	ends := env.endOffsets(t)
	waitFor(t, "replay complete and committed", func() bool {
		return len(rw2.logs.entries("window_flushed")) == 1 && sameOffsets(env.committed(t), ends)
	})
	if err := rw2.stop(t); err != nil {
		t.Fatal(err)
	}
	ap := rw2.logs.entries("window_already_persisted")
	if len(ap) != 1 || ap[0]["window_start"] != w1.Format(time.RFC3339) {
		t.Fatalf("window_already_persisted = %v", ap)
	}
	after := env.rows(t, s)
	checkWindow(t, after, w1, wantW1) // unchanged: no partial overwrite
	checkWindow(t, after, w2, expectedRows(t, e2eBaselineV2, events, s, w2))
	if len(after) != 12 {
		t.Fatalf("rows after replay = %d, want 12 (no duplicates)", len(after))
	}

	// Phase 3: rewind the group to the beginning (operator replay). Every
	// window is already persisted: nothing is written, offsets advance.
	cl, err := kgo.NewClient(kgo.SeedBrokers(env.addrs...))
	if err != nil {
		t.Fatal(err)
	}
	rewind := kadm.Offsets{}
	for p := range ends {
		rewind.Add(kadm.Offset{Topic: PredictionsRawTopic, Partition: p, At: 0, LeaderEpoch: -1})
	}
	if _, err := kadm.NewClient(cl).CommitOffsets(context.Background(), ConsumerGroup, rewind); err != nil {
		t.Fatalf("rewind: %v", err)
	}
	cl.Close()
	rw3 := env.start(t, t0.Add(time.Hour), nil)
	waitFor(t, "rewound replay complete", func() bool {
		return len(rw3.logs.entries("window_already_persisted")) == 2 && sameOffsets(env.committed(t), ends)
	})
	if err := rw3.stop(t); err != nil {
		t.Fatal(err)
	}
	final := env.rows(t, s)
	if len(final) != 12 || len(rw3.logs.entries("window_flushed")) != 0 {
		t.Fatalf("rewind rewrote rows: %d rows, %d flushes", len(final), len(rw3.logs.entries("window_flushed")))
	}
	for i := range final {
		if final[i] != after[i] {
			t.Fatalf("row changed by replay: %+v → %+v", after[i], final[i])
		}
	}
}

func TestE2E_PoisonRecordStopsWorkerWithoutCommittingIt(t *testing.T) {
	env := newE2E(t)
	s := seedVersion(t, env.oltp)
	insertBaseline(t, env.oltp, s, newUUID(t), ptr(e2eBaseline), time.Now())
	env.produce(t, makeEvents(s, t0, 5, 6))

	// First run: the window is flushed and its records committed.
	rw1 := env.start(t, t0.Add(time.Hour), nil)
	ends := env.endOffsets(t)
	waitFor(t, "flushed and committed", func() bool { return sameOffsets(env.committed(t), ends) && len(env.rows(t, s)) == 6 })
	if err := rw1.stop(t); err != nil {
		t.Fatal(err)
	}

	// A poison record (no occurred_at) followed by a valid one.
	cl, err := kgo.NewClient(kgo.SeedBrokers(env.addrs...), kgo.DefaultProduceTopic(PredictionsRawTopic))
	if err != nil {
		t.Fatal(err)
	}
	ev := predEvent(s.tenant, s.version, t0, nil)
	ev.Metadata.OccurredAt = nil
	key := []byte(s.tenant + "|" + s.model)
	res := cl.ProduceSync(context.Background(), &kgo.Record{Key: key, Value: mustMarshal(t, ev)})
	if err := res.FirstErr(); err != nil {
		t.Fatal(err)
	}
	poison := res[0].Record
	if err := cl.ProduceSync(context.Background(), &kgo.Record{Key: key, Value: mustMarshal(t, predEvent(s.tenant, s.version, t0.Add(time.Hour), nil))}).FirstErr(); err != nil {
		t.Fatal(err)
	}
	cl.Close()

	rw2 := env.start(t, t0.Add(time.Hour), nil)
	var runErr error
	select {
	case runErr = <-rw2.done:
		rw2.cancel = nil
	case <-time.After(60 * time.Second):
		t.Fatal("worker did not stop on the poison record")
	}
	var pe *poisonRecordError
	if !errors.As(runErr, &pe) || pe.Offset != poison.Offset || pe.Partition != poison.Partition || pe.Reason != "missing_occurred_at" {
		t.Fatalf("run error = %v", runErr)
	}
	if c := env.committed(t); c[poison.Partition] != poison.Offset {
		t.Fatalf("committed %v; the frontier must stop exactly at the poison offset %d", c, poison.Offset)
	}
	pl := rw2.logs.entries("poison_record")
	if len(pl) != 1 || int64(pl[0]["offset"].(float64)) != poison.Offset {
		t.Fatalf("poison_record = %v", pl)
	}
	if len(env.rows(t, s)) != 6 {
		t.Fatal("rows changed")
	}
}
