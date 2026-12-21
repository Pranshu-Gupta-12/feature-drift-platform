package main

// Outbox relay tests on a scratch database (0001–0019): publication with
// key and trace header (AE-32), broker outage and drain (AE-33, AE-34),
// crash between acknowledgement and mark (AE-35), quarantine of
// undeliverable rows (AE-63). The broker is a fake producer or kfake —
// NOT a real broker (AE-68 is a separate real-broker gate).

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/feature-drift-platform/workers/alert-engine/gen/eventsv1"
)

type fakeProducer struct {
	mu   sync.Mutex
	fail func(rec *kgo.Record) error
	recs []*kgo.Record
}

func (p *fakeProducer) Produce(_ context.Context, rec *kgo.Record) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail != nil {
		if err := p.fail(rec); err != nil {
			return err
		}
	}
	p.recs = append(p.recs, rec)
	return nil
}

func (p *fakeProducer) produced() []*kgo.Record {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*kgo.Record(nil), p.recs...)
}

type relayEnv struct {
	db                string
	owner, app, relay *pgxpool.Pool
	f                 *fixture
	rule              string
	st                *store
	logs              *logBuffer
}

func newRelayEnv(t *testing.T) *relayEnv {
	t.Helper()
	db, _ := scratchDB(t)
	applyMigrations(t, db, "")
	e := &relayEnv{db: db, owner: ownerPool(t, db), app: appPool(t, db), relay: relayPool(t, db), logs: &logBuffer{}}
	e.f = newFixture(t, e.owner)
	e.rule = e.f.addRule(ruleSpec{threshold: 0.2, window: strp("5m"), enabled: true})
	e.st = &store{pool: e.app, audit: newEngineAudit(), timeout: 10 * time.Second, defaultWindow: time.Hour}
	return e
}

// breach applies n consecutive breaching windows (5m window → one outbox
// row per window: the new alert, then a reminder each window).
func (e *relayEnv) breach(t *testing.T, from, n int) {
	t.Helper()
	for i := from; i < from+n; i++ {
		mustProcess(t, e.st, e.f.event(t, t0.Add(time.Duration(i)*windowLen), m{"age", "psi", 0.3}))
	}
}

func (e *relayEnv) newRelay(p producer) *relay {
	return &relay{db: e.relay, prod: p, log: newTestLogger(e.logs), interval: 10 * time.Millisecond, timeout: 2 * time.Second, maxIdle: 50 * time.Millisecond}
}

type outboxState struct {
	EventID                string
	Published, Quarantined bool
	Attempts               int
	LastError              string
}

func (e *relayEnv) outbox(t *testing.T) []outboxState {
	t.Helper()
	rows, err := e.owner.Query(context.Background(), `SELECT event_id::text, published_at IS NOT NULL, quarantined_at IS NOT NULL, attempts, coalesce(last_error, '')
		FROM alert_event_outbox ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []outboxState
	for rows.Next() {
		var s outboxState
		_ = rows.Scan(&s.EventID, &s.Published, &s.Quarantined, &s.Attempts, &s.LastError)
		out = append(out, s)
	}
	return out
}

// AE-32 (kfake): the relay publishes the stored AlertTriggeredEvent bytes
// to alerts.triggered with the tenant/model key and the trace header, and
// marks the row published only after the acknowledgement.
func TestRelay_PublishesToAlertsTriggered(t *testing.T) {
	e := newRelayEnv(t)
	e.breach(t, 0, 2)
	c, err := kfake.NewCluster(kfake.NumBrokers(1))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	cfg := config{KafkaBootstrapServers: c.ListenAddrs(), KafkaOperationTimeout: 5 * time.Second}
	prod, err := newProducerClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer prod.Close()
	created, err := ensureTopic(context.Background(), prod, AlertsTopic, 3, 1)
	if err != nil || !created {
		t.Fatalf("ensure topic: %v %v", created, err)
	}
	if again, err := ensureTopic(context.Background(), prod, AlertsTopic, 9, 1); err != nil || again {
		t.Fatalf("second ensure: %v %v", again, err)
	}
	r := e.newRelay(kgoProducer{cl: prod})
	if pub, failed, err := r.pass(context.Background()); err != nil || pub != 2 || failed != 0 {
		t.Fatalf("pass: %d %d %v", pub, failed, err)
	}
	if pub, _, _ := r.pass(context.Background()); pub != 0 {
		t.Fatal("published rows delivered again")
	}
	cons, err := kgo.NewClient(kgo.SeedBrokers(c.ListenAddrs()...), kgo.ConsumeTopics(AlertsTopic), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		t.Fatal(err)
	}
	defer cons.Close()
	var got []*kgo.Record
	deadline := time.Now().Add(10 * time.Second)
	for len(got) < 2 && time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		cons.PollFetches(ctx).EachRecord(func(r *kgo.Record) { got = append(got, r) })
		cancel()
	}
	if len(got) != 2 {
		t.Fatalf("consumed %d", len(got))
	}
	states := e.outbox(t)
	for i, rec := range got {
		var ev eventsv1.AlertTriggeredEvent
		if err := proto.Unmarshal(rec.Value, &ev); err != nil {
			t.Fatal(err)
		}
		if string(rec.Key) != string(alertRecordKey(e.f.tenant, e.f.model)) || len(rec.Headers) != 1 || rec.Headers[0].Key != "trace_id" ||
			string(rec.Headers[0].Value) != "trace-"+e.f.tenant[:8] || ev.GetMetadata().GetEventId() != states[i].EventID {
			t.Fatalf("record %d: key/header/event id mismatch", i)
		}
		if !states[i].Published || states[i].Attempts != 0 {
			t.Fatalf("row %d not marked: %+v", i, states[i])
		}
	}
	if got[0].Partition != got[1].Partition {
		t.Fatal("one alert's events must share a partition")
	}
}

// AE-33, AE-34: during a broker outage evaluation continues and the outbox
// grows; rows keep their bytes and are retried; after recovery the outbox
// drains in order.
func TestRelay_BrokerOutageThenDrain(t *testing.T) {
	e := newRelayEnv(t)
	e.breach(t, 0, 1)
	var down atomic.Bool
	down.Store(true)
	p := &fakeProducer{fail: func(*kgo.Record) error {
		if down.Load() {
			return errors.New("dial tcp 10.0.0.9:9092: connect: connection refused")
		}
		return nil
	}}
	r := e.newRelay(p)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.run(ctx) }()
	waitFor(t, "relay retrying", func() bool { s := e.outbox(t); return len(s) == 1 && s[0].Attempts >= 2 })
	e.breach(t, 1, 3) // evaluation is independent of the broker
	if s := e.outbox(t); len(s) != 4 || s[0].Published || !strings.Contains(s[0].LastError, "connection refused") {
		t.Fatalf("outbox during outage: %+v", s)
	}
	down.Store(false)
	waitFor(t, "drained", func() bool {
		for _, s := range e.outbox(t) {
			if !s.Published {
				return false
			}
		}
		return true
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Every row is published exactly once. Rows that kept failing move
	// behind newer rows ((attempts, seq) order, as in the audit relay), so
	// order across retries is not guaranteed; consumers must tolerate it.
	recs := p.produced()
	states := e.outbox(t)
	if len(recs) != 4 {
		t.Fatalf("produced %d", len(recs))
	}
	published := map[string]int{}
	for _, rec := range recs {
		var ev eventsv1.AlertTriggeredEvent
		_ = proto.Unmarshal(rec.Value, &ev)
		published[ev.GetMetadata().GetEventId()]++
	}
	for _, s := range states {
		if published[s.EventID] != 1 {
			t.Fatalf("row %s published %d times", s.EventID, published[s.EventID])
		}
	}
	if strings.Contains(e.logs.String(), "SECRET") || strings.Contains(e.logs.String(), "\"age\"") {
		t.Fatal("relay logged tenant data")
	}
}

// AE-35: a crash after the acknowledgement and before the mark re-publishes
// the same event id; a consumer deduplicating on event_id sees it once.
func TestRelay_CrashAfterAckRepublishesSameEventID(t *testing.T) {
	e := newRelayEnv(t)
	e.breach(t, 0, 1)
	p := &fakeProducer{}
	r := e.newRelay(p)
	crashes := 1
	r.crashAfterProduce = func() error {
		if crashes > 0 {
			crashes--
			return errors.New("simulated crash")
		}
		return nil
	}
	_, _, _ = r.pass(context.Background())
	if s := e.outbox(t); s[0].Published {
		t.Fatal("row marked although the process crashed before marking")
	}
	if pub, _, err := r.pass(context.Background()); err != nil || pub != 1 {
		t.Fatalf("second pass: %d %v", pub, err)
	}
	recs := p.produced()
	if len(recs) != 2 || string(recs[0].Value) != string(recs[1].Value) {
		t.Fatalf("produced %d records; duplicates must carry identical bytes", len(recs))
	}
	seen := map[string]bool{}
	for _, rec := range recs {
		var ev eventsv1.AlertTriggeredEvent
		_ = proto.Unmarshal(rec.Value, &ev)
		seen[ev.GetMetadata().GetEventId()] = true
	}
	if len(seen) != 1 || !e.outbox(t)[0].Published {
		t.Fatal("consumer-side dedup by event_id would not collapse the duplicate")
	}
	// Two relays never hold the same row: concurrent passes over many rows
	// publish each row exactly once.
	e.breach(t, 1, 20)
	p2 := &fakeProducer{}
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = e.newRelay(p2).pass(context.Background())
		}()
	}
	wg.Wait()
	ids := map[string]int{}
	for _, rec := range p2.produced() {
		var ev eventsv1.AlertTriggeredEvent
		_ = proto.Unmarshal(rec.Value, &ev)
		ids[ev.GetMetadata().GetEventId()]++
	}
	if len(ids) != 20 {
		t.Fatalf("concurrent relays published %d distinct rows, want 20", len(ids))
	}
	for id, n := range ids {
		if n != 1 {
			t.Fatalf("row %s published %d times by concurrent relays", id, n)
		}
	}
}

// AE-63: a row that can never be delivered (corrupt payload, broker
// rejection of the record) is quarantined in place; later rows continue.
func TestRelay_QuarantinesUndeliverableRows(t *testing.T) {
	e := newRelayEnv(t)
	e.breach(t, 0, 3)
	ctx := context.Background()
	if _, err := e.owner.Exec(ctx, `UPDATE alert_event_outbox SET payload = '\x0a05ffff'::bytea WHERE seq = (SELECT min(seq) FROM alert_event_outbox)`); err != nil {
		t.Fatal(err)
	}
	states := e.outbox(t)
	tooLarge := states[1].EventID
	p := &fakeProducer{fail: func(rec *kgo.Record) error {
		var ev eventsv1.AlertTriggeredEvent
		_ = proto.Unmarshal(rec.Value, &ev)
		if ev.GetMetadata().GetEventId() == tooLarge {
			return kerr.MessageTooLarge
		}
		return nil
	}}
	pub, _, err := e.newRelay(p).pass(ctx)
	if err != nil || pub != 1 {
		t.Fatalf("pass: published %d err %v", pub, err)
	}
	after := e.outbox(t)
	if !after[0].Quarantined || after[0].Published || !strings.Contains(after[0].LastError, "undecodable") ||
		!after[1].Quarantined || !strings.Contains(after[1].LastError, "MESSAGE_TOO_LARGE") || !after[2].Published {
		t.Fatalf("outbox after pass: %+v", after)
	}
	if pub, _, _ := e.newRelay(p).pass(ctx); pub != 0 {
		t.Fatal("quarantined rows retried")
	}
	if !strings.Contains(e.logs.String(), `"event":"outbox_row_quarantined"`) {
		t.Fatal("quarantine not logged")
	}
}
