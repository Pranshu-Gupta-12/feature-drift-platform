package main

// Integration tests: the REAL worker run loop, REAL franz-go consumer
// group ("archive") and REAL AWS SDK v2 S3 client, against SIMULATED
// infrastructure:
//
//   - Kafka: kfake, franz-go's in-process Kafka wire-protocol server
//     (consumer groups, offset commit/fetch). NOT a real Apache Kafka
//     broker.
//   - Object storage: the in-process S3 REST fake in helpers_test.go.
//     NOT real MinIO / S3 (no SigV4 verification).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/feature-drift-platform/workers/archival-worker/gen/eventsv1"
)

type itEnv struct {
	cluster *kfake.Cluster
	s3      *fakeS3
	cfg     config
}

func newITEnv(t *testing.T) *itEnv {
	t.Helper()
	c, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(6, PredictionsRawTopic))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	f := newFakeS3(t)
	cfg := fakeS3Config(f)
	cfg.KafkaBootstrapServers = c.ListenAddrs()
	cfg.FlushInterval = time.Hour // size/shutdown-driven unless a test overrides
	if _, err := newS3Store(cfg, nil, 1).EnsureBucket(context.Background()); err != nil {
		t.Fatal(err)
	}
	return &itEnv{cluster: c, s3: f, cfg: cfg}
}

// produce mirrors apps/ingestion-service (Task 12): value = serialized
// PredictionEvent, key = hex SHA-256 of "tenant_id:model_id", murmur2
// key partitioner, acks=all.
func (e *itEnv) produce(t *testing.T, evs ...*eventsv1.PredictionEvent) {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(e.cluster.ListenAddrs()...), kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, ev := range evs {
		sum := sha256.Sum256([]byte(ev.Metadata.TenantId + ":" + ev.ModelId))
		r := &kgo.Record{Topic: PredictionsRawTopic, Key: []byte(hex.EncodeToString(sum[:])), Value: mustMarshal(t, ev)}
		if err := cl.ProduceSync(ctx, r).FirstErr(); err != nil {
			t.Fatal(err)
		}
	}
}

func (e *itEnv) produceRaw(t *testing.T, key string, value []byte) {
	t.Helper()
	cl, _ := kgo.NewClient(kgo.SeedBrokers(e.cluster.ListenAddrs()...), kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)))
	defer cl.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := cl.ProduceSync(ctx, &kgo.Record{Topic: PredictionsRawTopic, Key: []byte(key), Value: value}).FirstErr(); err != nil {
		t.Fatal(err)
	}
}

type runningWorker struct {
	cancel context.CancelFunc
	done   chan error
	w      *worker
}

// start wires the worker exactly as main.go does (minus signals).
func (e *itEnv) start(t *testing.T, cfg config) *runningWorker {
	t.Helper()
	store := newS3Store(cfg, nil, 1)
	w := newWorker(cfg, store, nil)
	cl, err := newConsumerClient(cfg, w)
	if err != nil {
		t.Fatal(err)
	}
	w.committer = &kgoCommitter{cl: cl, topic: PredictionsRawTopic}
	ctx, cancel := context.WithCancel(context.Background())
	rw := &runningWorker{cancel: cancel, done: make(chan error, 1), w: w}
	go func() {
		err := w.run(ctx, cl)
		cl.Close()
		rw.done <- err
	}()
	return rw
}

func (rw *runningWorker) stop(t *testing.T) error {
	t.Helper()
	rw.cancel()
	select {
	case err := <-rw.done:
		return err
	case <-time.After(45 * time.Second):
		t.Fatal("worker did not stop within 45s")
		return nil
	}
}

func (e *itEnv) committed(t *testing.T) map[int32]int64 {
	t.Helper()
	cl, _ := kgo.NewClient(kgo.SeedBrokers(e.cluster.ListenAddrs()...))
	defer cl.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resps, err := kadm.NewClient(cl).FetchOffsets(ctx, ConsumerGroup)
	if err != nil {
		return nil
	}
	out := map[int32]int64{}
	resps.Each(func(o kadm.OffsetResponse) {
		if o.Err == nil && o.Topic == PredictionsRawTopic && o.At >= 0 {
			out[o.Partition] = o.At
		}
	})
	return out
}

func (e *itEnv) endOffsets(t *testing.T) map[int32]int64 {
	t.Helper()
	cl, _ := kgo.NewClient(kgo.SeedBrokers(e.cluster.ListenAddrs()...))
	defer cl.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ends, err := kadm.NewClient(cl).ListEndOffsets(ctx, PredictionsRawTopic)
	if err != nil {
		t.Fatal(err)
	}
	out := map[int32]int64{}
	ends.Each(func(o kadm.ListedOffset) {
		if o.Offset > 0 {
			out[o.Partition] = o.Offset
		}
	})
	return out
}

func (e *itEnv) waitCommittedTo(t *testing.T, want map[int32]int64, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		got := e.committed(t)
		ok := true
		for p, o := range want {
			if got[p] != o {
				ok = false
			}
		}
		if ok {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("committed offsets %v never reached %v within %s", e.committed(t), want, within)
}

func (e *itEnv) archivedEvents(t *testing.T) (map[string]*eventsv1.PredictionEvent, map[string]int) {
	t.Helper()
	events := map[string]*eventsv1.PredictionEvent{}
	counts := map[string]int{}
	for key, body := range e.s3.objects(e.cfg.Bucket) {
		for _, r := range readObject(t, body) {
			if !strings.HasPrefix(key, fmt.Sprintf("tenant_id=%s/date=%s/", r.TenantID, r.OccurredAt.UTC().Format("2006-01-02"))) {
				t.Fatalf("event %s (tenant %s) stored under %s", r.EventID, r.TenantID, key)
			}
			ev, err := rowToEvent(r)
			if err != nil {
				t.Fatal(err)
			}
			events[r.EventID] = ev
			counts[r.EventID]++
		}
	}
	return events, counts
}

func eventsFor(tenant string, n int, start time.Time, prefix string) []*eventsv1.PredictionEvent {
	var out []*eventsv1.PredictionEvent
	for i := 0; i < n; i++ {
		ev := fullEvent(tenant, start.Add(time.Duration(i)*time.Minute), fmt.Sprintf("%s-%d", prefix, i))
		if i%2 == 1 {
			ev.GroundTruth = nil
		}
		out = append(out, ev)
	}
	return out
}

func TestIntegration_EndToEndArchival(t *testing.T) {
	e := newITEnv(t)
	sent := append(eventsFor(tenantA, 5, day1, "a"), eventsFor(tenantB, 3, day1, "b")...)
	e.produce(t, sent...)
	ends := e.endOffsets(t)

	cfg := e.cfg
	cfg.FlushMaxEvents = 1000
	cfg.FlushInterval = 300 * time.Millisecond // time-based flush drives this test
	rw := e.start(t, cfg)
	e.waitCommittedTo(t, ends, 20*time.Second)
	if err := rw.stop(t); err != nil {
		t.Fatalf("clean shutdown returned %v", err)
	}

	got, counts := e.archivedEvents(t)
	if len(got) != len(sent) {
		t.Fatalf("archived %d events, want %d", len(got), len(sent))
	}
	for _, ev := range sent {
		a, ok := got[ev.Metadata.EventId]
		if !ok || !proto.Equal(a, ev) {
			t.Fatalf("event %s missing or altered after archival", ev.Metadata.EventId)
		}
		if counts[ev.Metadata.EventId] != 1 {
			t.Fatalf("event %s archived %d times", ev.Metadata.EventId, counts[ev.Metadata.EventId])
		}
	}
	tenantsPerObject := map[string]map[string]bool{}
	for key, body := range e.s3.objects(cfg.Bucket) {
		tenantsPerObject[key] = map[string]bool{}
		for _, r := range readObject(t, body) {
			tenantsPerObject[key][r.TenantID] = true
		}
		if len(tenantsPerObject[key]) != 1 {
			t.Fatalf("object %s mixes tenants %v", key, tenantsPerObject[key])
		}
	}
}

func TestIntegration_RestartDoesNotReprocess_ReplayIsDeterministic(t *testing.T) {
	e := newITEnv(t)
	// 4 events per tenant, FlushMaxEvents=4 → exactly one size-flushed
	// object per tenant buffer, so batching is identical on replay.
	e.produce(t, append(eventsFor(tenantA, 4, day1, "a"), eventsFor(tenantB, 4, day1, "b")...)...)
	ends := e.endOffsets(t)
	cfg := e.cfg
	cfg.FlushMaxEvents = 4

	rw := e.start(t, cfg)
	e.waitCommittedTo(t, ends, 20*time.Second)
	if err := rw.stop(t); err != nil {
		t.Fatal(err)
	}
	firstKeys := keySet(e.s3.objects(cfg.Bucket))
	if len(firstKeys) != 2 {
		t.Fatalf("objects = %v, want 2", firstKeys)
	}

	// Restart: everything is committed, so nothing is re-archived.
	putsBefore := e.s3.puts()
	rw = e.start(t, cfg)
	time.Sleep(2 * time.Second)
	if err := rw.stop(t); err != nil {
		t.Fatal(err)
	}
	if e.s3.puts() != putsBefore {
		t.Fatalf("restart re-uploaded already-committed records (%d new PUTs)", e.s3.puts()-putsBefore)
	}

	// Replay: rewind the group to the start (as an operator would) and
	// re-run. Same records, same archival units → same object keys.
	cl, _ := kgo.NewClient(kgo.SeedBrokers(e.cluster.ListenAddrs()...))
	var rewind kadm.Offsets
	for p := range ends {
		rewind.Add(kadm.Offset{Topic: PredictionsRawTopic, Partition: p, At: 0, LeaderEpoch: -1})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if _, err := kadm.NewClient(cl).CommitOffsets(ctx, ConsumerGroup, rewind); err != nil {
		t.Fatal(err)
	}
	cancel()
	cl.Close()
	rw = e.start(t, cfg)
	e.waitCommittedTo(t, ends, 20*time.Second)
	if err := rw.stop(t); err != nil {
		t.Fatal(err)
	}
	if e.s3.puts() != putsBefore+2 {
		t.Fatalf("replay uploads = %d, want 2 (one per archival unit)", e.s3.puts()-putsBefore)
	}
	replayKeys := keySet(e.s3.objects(cfg.Bucket))
	if fmt.Sprint(replayKeys) != fmt.Sprint(firstKeys) {
		t.Fatalf("replay produced different objects:\n first %v\nreplay %v", firstKeys, replayKeys)
	}
	_, counts := e.archivedEvents(t)
	for id, n := range counts {
		if n != 1 {
			t.Fatalf("event %s appears %d times after replay (deterministic keys should overwrite)", id, n)
		}
	}
}

func keySet(m map[string][]byte) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	sortStrings(ks)
	return ks
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func TestIntegration_UndecodableRecordStopsWorkerWithoutCommittingIt(t *testing.T) {
	e := newITEnv(t)
	good := eventsFor(tenantA, 2, day1, "a")
	e.produce(t, good...)
	sum := sha256.Sum256([]byte(tenantA + ":" + modelA))
	key := hex.EncodeToString(sum[:]) // same partition as tenant A's events
	e.produceRaw(t, key, []byte{0xff, 0xff, 0xff, 0xff, 0x0f})
	e.produce(t, eventsFor(tenantA, 1, day1, "after")...)
	ends := e.endOffsets(t)
	var part int32 = -1
	for p, o := range ends {
		if o == 4 {
			part = p
		}
	}
	if part < 0 {
		t.Fatalf("expected one partition with 4 records, ends=%v", ends)
	}

	cfg := e.cfg
	cfg.FlushMaxEvents = 1000
	rw := e.start(t, cfg)
	var err error
	select {
	case err = <-rw.done:
	case <-time.After(20 * time.Second):
		rw.cancel()
		t.Fatal("worker did not stop on the undecodable record")
	}
	var ire *invalidRecordError
	if !errors.As(err, &ire) || ire.Offset != 2 || ire.Partition != part {
		t.Fatalf("err = %v, want invalidRecordError at partition %d offset 2", err, part)
	}
	if got := e.committed(t)[part]; got != 2 {
		t.Fatalf("committed = %d, want 2 (records before the bad one archived; bad one NOT committed)", got)
	}
	got, _ := e.archivedEvents(t)
	if len(got) != 2 || got["a-0"] == nil || got["a-1"] == nil {
		t.Fatalf("archived = %v", keysOf(got))
	}
}

func keysOf(m map[string]*eventsv1.PredictionEvent) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

func TestIntegration_StorageOutageRecovers_CommitsOnlyAfterUpload(t *testing.T) {
	e := newITEnv(t)
	e.produce(t, eventsFor(tenantA, 2, day1, "a")...)
	ends := e.endOffsets(t)
	e.s3.mu.Lock()
	e.s3.failPuts = 2 // the next 2 uploads fail (SDK retries disabled in tests)
	e.s3.mu.Unlock()

	cfg := e.cfg
	cfg.FlushMaxEvents = 2
	rw := e.start(t, cfg)
	// While uploads are failing nothing may be committed.
	time.Sleep(300 * time.Millisecond)
	for p := range ends {
		if o := e.committed(t)[p]; o != 0 {
			t.Fatalf("committed %d during storage outage", o)
		}
	}
	e.waitCommittedTo(t, ends, 20*time.Second)
	if err := rw.stop(t); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.archivedEvents(t); len(got) != 2 {
		t.Fatalf("archived %d events after recovery", len(got))
	}
}

func TestIntegration_KafkaUnreachableFailsWithinBound(t *testing.T) {
	cfg := config{KafkaBootstrapServers: []string{"127.0.0.1:1"}, FlushMaxEvents: 1, FlushInterval: time.Second, KafkaOperationTimeout: time.Second, UploadTimeout: time.Second}
	w := newWorker(cfg, newMemStore(), &memCommitter{})
	cl, err := newConsumerClient(cfg, w)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), cfg.KafkaOperationTimeout)
	defer cancel()
	if err := cl.Ping(ctx); err == nil {
		t.Fatal("expected ping failure")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("unreachable Kafka was not detected within the operation timeout")
	}
}
