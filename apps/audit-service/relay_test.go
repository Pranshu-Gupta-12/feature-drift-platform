package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	"github.com/feature-drift-platform/packages/audit"

	eventsv1 "github.com/feature-drift-platform/apps/audit-service/gen/eventsv1"
)

func recordsFor(recs []*kgo.Record, eventID string) []*eventsv1.AuditEvent {
	var out []*eventsv1.AuditEvent
	for _, r := range recs {
		var ev eventsv1.AuditEvent
		if proto.Unmarshal(r.Value, &ev) == nil && ev.GetMetadata().GetEventId() == eventID {
			out = append(out, &ev)
		}
	}
	return out
}

// AUD-12 (G-2): one pass stores the object, publishes the event with every
// field, key = tenant_id and header trace_id, then marks the row.
// AUD-20: the stored object's SHA-256 equals the row digest and metadata.
func TestRelay_PublishesEvent(t *testing.T) {
	d := needDB(t)
	c, s3, logs := newCluster(t), newFakeS3(t), &logBuf{}
	cfg := testConfig(c, s3)
	r := newTestRelay(t, d, cfg, logs)
	tenant := seedTenant(t, d)
	id := produceOutbox(t, d, tenant, oidc(tenant, "user-sub-12"), "trace-aud12")
	before := readOutbox(t, d, id)

	if _, _, err := r.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	after := readOutbox(t, d, id)
	if !after.Published || after.Attempts != 0 || after.LastError != "" {
		t.Fatalf("outbox after pass: %+v", after)
	}
	key := objectKey(tenant, id, before.Occurred)
	obj, ok := s3.object(key)
	if !ok {
		t.Fatalf("no object at %s", key)
	}
	if string(obj.body) != string(before.Payload) || sha256Hex(obj.body) != before.SHA || obj.meta["sha256"] != before.SHA {
		t.Fatalf("object integrity: body=%s meta=%v sha=%s", obj.body, obj.meta, before.SHA)
	}

	recs := consumeAll(t, c, 1)
	var rec *kgo.Record
	for _, r := range recs {
		if len(recordsFor([]*kgo.Record{r}, id)) == 1 {
			rec = r
		}
	}
	if rec == nil {
		t.Fatal("event not on the topic")
	}
	if string(rec.Key) != tenant || len(rec.Headers) != 1 || rec.Headers[0].Key != "trace_id" || string(rec.Headers[0].Value) != "trace-aud12" {
		t.Fatalf("key/headers: %q %v", rec.Key, rec.Headers)
	}
	ev := recordsFor([]*kgo.Record{rec}, id)[0]
	md := ev.GetMetadata()
	if md.GetTenantId() != tenant || md.GetTraceId() != "trace-aud12" || !md.GetOccurredAt().AsTime().Equal(before.Occurred) ||
		ev.GetActorId() != "user-sub-12" || ev.GetActorType() != "oidc" || ev.GetAction() != "model.created" ||
		ev.GetResourceType() != "model" || ev.GetResourceId() == "" || ev.GetSummary() != "Model created" ||
		ev.GetPayloadRef() != key || ev.GetPayloadSha256() != before.SHA {
		t.Fatalf("event fields: %v", ev)
	}
	assertNoSecrets(t, logs.String())
}

// AUD-13 (G-2): a crash after the object PUT, or after the Kafka ack but
// before marking, leaves the row unpublished; the next pass delivers it.
// With the sink (AUD-17) the final store has exactly one record.
func TestRelay_CrashSafety(t *testing.T) {
	d := needDB(t)
	for _, stage := range []string{"after_put", "after_publish"} {
		t.Run(stage, func(t *testing.T) {
			c, s3, logs := newCluster(t), newFakeS3(t), &logBuf{}
			cfg := testConfig(c, s3)
			r := newTestRelay(t, d, cfg, logs)
			tenant := seedTenant(t, d)
			id := produceOutbox(t, d, tenant, oidc(tenant, "sub-13"), "")
			crashed := false
			hook := func(row outboxRow) error {
				if row.EventID == id && !crashed {
					crashed = true
					return errSimulatedCrash
				}
				return nil
			}
			if stage == "after_put" {
				r.afterPut = hook
			} else {
				r.afterPublish = hook
			}
			if _, _, err := r.pass(context.Background()); err != nil {
				t.Fatal(err)
			}
			if st := readOutbox(t, d, id); st.Published || st.Attempts != 0 {
				t.Fatalf("after crash: %+v", st)
			}
			if _, ok := s3.object(objectKey(tenant, id, readOutbox(t, d, id).Occurred)); !ok {
				t.Fatal("object should exist after a crash past the PUT")
			}
			if _, _, err := r.pass(context.Background()); err != nil {
				t.Fatal(err)
			}
			if st := readOutbox(t, d, id); !st.Published {
				t.Fatalf("not published on re-run: %+v", st)
			}
			if s3.puts() != 1 {
				t.Fatalf("object written %d times, want 1 (re-run must reuse the identical object)", s3.puts())
			}
			wantMsgs := 1
			if stage == "after_publish" {
				wantMsgs = 2 // at-least-once: published, crashed, published again
			}
			if n := len(recordsFor(consumeAll(t, c, wantMsgs), id)); n != wantMsgs {
				t.Fatalf("kafka messages = %d, want %d", n, wantMsgs)
			}
			s := newTestSink(t, d, cfg, logs)
			stop := runSink(t, cfg, s, nil)
			waitFor(t, "sink to consume", 10*time.Second, func() bool { return s.stored.Load()+s.duplicates.Load() == int64(wantMsgs) })
			stop()
			if n := len(pointersFor(t, d, id)); n != 1 {
				t.Fatalf("audit_log_pointers rows = %d, want 1", n)
			}
		})
	}
}

// AUD-14 (G-8): two relays draining one backlog concurrently store every
// event exactly once.
func TestRelay_Concurrency(t *testing.T) {
	d := needDB(t)
	c, s3, logs := newCluster(t), newFakeS3(t), &logBuf{}
	cfg := testConfig(c, s3)
	cfg.RelayBatchSize = 5
	r1, r2 := newTestRelay(t, d, cfg, logs), newTestRelay(t, d, cfg, logs)
	tenant := seedTenant(t, d)
	const n = 40
	ids := map[string]bool{}
	for i := 0; i < n; i++ {
		ids[produceOutbox(t, d, tenant, oidc(tenant, "sub-14"), "")] = true
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for _, r := range []*relay{r1, r2} {
		wg.Add(1)
		go func(r *relay) { defer wg.Done(); _ = r.run(ctx) }(r)
	}
	waitFor(t, "backlog to drain", 20*time.Second, func() bool {
		var left int
		_ = d.owner.QueryRow(context.Background(), `SELECT count(*) FROM audit_outbox WHERE tenant_id = $1::uuid AND published_at IS NULL`, tenant).Scan(&left)
		return left == 0
	})
	cancel()
	wg.Wait()

	recs := consumeAll(t, c, n)
	seen := map[string]int{}
	for _, rec := range recs {
		var ev eventsv1.AuditEvent
		if proto.Unmarshal(rec.Value, &ev) == nil && ids[ev.GetMetadata().GetEventId()] {
			seen[ev.GetMetadata().GetEventId()]++
		}
	}
	dups := 0
	for id := range ids {
		if seen[id] == 0 {
			t.Fatalf("event %s never published", id)
		}
		dups += seen[id] - 1
	}
	t.Logf("kafka messages for %d events: %d (duplicates: %d)", n, len(recs), dups)
	if s3.puts() != n {
		t.Fatalf("objects written %d times, want %d", s3.puts(), n)
	}
	s := newTestSink(t, d, cfg, logs)
	stop := runSink(t, cfg, s, nil)
	waitFor(t, "sink to store all", 15*time.Second, func() bool { return countPointersForTenant(t, d, tenant) == n })
	stop()
	if got := countPointersForTenant(t, d, tenant); got != n {
		t.Fatalf("pointers = %d, want %d", got, n)
	}
}

// AUD-15 (G-5): Kafka down, then up; object storage down, then up. The
// relay records the failure, keeps the rows, and drains after recovery.
func TestRelay_OutageTolerance(t *testing.T) {
	d := needDB(t)
	t.Run("kafka", func(t *testing.T) {
		c, s3, logs := newCluster(t), newFakeS3(t), &logBuf{}
		addr := c.ListenAddrs()[0]
		port := addr[strings.LastIndex(addr, ":")+1:]
		cfg := testConfig(c, s3)
		cfg.DeliveryTimeout = time.Second
		r := newTestRelay(t, d, cfg, logs)
		tenant := seedTenant(t, d)
		c.Close() // broker down
		ids := []string{produceOutbox(t, d, tenant, oidc(tenant, "s"), ""), produceOutbox(t, d, tenant, oidc(tenant, "s"), "")}
		_, failed, err := r.pass(context.Background())
		if err != nil || failed != 1 {
			t.Fatalf("pass during outage: failed=%d err=%v (one failure must end the pass)", failed, err)
		}
		st := readOutbox(t, d, ids[0])
		if st.Published || st.Attempts != 1 || !strings.HasPrefix(st.LastError, "kafka_produce:") {
			t.Fatalf("during outage: %+v", st)
		}
		p, err := strconv.Atoi(port)
		if err != nil {
			t.Fatal(err)
		}
		c2, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.Ports(p), kfake.SeedTopics(3, testTopic))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c2.Close)
		waitFor(t, "relay to drain after recovery", 20*time.Second, func() bool {
			_, _, _ = r.pass(context.Background())
			return readOutbox(t, d, ids[0]).Published && readOutbox(t, d, ids[1]).Published
		})
		if n := len(recordsFor(consumeAll(t, c2, 2), ids[0])) + len(recordsFor(consumeAll(t, c2, 2), ids[1])); n < 2 {
			t.Fatalf("events on the recovered broker = %d", n)
		}
		if st := readOutbox(t, d, ids[0]); st.LastError != "" {
			t.Fatalf("last_error not cleared: %q", st.LastError)
		}
		assertNoSecrets(t, logs.String())
	})
	t.Run("object_storage", func(t *testing.T) {
		c, s3, logs := newCluster(t), newFakeS3(t), &logBuf{}
		r := newTestRelay(t, d, testConfig(c, s3), logs)
		tenant := seedTenant(t, d)
		s3.setDown(true)
		id := produceOutbox(t, d, tenant, oidc(tenant, "s"), "")
		if _, failed, err := r.pass(context.Background()); err != nil || failed != 1 {
			t.Fatalf("pass during outage: failed=%d err=%v", failed, err)
		}
		if st := readOutbox(t, d, id); st.Published || st.Attempts != 1 || !strings.HasPrefix(st.LastError, "object_get:") {
			t.Fatalf("during outage: %+v", st)
		}
		if n := len(recordsFor(consumeAll(t, c, 0), id)); n != 0 {
			t.Fatal("event published although its object could not be stored")
		}
		s3.setDown(false)
		if _, _, err := r.pass(context.Background()); err != nil {
			t.Fatal(err)
		}
		if st := readOutbox(t, d, id); !st.Published {
			t.Fatalf("after recovery: %+v", st)
		}
		assertNoSecrets(t, logs.String())
	})
}

// AUD-21 (G-6): an existing object with different bytes is never
// overwritten; the row records the error and stays unpublished, and the
// relay continues with the next row.
func TestRelay_RefusesToOverwriteDifferentObject(t *testing.T) {
	d := needDB(t)
	c, s3, logs := newCluster(t), newFakeS3(t), &logBuf{}
	r := newTestRelay(t, d, testConfig(c, s3), logs)
	tenant := seedTenant(t, d)
	bad := produceOutbox(t, d, tenant, oidc(tenant, "s"), "")
	good := produceOutbox(t, d, tenant, oidc(tenant, "s"), "")
	key := objectKey(tenant, bad, readOutbox(t, d, bad).Occurred)
	tampered := []byte(`{"after":{"tampered":true}}`)
	s3.setObject(key, tampered)

	published, failed, err := r.pass(context.Background())
	if err != nil || published < 1 || failed != 1 {
		t.Fatalf("pass: published=%d failed=%d err=%v", published, failed, err)
	}
	st := readOutbox(t, d, bad)
	if st.Published || !st.Quarantined || st.Attempts != 1 || !strings.HasPrefix(st.LastError, "object_verify:") {
		t.Fatalf("tampered row: %+v", st)
	}
	// Quarantined: kept as evidence and never retried by later passes.
	for i := 0; i < 3; i++ {
		if _, _, err := r.pass(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if st := readOutbox(t, d, bad); st.Attempts != 1 || !st.Quarantined || st.Published {
		t.Fatalf("quarantined row retried: %+v", st)
	}
	if !strings.Contains(logs.String(), "QUARANTINED") {
		t.Fatalf("logs: %s", logs.String())
	}
	if o, _ := s3.object(key); string(o.body) != string(tampered) {
		t.Fatal("existing object was overwritten")
	}
	if !readOutbox(t, d, good).Published {
		t.Fatal("a row-specific failure blocked the next row")
	}
	if n := len(recordsFor(consumeAll(t, c, 1), bad)); n != 0 {
		t.Fatal("tampered event was published")
	}
}

// Outbox payload not matching its own digest (row tampered in the
// database) is refused as well.
func TestRelay_RefusesCorruptOutboxRow(t *testing.T) {
	d := needDB(t)
	c, s3, logs := newCluster(t), newFakeS3(t), &logBuf{}
	r := newTestRelay(t, d, testConfig(c, s3), logs)
	tenant := seedTenant(t, d)
	id := produceOutbox(t, d, tenant, oidc(tenant, "s"), "")
	if _, err := d.owner.Exec(context.Background(), `UPDATE audit_outbox SET payload = convert_to('{"after":{"x":1}}', 'UTF8') WHERE event_id = $1::uuid`, id); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := readOutbox(t, d, id); st.Published || !st.Quarantined || !strings.HasPrefix(st.LastError, "verify:") || s3.puts() != 0 {
		t.Fatalf("corrupt row: %+v puts=%d", st, s3.puts())
	}
}

// AUD-28 (G-5): with Kafka, object storage and the audit service all
// unavailable, producing transactions still commit and the outbox grows.
func TestProducerAvailability(t *testing.T) {
	d := needDB(t)
	tenant := seedTenant(t, d)
	for i := 0; i < 5; i++ {
		produceOutbox(t, d, tenant, audit.Principal{TenantID: tenant, Subject: "key-1", AuthMethod: "api_key"}, "")
	}
	var n int
	if err := d.owner.QueryRow(context.Background(), `SELECT count(*) FROM audit_outbox WHERE tenant_id = $1::uuid AND published_at IS NULL`, tenant).Scan(&n); err != nil || n != 5 {
		t.Fatalf("unpublished rows = %d (%v)", n, err)
	}
}

// selectivePublisher wraps a Publisher and fails every publish of one
// event id with err.
type selectivePublisher struct {
	inner   Publisher
	eventID string
	err     error
	calls   atomic.Int64
}

func (p *selectivePublisher) Publish(ctx context.Context, key, value []byte, headers map[string]string) error {
	var ev eventsv1.AuditEvent
	if proto.Unmarshal(value, &ev) == nil && ev.GetMetadata().GetEventId() == p.eventID {
		p.calls.Add(1)
		return p.err
	}
	return p.inner.Publish(ctx, key, value, headers)
}

// Remediation D: a row that keeps failing for a transient reason (here: a
// produce error the relay cannot classify as permanent) moves behind newer
// rows — ordered by (attempts, seq) — so it can never starve them, and it
// is retried, not quarantined, because the failure may clear.
func TestRelay_RepeatedTransientFailureDoesNotStarveOthers(t *testing.T) {
	d := needDB(t)
	c, s3, logs := newCluster(t), newFakeS3(t), &logBuf{}
	r := newTestRelay(t, d, testConfig(c, s3), logs)
	tenant := seedTenant(t, d)
	poisoned := produceOutbox(t, d, tenant, oidc(tenant, "s"), "") // oldest row
	var others []string
	for i := 0; i < 3; i++ {
		others = append(others, produceOutbox(t, d, tenant, oidc(tenant, "s"), ""))
	}
	sp := &selectivePublisher{inner: r.pub, eventID: poisoned, err: errors.New("simulated broker timeout")}
	r.pub = sp
	for i := 0; i < 4; i++ {
		if _, _, err := r.pass(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range others {
		if !readOutbox(t, d, id).Published {
			t.Fatalf("event %s starved behind a failing row", id)
		}
	}
	st := readOutbox(t, d, poisoned)
	if st.Published || st.Quarantined || st.Attempts < 2 || !strings.HasPrefix(st.LastError, "kafka_produce:") {
		t.Fatalf("poisoned row: %+v", st)
	}
	// When the cause clears, it is delivered.
	sp.err = nil
	r.pub = sp.inner
	if _, _, err := r.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := readOutbox(t, d, poisoned); !st.Published || st.LastError != "" {
		t.Fatalf("after recovery: %+v", st)
	}
}

// Remediation D: a broker rejection of the record itself (too large) is
// permanent: the row is quarantined immediately with durable evidence and
// the same pass continues with the next rows.
func TestRelay_PermanentProduceErrorQuarantined(t *testing.T) {
	d := needDB(t)
	c, s3, logs := newCluster(t), newFakeS3(t), &logBuf{}
	r := newTestRelay(t, d, testConfig(c, s3), logs)
	tenant := seedTenant(t, d)
	bad := produceOutbox(t, d, tenant, oidc(tenant, "s"), "")
	good := produceOutbox(t, d, tenant, oidc(tenant, "s"), "")
	r.pub = &selectivePublisher{inner: r.pub, eventID: bad, err: fmt.Errorf("produce: %w", kerr.MessageTooLarge)}
	published, failed, err := r.pass(context.Background())
	if err != nil || published != 1 || failed != 1 {
		t.Fatalf("pass: published=%d failed=%d err=%v", published, failed, err)
	}
	st := readOutbox(t, d, bad)
	if st.Published || !st.Quarantined || st.Attempts != 1 || !strings.Contains(st.LastError, "broker rejected the record") {
		t.Fatalf("rejected row: %+v", st)
	}
	if !readOutbox(t, d, good).Published {
		t.Fatal("next row not delivered in the same pass")
	}
	assertNoSecrets(t, logs.String())
}
