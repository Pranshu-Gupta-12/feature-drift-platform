package main

// Relay tests (NS-33–NS-38, OD-15 topic handling): the relay runs as the
// test relay role (0020's fddp_notification_relay grants, renamed);
// kfake or a fake producer stands in for the broker (NOT a real broker).

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/feature-drift-platform/apps/notification-service/gen/eventsv1"
	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

type fakeProducer struct {
	mu   sync.Mutex
	recs []*kgo.Record
	err  error
}

func (p *fakeProducer) Produce(_ context.Context, rec *kgo.Record) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	p.recs = append(p.recs, rec)
	return nil
}

func (p *fakeProducer) setErr(err error) { p.mu.Lock(); p.err = err; p.mu.Unlock() }

func (p *fakeProducer) produced() []*kgo.Record {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*kgo.Record(nil), p.recs...)
}

type relayEnv struct {
	owner, relay *pgxpool.Pool
	f            *fixture
	keys         *delivery.Keyring
	logs         *logBuffer
	channel      string
	alert        string
}

func newRelayEnv(t *testing.T) *relayEnv {
	t.Helper()
	e := &relayEnv{owner: ownerPool(t), relay: relayPoolT(t), logs: &logBuffer{}}
	e.f = newFixture(t, e.owner)
	e.keys, _ = testKeyring(t)
	e.channel, _ = e.f.channel(e.keys, typeWebhook, "https://hooks.example.com/r", true, false)
	e.alert = e.f.alert()
	// Earlier tests' rows in the shared package database are published so
	// a relay pass sees only this test's rows.
	mustExec(t, e.owner, `UPDATE notification_outbox SET published_at = now() WHERE published_at IS NULL AND quarantined_at IS NULL`)
	return e
}

// row inserts one dispatch and its outbox row for attempt (available at
// now + offset); returns notification id, event id and seq.
func (e *relayEnv) row(t *testing.T, attempt int, offset time.Duration) (nid, eid string, seq int64) {
	t.Helper()
	nid = delivery.NotificationID(uuid4(), e.channel)
	mustExec(t, e.owner, `INSERT INTO notification_dispatches (id, tenant_id, alert_id, alert_event_id, notification_channel_id, channel_type, alert_snapshot)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, 'webhook', '{}'::jsonb)`, nid, e.f.tenant, e.alert, uuid4(), e.channel)
	eid, seq = e.outbox(t, nid, attempt, offset, nil)
	return nid, eid, seq
}

func (e *relayEnv) outbox(t *testing.T, nid string, attempt int, offset time.Duration, payload []byte) (string, int64) {
	t.Helper()
	eid, p, err := dispatchPayload(e.f.tenant, "trace-relay", nid, e.alert, e.channel, typeWebhook, attempt, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if payload != nil {
		p = payload
	}
	var seq int64
	if err := e.owner.QueryRow(context.Background(), `INSERT INTO notification_outbox (event_id, tenant_id, notification_id, attempt_number, payload, available_at)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, now() + $6::interval) RETURNING seq`, eid, e.f.tenant, nid, attempt, p,
		offset.String()).Scan(&seq); err != nil {
		t.Fatalf("outbox: %s", errorClass(err))
	}
	return eid, seq
}

func (e *relayEnv) newRelay(p producer) *relay {
	return &relay{db: e.relay, prod: p, log: newTestLogger(e.logs), interval: 10 * time.Millisecond, timeout: 2 * time.Second,
		dbTO: 5 * time.Second, maxIdle: 50 * time.Millisecond}
}

type outboxState struct {
	published, quarantined bool
	attempts               int
	lastError              string
}

func (e *relayEnv) state(t *testing.T, seq int64) outboxState {
	t.Helper()
	var s outboxState
	if err := e.owner.QueryRow(context.Background(), `SELECT published_at IS NOT NULL, quarantined_at IS NOT NULL, attempts, coalesce(last_error, '')
		FROM notification_outbox WHERE seq = $1`, seq).Scan(&s.published, &s.quarantined, &s.attempts, &s.lastError); err != nil {
		t.Fatal(err)
	}
	return s
}

// NS-33: due rows are published in (available_at, seq) order with the §7.3
// key; the producer requires acks=all; the stored bytes are published to
// notifications.dispatch (kfake).
func TestNS33_RelayOrderKeyAcks(t *testing.T) {
	e := newRelayEnv(t)
	_, e1, _ := e.row(t, 1, -3*time.Second)
	_, e2, _ := e.row(t, 1, -1*time.Second)
	_, e3, _ := e.row(t, 1, -2*time.Second)
	fp := &fakeProducer{}
	if _, _, err := e.newRelay(fp).pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := fp.produced()
	if len(got) != 3 {
		t.Fatalf("produced %d", len(got))
	}
	want := []string{e1, e3, e2}
	for i, r := range got {
		var ev eventsv1.NotificationDispatchEvent
		_ = proto.Unmarshal(r.Value, &ev)
		if ev.GetMetadata().GetEventId() != want[i] {
			t.Fatalf("position %d: %s, want %s (order by available_at, seq)", i, ev.GetMetadata().GetEventId(), want[i])
		}
		if string(r.Key) != string(delivery.DispatchRecordKey(e.f.tenant, e.channel)) || r.Topic != DispatchTopic {
			t.Fatal("record key or topic wrong")
		}
		if len(r.Headers) != 1 || r.Headers[0].Key != "trace_id" || string(r.Headers[0].Value) != "trace-relay" {
			t.Fatal("trace header missing")
		}
	}
	// kfake: the real client, topic creation and the published bytes.
	mustExec(t, e.owner, `UPDATE notification_outbox SET published_at = NULL WHERE event_id = $1::uuid`, e1)
	k := newKafka(t)
	cfg := config{KafkaBootstrapServers: k.addrs, KafkaOperationTimeout: 5 * time.Second}
	prod, err := newProducerClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer prod.Close()
	if acks := prod.OptValue(kgo.RequiredAcks); acks != kgo.AllISRAcks() {
		t.Fatalf("producer acks = %v, want all", acks)
	}
	created, err := ensureDispatchTopic(context.Background(), prod, newTestLogger(e.logs), 6, 1)
	if err != nil || !created {
		t.Fatalf("topic creation: %v %v", created, err)
	}
	if _, _, err := e.newRelay(kgoProducer{cl: prod}).pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	cons := k.client(t, kgo.ConsumeTopics(DispatchTopic), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fs := cons.PollFetches(ctx)
	var n int
	fs.EachRecord(func(r *kgo.Record) {
		n++
		var ev eventsv1.NotificationDispatchEvent
		if proto.Unmarshal(r.Value, &ev) != nil || ev.GetMetadata().GetEventId() != e1 {
			t.Errorf("unexpected record on %s", DispatchTopic)
		}
	})
	if n != 1 {
		t.Fatalf("kfake records: %d", n)
	}
}

// NS-34: rows with available_at in the future are not published early.
func TestNS34_RelayRespectsAvailableAt(t *testing.T) {
	e := newRelayEnv(t)
	_, eid, seq := e.row(t, 2, time.Hour)
	fp := &fakeProducer{}
	rl := e.newRelay(fp)
	if _, _, err := rl.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fp.produced()) != 0 || e.state(t, seq).published {
		t.Fatal("future row published early")
	}
	mustExec(t, e.owner, `UPDATE notification_outbox SET available_at = now() - interval '1 second' WHERE event_id = $1::uuid`, eid)
	_, _, _ = rl.pass(context.Background())
	if len(fp.produced()) != 1 || !e.state(t, seq).published {
		t.Fatal("due row not published")
	}
}

// NS-35: broker outage → retries; nothing marked published; drains after
// recovery (relay loop).
func TestNS35_RelayBrokerOutage(t *testing.T) {
	e := newRelayEnv(t)
	var seqs []int64
	for i := 0; i < 3; i++ {
		_, _, s := e.row(t, 1, -time.Second)
		seqs = append(seqs, s)
	}
	fp := &fakeProducer{}
	fp.setErr(kerr.NotEnoughReplicas)
	rl := e.newRelay(fp)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- rl.run(ctx) }()
	waitFor(t, "retries", func() bool { return e.state(t, seqs[0]).attempts >= 3 })
	for _, s := range seqs {
		if st := e.state(t, s); st.published || st.quarantined {
			t.Fatal("row published or quarantined during the outage")
		}
	}
	if st := e.state(t, seqs[1]); st.attempts != 0 {
		t.Fatalf("rows behind the failing row must wait (attempts=%d)", st.attempts)
	}
	if e.state(t, seqs[0]).lastError != "transient: produce failed" {
		t.Fatalf("last_error %q", e.state(t, seqs[0]).lastError)
	}
	fp.setErr(nil)
	waitFor(t, "drain", func() bool {
		for _, s := range seqs {
			if !e.state(t, s).published {
				return false
			}
		}
		return true
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(fp.produced()) != 3 {
		t.Fatalf("published %d", len(fp.produced()))
	}
}

// NS-35 (kfake): the broker refuses every produce (the connection is
// closed) → the relay retries, nothing is marked published; after recovery
// every row drains exactly once.
func TestNS35_RelayBrokerOutageKfake(t *testing.T) {
	e := newRelayEnv(t)
	var seqs []int64
	for i := 0; i < 3; i++ {
		_, _, s := e.row(t, 1, -time.Second)
		seqs = append(seqs, s)
	}
	k := newKafka(t, DispatchTopic)
	var down atomic.Bool
	down.Store(true)
	k.cluster.ControlKey(kmsg.Produce.Int16(), func(kmsg.Request) (kmsg.Response, error, bool) {
		k.cluster.KeepControl()
		if down.Load() {
			return nil, errors.New("simulated broker outage"), true
		}
		return nil, nil, false
	})
	prod, err := newProducerClient(config{KafkaBootstrapServers: k.addrs, KafkaOperationTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer prod.Close()
	rl := e.newRelay(kgoProducer{cl: prod})
	rl.timeout = time.Second
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- rl.run(ctx) }()
	waitFor(t, "relay retrying", func() bool { return e.state(t, seqs[0]).attempts >= 2 })
	for _, s := range seqs {
		if e.state(t, s).published {
			t.Fatal("published during the outage")
		}
	}
	down.Store(false)
	waitFor(t, "drained", func() bool {
		for _, s := range seqs {
			if !e.state(t, s).published {
				return false
			}
		}
		return true
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	cons := k.client(t, kgo.ConsumeTopics(DispatchTopic), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	seen := map[string]int{}
	deadline := time.Now().Add(10 * time.Second)
	for len(seen) < 3 && time.Now().Before(deadline) {
		pctx, pcancel := context.WithTimeout(context.Background(), 2*time.Second)
		cons.PollFetches(pctx).EachRecord(func(r *kgo.Record) {
			var ev eventsv1.NotificationDispatchEvent
			_ = proto.Unmarshal(r.Value, &ev)
			seen[ev.GetMetadata().GetEventId()]++
		})
		pcancel()
	}
	if len(seen) != 3 {
		t.Fatalf("drained records: %v", seen)
	}
}

// NS-36: the event id is stable across relay retries (a crash between the
// broker ack and Tx L2 re-publishes the same id) and differs per attempt.
func TestNS36_StableEventID(t *testing.T) {
	e := newRelayEnv(t)
	nid, eid, seq := e.row(t, 1, -time.Second)
	fp := &fakeProducer{}
	rl := e.newRelay(fp)
	rl.crashAfterProduce = func() error { return errors.New("simulated crash") }
	_, _, _ = rl.pass(context.Background())
	if e.state(t, seq).published {
		t.Fatal("crashed relay marked the row")
	}
	rl.crashAfterProduce = nil
	_, _, _ = rl.pass(context.Background())
	got := fp.produced()
	if len(got) != 2 {
		t.Fatalf("published %d", len(got))
	}
	for _, r := range got {
		var ev eventsv1.NotificationDispatchEvent
		_ = proto.Unmarshal(r.Value, &ev)
		if ev.GetMetadata().GetEventId() != eid {
			t.Fatal("event id changed across relay retries")
		}
	}
	if delivery.DispatchEventID(nid, 1) != eid || delivery.DispatchEventID(nid, 2) == eid {
		t.Fatal("event id must be UUIDv5(notification_id, attempt) and differ per attempt")
	}
}

// NS-38: a permanently invalid outbox row is quarantined in place per D15,
// not retried forever; the rows behind it are published.
func TestNS38_RelayQuarantinesInvalidRow(t *testing.T) {
	e := newRelayEnv(t)
	nid, _, _ := e.row(t, 1, -3*time.Second)
	_, badSeq := e.outbox(t, nid, 2, -2*time.Second, []byte("\xffnot protobuf"))
	// A payload that decodes but does not match its row.
	other, _, _ := e.row(t, 1, -time.Hour)
	_, p, _ := dispatchPayload(e.f.tenant, "", other, e.alert, e.channel, typeWebhook, 1, time.Now())
	_, mismatchSeq := e.outbox(t, nid, 3, -time.Second, p)
	_, _, okSeq := e.row(t, 1, 0)
	fp := &fakeProducer{}
	rl := e.newRelay(fp)
	for i := 0; i < 3; i++ {
		_, _, _ = rl.pass(context.Background())
	}
	for _, s := range []int64{badSeq, mismatchSeq} {
		st := e.state(t, s)
		if !st.quarantined || st.published || st.attempts != 1 || st.lastError == "" {
			t.Fatalf("row %d: %+v", s, st)
		}
	}
	if !e.state(t, okSeq).published {
		t.Fatal("row behind the poison row not published")
	}
	// A permanent broker rejection is quarantined as well.
	_, _, big := e.row(t, 1, -time.Second)
	fp.setErr(kerr.MessageTooLarge)
	_, _, _ = rl.pass(context.Background())
	if st := e.state(t, big); !st.quarantined {
		t.Fatalf("permanent broker rejection: %+v", st)
	}
	if !e.logs.has("notification_quarantined") {
		t.Fatal("notification_quarantined not logged")
	}
}

// OD-15: an existing notifications.dispatch with another configuration is
// logged (topic_config_mismatch) and never altered.
func TestTopicConfigMismatchNotAltered(t *testing.T) {
	k := newKafka(t, DispatchTopic) // seeded with 3 partitions
	logs := &logBuffer{}
	prod, err := newProducerClient(config{KafkaBootstrapServers: k.addrs, KafkaOperationTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer prod.Close()
	created, err := ensureDispatchTopic(context.Background(), prod, newTestLogger(logs), 6, 1)
	if err != nil || created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	if !logs.has("topic_config_mismatch") {
		t.Fatal("mismatch not logged")
	}
	td, err := kadm.NewClient(prod).ListTopics(context.Background(), DispatchTopic)
	if err != nil || len(td[DispatchTopic].Partitions) != 3 {
		t.Fatal("existing topic was altered")
	}
}
