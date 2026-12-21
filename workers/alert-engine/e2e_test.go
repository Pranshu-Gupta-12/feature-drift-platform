package main

// End-to-end tests of the evaluator loop: an in-process Kafka (kfake — NOT
// a real broker; the real-broker gates AE-65..AE-68 are separate) and the
// REAL PostgreSQL test database with migrations 0001–0019.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
)

type kafkaEnv struct {
	cluster *kfake.Cluster
	addrs   []string
}

func newKafka(t *testing.T) *kafkaEnv {
	t.Helper()
	c, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(3, MeasurementsTopic))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return &kafkaEnv{cluster: c, addrs: c.ListenAddrs()}
}

func streamRecordKey(tenant, version string) []byte {
	sum := sha256.Sum256([]byte(strings.ToLower(tenant) + ":" + strings.ToLower(version)))
	return []byte(hex.EncodeToString(sum[:]))
}

// produce writes raw values for (tenant, version) with the stream worker's
// key, synchronously and in order.
func (k *kafkaEnv) produce(t *testing.T, tenant, version string, values ...[]byte) {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(k.addrs...), kgo.DefaultProduceTopic(MeasurementsTopic),
		kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	for _, v := range values {
		if err := cl.ProduceSync(context.Background(), &kgo.Record{Key: streamRecordKey(tenant, version), Value: v}).FirstErr(); err != nil {
			t.Fatal(err)
		}
	}
}

func (k *kafkaEnv) committed(t *testing.T) map[int32]int64 {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(k.addrs...))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	out := map[int32]int64{}
	resp, err := kadm.NewClient(cl).FetchOffsets(context.Background(), ConsumerGroup)
	if err != nil {
		return out
	}
	resp.Each(func(o kadm.OffsetResponse) {
		if o.Topic == MeasurementsTopic && o.Err == nil && o.At >= 0 {
			out[o.Partition] = o.At
		}
	})
	return out
}

func (k *kafkaEnv) ends(t *testing.T) map[int32]int64 {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(k.addrs...))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	listed, err := kadm.NewClient(cl).ListEndOffsets(context.Background(), MeasurementsTopic)
	if err != nil {
		t.Fatal(err)
	}
	out := map[int32]int64{}
	listed.Each(func(o kadm.ListedOffset) {
		if o.Offset > 0 {
			out[o.Partition] = o.Offset
		}
	})
	return out
}

func (k *kafkaEnv) allCommitted(t *testing.T) bool {
	c := k.committed(t)
	for p, o := range k.ends(t) {
		if c[p] != o {
			return false
		}
	}
	return true
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// commitFailing simulates a process that dies after its database commits
// and before any offset commit reaches the broker.
type commitFailing struct{ *kgo.Client }

func (commitFailing) CommitRecords(context.Context, ...*kgo.Record) error {
	return errors.New("simulated crash: offset commit never reached the broker")
}

type running struct {
	logs   *logBuffer
	cancel context.CancelFunc
	done   chan error
}

func (r *running) stop(t *testing.T) error {
	t.Helper()
	if r.cancel == nil {
		return nil
	}
	r.cancel()
	r.cancel = nil
	select {
	case err := <-r.done:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("evaluator did not stop")
	}
	return nil
}

// startEvaluator runs the evaluator loop over db, optionally wrapping the
// client (commit behavior).
func (k *kafkaEnv) startEvaluator(t *testing.T, db processor, wrap func(*kgo.Client) pollClient) *running {
	t.Helper()
	logs := &logBuffer{}
	cfg := config{KafkaBootstrapServers: k.addrs, KafkaOperationTimeout: 5 * time.Second, MaxPollRecords: 50}
	cl, err := newConsumerClient(cfg, kgo.FetchMaxWait(100*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	var pc pollClient = cl
	if wrap != nil {
		pc = wrap(cl)
	}
	ev := newEvaluator(db, newTestLogger(logs), cfg)
	ev.backoffMin, ev.backoffMax = 10*time.Millisecond, 50*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	r := &running{logs: logs, cancel: cancel, done: make(chan error, 1)}
	go func() {
		err := ev.run(ctx, pc)
		cl.Close()
		r.done <- err
	}()
	t.Cleanup(func() { _ = r.stop(t) })
	return r
}

// flakyDB wraps a processor: process fails failProcess times with a
// transient (connection) error, quarantine fails failQuarantine times;
// block, when set, holds process until released.
type flakyDB struct {
	processor
	failProcess, failQuarantine atomic.Int64
	processCalls                atomic.Int64
	block                       chan struct{}
	entered                     chan struct{}
}

func (f *flakyDB) process(ctx context.Context, ev *measurementEvent) (processResult, error) {
	f.processCalls.Add(1)
	if f.block != nil {
		f.entered <- struct{}{}
		<-f.block
	}
	if f.failProcess.Add(-1) >= 0 {
		return processResult{}, errors.New("dial tcp 127.0.0.1:5432: connect: connection refused")
	}
	return f.processor.process(ctx, ev)
}

func (f *flakyDB) quarantine(ctx context.Context, topic string, p int32, off int64, reason string, value []byte) error {
	if f.failQuarantine.Add(-1) >= 0 {
		return errors.New("dial tcp 127.0.0.1:5432: connect: connection refused")
	}
	return f.processor.quarantine(ctx, topic, p, off, reason, value)
}

func quarantineRows(t *testing.T, tenant string) []string {
	t.Helper()
	owner := ownerPool(t, sharedDB())
	rows, err := owner.Query(context.Background(), `SELECT reason FROM alert_engine_quarantine WHERE tenant_id = $1 ORDER BY id`, tenant)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var r string
		_ = rows.Scan(&r)
		out = append(out, r)
	}
	return out
}

func spec(f *fixture, start time.Time, ms ...m) eventSpec {
	return eventSpec{tenant: f.tenant, version: f.version, start: start, ms: ms}
}

// AE-16, AE-22, AE-47 (kfake): duplicate deliveries and windows flow
// through the consumer group; offsets are committed after the database;
// logs carry no feature names or values.
func TestE2E_EvaluatorEndToEnd(t *testing.T) {
	k := newKafka(t)
	owner := ownerPool(t, sharedDB())
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{feature: "SECRETFEATURE_income", threshold: 0.2, enabled: true})
	n0 := spec(f, t0, m{"SECRETFEATURE_income", "psi", 0.987654}).bytes(t)
	n1 := spec(f, t0.Add(windowLen), m{"SECRETFEATURE_income", "psi", 0.876543}).bytes(t)
	k.produce(t, f.tenant, f.version, n0, n0, n1, n0)
	r := k.startEvaluator(t, newStore(t, nil), nil)
	waitFor(t, "all records evaluated and committed", func() bool { return k.allCommitted(t) })
	if err := r.stop(t); err != nil {
		t.Fatal(err)
	}
	as := alertsOf(t, owner, rule)
	if len(as) != 1 || as[0].Breaches != 2 || len(outboxOf(t, owner, f.tenant)) != 1 || len(auditOf(t, owner, f.tenant)) != 1 {
		t.Fatalf("alerts %+v", as)
	}
	logs := r.logs.String()
	if n := strings.Count(logs, `"event":"measurement_evaluated"`); n != 4 {
		t.Fatalf("measurement_evaluated logged %d times, want 4", n)
	}
	for _, secret := range []string{"SECRETFEATURE", "0.987654", "0.876543", "password", "fddp_app_local_only"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("logs contain %q", secret)
		}
	}
}

// AE-22: a crash after the database commit and before the offset commit
// redelivers the records; the watermark makes them no-ops.
func TestE2E_CrashAfterDatabaseCommitBeforeOffsetCommit(t *testing.T) {
	k := newKafka(t)
	owner := ownerPool(t, sharedDB())
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	k.produce(t, f.tenant, f.version, spec(f, t0, m{"age", "psi", 0.3}).bytes(t), spec(f, t0.Add(windowLen), m{"age", "psi", 0.4}).bytes(t))
	r1 := k.startEvaluator(t, newStore(t, nil), func(c *kgo.Client) pollClient { return commitFailing{c} })
	waitFor(t, "both events applied", func() bool { st := stateOf(t, owner, rule); return st != nil && st.Last.Equal(t0.Add(windowLen)) })
	_ = r1.stop(t)
	if len(k.committed(t)) != 0 {
		t.Fatal("offsets committed during the simulated crash")
	}
	r2 := k.startEvaluator(t, newStore(t, nil), nil)
	waitFor(t, "redelivered and committed", func() bool { return k.allCommitted(t) })
	_ = r2.stop(t)
	if n := strings.Count(r2.logs.String(), `"stale":1`); n != 2 {
		t.Fatalf("redelivered events not stale no-ops (%d)", n)
	}
	if as := alertsOf(t, owner, rule); len(as) != 1 || as[0].Breaches != 2 || len(outboxOf(t, owner, f.tenant)) != 1 || len(auditOf(t, owner, f.tenant)) != 1 {
		t.Fatalf("duplicate effects after redelivery: %+v", as)
	}
}

// AE-22, AE-23: a crash before the database commit (the database is down
// and the process stops) leaves no effect and no committed offset; the
// restarted engine applies the event once. While the database is down the
// consumer retries with backoff and commits nothing.
func TestE2E_DatabaseOutageRetriesAndNothingCommitted(t *testing.T) {
	k := newKafka(t)
	owner := ownerPool(t, sharedDB())
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	k.produce(t, f.tenant, f.version, spec(f, t0, m{"age", "psi", 0.3}).bytes(t))
	// A real outage: the store's pool points at a port where no PostgreSQL
	// listens, so every transaction fails with a genuine dial error.
	u, p := appCreds()
	deadPool, err := pgxpool.New(context.Background(), strings.Replace(testDSN(u, p, sharedDB()), ":"+env("POSTGRES_PORT", "5432")+"/", ":1/", 1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(deadPool.Close)
	down := &flakyDB{processor: &store{pool: deadPool, audit: newEngineAudit(), timeout: 2 * time.Second, defaultWindow: time.Hour}}
	r1 := k.startEvaluator(t, down, nil)
	waitFor(t, "several retries", func() bool { return down.processCalls.Load() >= 4 })
	if len(k.committed(t)) != 0 || len(alertsOf(t, owner, rule)) != 0 {
		t.Fatal("committed or applied while the database was down")
	}
	if !strings.Contains(r1.logs.String(), `"stage":"evaluate"`) || !strings.Contains(r1.logs.String(), "connect") {
		t.Fatal("transient (dial) failures not logged")
	}
	if p != "" && strings.Contains(r1.logs.String(), p) {
		t.Fatal("database password logged")
	}
	_ = r1.stop(t) // crash before any database commit
	flaky := &flakyDB{processor: newStore(t, nil)}
	flaky.failProcess.Store(3)
	r2 := k.startEvaluator(t, flaky, nil)
	waitFor(t, "recovered and committed", func() bool { return k.allCommitted(t) })
	_ = r2.stop(t)
	if as := alertsOf(t, owner, rule); len(as) != 1 || flaky.processCalls.Load() != 4 {
		t.Fatalf("after recovery: alerts %d, calls %d", len(as), flaky.processCalls.Load())
	}
}

// AE-24, AE-27: invalid records are quarantined durably before their
// offset is committed; while the quarantine insert fails, nothing is
// committed; later valid records are processed.
func TestE2E_PoisonQuarantinedBeforeCommit(t *testing.T) {
	k := newKafka(t)
	owner := ownerPool(t, sharedDB())
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	nan := spec(f, t0, m{"age", "psi", 0}).proto()
	nan.Measurements[0].Value = -1 // outside the psi domain
	badTenant := spec(f, t0, m{"age", "psi", 0.3})
	badTenant.tenant = "x'; DROP TABLE alerts; --"
	k.produce(t, f.tenant, f.version, mustProto(t, nan), badTenant.bytes(t), spec(f, t0.Add(windowLen), m{"age", "psi", 0.3}).bytes(t))
	db := &flakyDB{processor: newStore(t, nil)}
	db.failQuarantine.Store(1 << 40)
	r1 := k.startEvaluator(t, db, nil)
	time.Sleep(time.Second)
	if len(k.committed(t)) != 0 || len(alertsOf(t, owner, rule)) != 0 {
		t.Fatal("offset committed although the quarantine insert never succeeded")
	}
	_ = r1.stop(t)
	r2 := k.startEvaluator(t, newStore(t, nil), nil)
	waitFor(t, "quarantined and committed", func() bool { return k.allCommitted(t) })
	_ = r2.stop(t)
	if q := quarantineRows(t, f.tenant); len(q) != 1 || !strings.Contains(q[0], "domain") {
		t.Fatalf("quarantine rows for the tenant = %v", q)
	}
	var n int
	_ = owner.QueryRow(context.Background(), `SELECT count(*) FROM alert_engine_quarantine WHERE reason = 'tenant_id is not a UUID'
		AND tenant_id = $2 AND record_sha256 = $1`, sha256hex(badTenant.bytes(t)), badTenant.tenant).Scan(&n)
	if n != 1 {
		t.Fatalf("malformed-tenant record quarantined %d times", n)
	}
	if len(alertsOf(t, owner, rule)) != 1 {
		t.Fatal("valid record after the poison not processed")
	}
	if !strings.Contains(r2.logs.String(), `"event":"record_quarantined"`) {
		t.Fatal("quarantine not logged")
	}
}

func sha256hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// AE-18: batch measurements are acknowledged without evaluation.
func TestE2E_BatchMeasurementsIgnored(t *testing.T) {
	k := newKafka(t)
	owner := ownerPool(t, sharedDB())
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	b := spec(f, t0, m{"age", "psi", 0.9})
	b.computedBy = "batch"
	k.produce(t, f.tenant, f.version, b.bytes(t))
	r := k.startEvaluator(t, newStore(t, nil), nil)
	waitFor(t, "committed", func() bool { return k.allCommitted(t) })
	_ = r.stop(t)
	if len(alertsOf(t, owner, rule)) != 0 || stateOf(t, owner, rule) != nil || !strings.Contains(r.logs.String(), `"event":"measurement_ignored"`) {
		t.Fatal("batch measurement evaluated")
	}
}

// AE-48: SIGTERM while an event is in flight: the in-flight transaction
// completes, its offset is committed, and the loop exits cleanly.
func TestE2E_GracefulShutdownFinishesInFlightEvent(t *testing.T) {
	k := newKafka(t)
	owner := ownerPool(t, sharedDB())
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	k.produce(t, f.tenant, f.version, spec(f, t0, m{"age", "psi", 0.3}).bytes(t), spec(f, t0.Add(windowLen), m{"age", "psi", 0.3}).bytes(t))
	db := &flakyDB{processor: newStore(t, nil), block: make(chan struct{}), entered: make(chan struct{}, 4)}
	r := k.startEvaluator(t, db, nil)
	<-db.entered
	r.cancel() // shutdown requested while the first event is in process
	r.cancel = nil
	close(db.block)
	select {
	case err := <-r.done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("did not stop")
	}
	st := stateOf(t, owner, rule)
	if st == nil || len(alertsOf(t, owner, rule)) != 1 {
		t.Fatal("in-flight event not completed")
	}
	c := k.committed(t)
	total := int64(0)
	for _, o := range c {
		total += o
	}
	if total < 1 {
		t.Fatalf("in-flight event's offset not committed: %v", c)
	}
	// Whatever was not done is redelivered and applied exactly once.
	r2 := k.startEvaluator(t, newStore(t, nil), nil)
	waitFor(t, "rest committed", func() bool { return k.allCommitted(t) })
	_ = r2.stop(t)
	if as := alertsOf(t, owner, rule); len(as) != 1 || as[0].Breaches != 2 {
		t.Fatalf("after restart: %+v", as)
	}
}

// AE-56 (engine side): a window split into chunks is evaluated completely,
// whatever the chunk order, and republished chunks are no-ops.
func TestE2E_ChunkedWindowEvaluatedOnce(t *testing.T) {
	k := newKafka(t)
	owner := ownerPool(t, sharedDB())
	f := newFixture(t, owner)
	var ms0, ms1 []m
	for i := 0; i < 1000; i++ {
		ms0 = append(ms0, m{"a" + strings.Repeat("0", 3) + string(rune('A'+i%26)) + strings.Repeat("z", i/26), "psi", 0.01})
	}
	for i := 0; i < 500; i++ {
		ms1 = append(ms1, m{"b" + string(rune('A'+i%26)) + strings.Repeat("z", i/26), "psi", 0.01})
	}
	ms0[999].value, ms1[0].value = 0.9, 0.9
	r0 := f.addRule(ruleSpec{feature: ms0[999].feature, threshold: 0.2, enabled: true})
	r1 := f.addRule(ruleSpec{feature: ms1[0].feature, threshold: 0.2, enabled: true})
	quiet := f.addRule(ruleSpec{feature: ms1[1].feature, threshold: 0.2, enabled: true})
	c0 := eventSpec{tenant: f.tenant, version: f.version, start: t0, chunk: 0, chunks: 2, ms: ms0}.bytes(t)
	c1 := eventSpec{tenant: f.tenant, version: f.version, start: t0, chunk: 1, chunks: 2, ms: ms1}.bytes(t)
	k.produce(t, f.tenant, f.version, c1, c0, c0, c1)
	r := k.startEvaluator(t, newStore(t, nil), nil)
	waitFor(t, "committed", func() bool { return k.allCommitted(t) })
	_ = r.stop(t)
	if len(alertsOf(t, owner, r0)) != 1 || len(alertsOf(t, owner, r1)) != 1 || len(alertsOf(t, owner, quiet)) != 0 {
		t.Fatal("chunked window not evaluated completely")
	}
	for _, id := range []string{r0, r1, quiet} {
		if st := stateOf(t, owner, id); st == nil || !st.Last.Equal(t0) {
			t.Fatalf("rule %s not evaluated for the window", id)
		}
	}
	if as := alertsOf(t, owner, r0); as[0].Breaches != 1 {
		t.Fatal("republished chunk counted twice")
	}
}

// AE-70 (engine side): windows delivered in order — including a
// republished earlier window — are all evaluated. The negative control
// shows why the stream worker's ordering gate is required: N delivered
// after N+1 is discarded as stale.
func TestE2E_OrderedWindowsAllEvaluated(t *testing.T) {
	k := newKafka(t)
	owner := ownerPool(t, sharedDB())
	f := newFixture(t, owner)
	g := newFixture(t, owner)
	rf := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	rg := g.addRule(ruleSpec{threshold: 0.2, enabled: true})
	k.produce(t, f.tenant, f.version, spec(f, t0, m{"age", "psi", 0.3}).bytes(t), spec(f, t0.Add(windowLen), m{"age", "psi", 0.4}).bytes(t),
		spec(f, t0, m{"age", "psi", 0.3}).bytes(t))
	k.produce(t, g.tenant, g.version, spec(g, t0.Add(windowLen), m{"age", "psi", 0.4}).bytes(t), spec(g, t0, m{"age", "psi", 0.3}).bytes(t))
	r := k.startEvaluator(t, newStore(t, nil), nil)
	waitFor(t, "committed", func() bool { return k.allCommitted(t) })
	_ = r.stop(t)
	if as := alertsOf(t, owner, rf); len(as) != 1 || as[0].Breaches != 2 || !as[0].First.Equal(t0) {
		t.Fatalf("in-order windows: %+v", as)
	}
	if as := alertsOf(t, owner, rg); len(as) != 1 || as[0].Breaches != 1 || !as[0].First.Equal(t0.Add(windowLen)) {
		t.Fatalf("negative control (out of order): %+v", as)
	}
}

// Supplementary (kfake, NOT evidence for AE-67): two engines in one group
// over the same records produce one effect per window.
func TestE2E_TwoEnginesOneGroupKfake(t *testing.T) {
	k := newKafka(t)
	owner := ownerPool(t, sharedDB())
	var rules []string
	var fx []*fixture
	for i := 0; i < 6; i++ {
		f := newFixture(t, owner)
		fx = append(fx, f)
		rules = append(rules, f.addRule(ruleSpec{threshold: 0.2, enabled: true}))
	}
	var wg sync.WaitGroup
	for _, f := range fx {
		wg.Add(1)
		go func(f *fixture) {
			defer wg.Done()
			var vals [][]byte
			for w := 0; w < 5; w++ {
				vals = append(vals, spec(f, t0.Add(time.Duration(w)*windowLen), m{"age", "psi", 0.3}).bytes(t))
			}
			k.produce(t, f.tenant, f.version, vals...)
		}(f)
	}
	wg.Wait()
	a := k.startEvaluator(t, newStore(t, nil), nil)
	b := k.startEvaluator(t, newStore(t, nil), nil)
	waitFor(t, "committed", func() bool { return k.allCommitted(t) })
	_ = a.stop(t)
	_ = b.stop(t)
	for _, r := range rules {
		if as := alertsOf(t, owner, r); len(as) != 1 || as[0].Breaches != 5 {
			t.Fatalf("rule %s: %+v", r, as)
		}
	}
}

// ---- evaluator loop with a fake client (no broker, no database) ----

type fakePoll struct {
	mu        sync.Mutex
	batches   []kgo.Fetches
	maxAsked  []int
	committed [][]int64
	allowed   int
}

func (f *fakePoll) PollRecords(ctx context.Context, max int) kgo.Fetches {
	f.mu.Lock()
	f.maxAsked = append(f.maxAsked, max)
	if len(f.batches) == 0 {
		f.mu.Unlock()
		<-ctx.Done()
		return nil
	}
	b := f.batches[0]
	f.batches = f.batches[1:]
	f.mu.Unlock()
	return b
}

func (f *fakePoll) CommitRecords(_ context.Context, rs ...*kgo.Record) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	var offs []int64
	for _, r := range rs {
		offs = append(offs, r.Offset)
	}
	f.committed = append(f.committed, offs)
	return nil
}

func (f *fakePoll) AllowRebalance() { f.mu.Lock(); f.allowed++; f.mu.Unlock() }

func fetchesOf(recs ...*kgo.Record) kgo.Fetches {
	return kgo.Fetches{{Topics: []kgo.FetchTopic{{Topic: MeasurementsTopic, Partitions: []kgo.FetchPartition{{Partition: 0, Records: recs}}}}}}
}

// scriptedDB succeeds, except that offsets in failForever always fail with
// a retryable error.
type scriptedDB struct {
	failForever map[int64]bool
	seen        []string
}

func (s *scriptedDB) process(_ context.Context, ev *measurementEvent) (processResult, error) {
	s.seen = append(s.seen, ev.WindowStart.Format(time.RFC3339))
	if s.failForever[ev.WindowStart.Unix()] {
		return processResult{}, errors.New("connection refused")
	}
	return processResult{}, nil
}

func (s *scriptedDB) quarantine(context.Context, string, int32, int64, string, []byte) error {
	return nil
}

// AE-22, AE-48, AE-49: the poll size is bounded by configuration; only done
// records are committed, in order; a record stuck in retry at shutdown is
// not committed and neither is anything after it.
func TestEvaluator_CommitsOnlyDoneRecordsAndBoundsPolls(t *testing.T) {
	recs := []*kgo.Record{}
	for i := 0; i < 4; i++ {
		v := eventSpec{tenant: tA, version: vA, start: t0.Add(time.Duration(i) * windowLen), ms: []m{{"age", "psi", 0.1}}}.bytes(t)
		recs = append(recs, &kgo.Record{Topic: MeasurementsTopic, Partition: 0, Offset: int64(i), Value: v})
	}
	db := &scriptedDB{failForever: map[int64]bool{t0.Add(2 * windowLen).Unix(): true}}
	fp := &fakePoll{batches: []kgo.Fetches{fetchesOf(recs...)}}
	ev := newEvaluator(db, newTestLogger(&logBuffer{}), config{MaxPollRecords: 7, KafkaOperationTimeout: time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	var attempts atomic.Int64
	ev.sleep = func(ctx context.Context, d time.Duration) error {
		if attempts.Add(1) == 3 {
			cancel() // SIGTERM while record 2 is being retried
		}
		return sleepCtx(ctx, time.Millisecond)
	}
	if err := ev.run(ctx, fp); err != nil {
		t.Fatal(err)
	}
	if len(fp.committed) != 1 || len(fp.committed[0]) != 2 || fp.committed[0][0] != 0 || fp.committed[0][1] != 1 {
		t.Fatalf("committed %v, want [[0 1]]", fp.committed)
	}
	if fp.maxAsked[0] != 7 || fp.allowed != 1 {
		t.Fatalf("poll max %v allowed %d", fp.maxAsked, fp.allowed)
	}
	if len(db.seen) != 2+3 || db.seen[len(db.seen)-1] != t0.Add(2*windowLen).Format(time.RFC3339) {
		t.Fatalf("processed %v (record 3 must not be attempted after the stuck record)", db.seen)
	}
}
