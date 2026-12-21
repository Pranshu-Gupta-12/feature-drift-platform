package main

// Router tests (NS-21–NS-32, NS-62 router side): kfake in-process Kafka
// (NOT a real broker; NS-81 needs the external kit) and the real
// PostgreSQL scratch database.

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/feature-drift-platform/apps/notification-service/gen/eventsv1"
	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

type kafkaEnv struct {
	cluster *kfake.Cluster
	addrs   []string
}

func newKafka(t *testing.T, seed ...string) *kafkaEnv {
	t.Helper()
	opts := []kfake.Opt{kfake.NumBrokers(1)}
	if len(seed) > 0 {
		opts = append(opts, kfake.SeedTopics(3, seed...))
	}
	c, err := kfake.NewCluster(opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return &kafkaEnv{cluster: c, addrs: c.ListenAddrs()}
}

func (k *kafkaEnv) client(t *testing.T, opts ...kgo.Opt) *kgo.Client {
	t.Helper()
	cl, err := kgo.NewClient(append([]kgo.Opt{kgo.SeedBrokers(k.addrs...)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cl.Close)
	return cl
}

func (k *kafkaEnv) produce(t *testing.T, topic string, recs ...*kgo.Record) {
	t.Helper()
	cl := k.client(t, kgo.DefaultProduceTopic(topic), kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)))
	for _, r := range recs {
		if err := cl.ProduceSync(context.Background(), r).FirstErr(); err != nil {
			t.Fatal(err)
		}
	}
}

func (k *kafkaEnv) committed(t *testing.T, group, topic string) map[int32]int64 {
	t.Helper()
	out := map[int32]int64{}
	resp, err := kadm.NewClient(k.client(t)).FetchOffsets(context.Background(), group)
	if err != nil {
		return out
	}
	resp.Each(func(o kadm.OffsetResponse) {
		if o.Topic == topic && o.Err == nil && o.At >= 0 {
			out[o.Partition] = o.At
		}
	})
	return out
}

func (k *kafkaEnv) ends(t *testing.T, topic string) map[int32]int64 {
	t.Helper()
	listed, err := kadm.NewClient(k.client(t)).ListEndOffsets(context.Background(), topic)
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

func (k *kafkaEnv) allCommitted(t *testing.T, group, topic string) bool {
	c := k.committed(t, group, topic)
	for p, o := range k.ends(t, topic) {
		if c[p] != o {
			return false
		}
	}
	return true
}

// alertSpec builds an AlertTriggeredEvent as the Task 19 relay publishes it.
type alertSpec struct {
	eventID, tenant, alert, trace string
	status                        eventsv1.AlertStatus
	feature                       string
}

func (s alertSpec) record(t *testing.T) *kgo.Record {
	t.Helper()
	if s.eventID == "" {
		s.eventID = uuid4()
	}
	if s.status == 0 {
		s.status = eventsv1.AlertStatus_ALERT_STATUS_NEW
	}
	if s.feature == "" {
		s.feature = "age"
	}
	ev := &eventsv1.AlertTriggeredEvent{
		Metadata: &eventsv1.EventMetadata{EventId: s.eventID, TenantId: s.tenant, TraceId: s.trace,
			OccurredAt: timestamppb.New(time.Date(2026, 10, 7, 12, 5, 0, 0, time.UTC))},
		AlertId: s.alert, AlertRuleId: uuid4(), ModelId: uuid4(), ModelVersionId: uuid4(),
		FeatureName: s.feature, MetricType: "psi", Threshold: 0.2, ObservedValue: 0.31, ConsecutiveBreachCount: 2,
		Severity: eventsv1.AlertSeverity_ALERT_SEVERITY_CRITICAL, Status: s.status,
	}
	b, err := proto.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	return &kgo.Record{Key: []byte(s.tenant), Value: b}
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
		t.Fatal("loop did not stop")
	}
	return nil
}

// commitHook wraps a client: before each offset commit it runs check
// (which can assert the database state of the records being committed).
type commitHook struct {
	*kgo.Client
	check func(rs []*kgo.Record)
	fail  bool
}

func (c *commitHook) CommitRecords(ctx context.Context, rs ...*kgo.Record) error {
	if c.check != nil {
		c.check(rs)
	}
	if c.fail {
		return errors.New("simulated crash before the offset commit")
	}
	return c.Client.CommitRecords(ctx, rs...)
}

func (k *kafkaEnv) startRouter(t *testing.T, pool *pgxpool.Pool, logs *logBuffer, wrap func(*kgo.Client) pollClient) *running {
	t.Helper()
	if logs == nil {
		logs = &logBuffer{}
	}
	cfg := config{KafkaBootstrapServers: k.addrs, KafkaOperationTimeout: 5 * time.Second, MaxPollRecords: 50}
	cl, err := newRouterClient(cfg, kgo.FetchMaxWait(100*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	var pc pollClient = cl
	if wrap != nil {
		pc = wrap(cl)
	}
	rt := &router{pool: pool, log: newTestLogger(logs), timeout: 10 * time.Second, commitTimeout: 5 * time.Second, maxPoll: 50,
		backoffMin: 10 * time.Millisecond, backoffMax: 100 * time.Millisecond, sleep: sleepCtx, now: time.Now}
	ctx, cancel := context.WithCancel(context.Background())
	r := &running{logs: logs, cancel: cancel, done: make(chan error, 1)}
	go func() {
		err := rt.run(ctx, pc)
		cl.Close()
		r.done <- err
	}()
	t.Cleanup(func() { _ = r.stop(t) })
	return r
}

type routerEnv struct {
	k     *kafkaEnv
	owner *pgxpool.Pool
	app   *pgxpool.Pool
	// router is the router's own login (Task 25); app stays the API's.
	router *pgxpool.Pool
	f      *fixture
	keys   *delivery.Keyring
}

func newRouterEnv(t *testing.T) *routerEnv {
	t.Helper()
	e := &routerEnv{k: newKafka(t, AlertsTopic), owner: ownerPool(t), app: appPool(t), router: routerPoolT(t)}
	e.f = newFixture(t, e.owner)
	e.keys, _ = testKeyring(t)
	return e
}

func (e *routerEnv) dispatches(t *testing.T, alertID string) int {
	return count(t, e.owner, `SELECT count(*) FROM notification_dispatches WHERE alert_id = $1::uuid`, alertID)
}

func (e *routerEnv) outboxFor(t *testing.T, alertID string) int {
	return count(t, e.owner, `SELECT count(*) FROM notification_outbox o JOIN notification_dispatches d ON d.id = o.notification_id WHERE d.alert_id = $1::uuid`, alertID)
}

func (e *routerEnv) quarantined(t *testing.T, reason string) int {
	return count(t, e.owner, `SELECT count(*) FROM notification_quarantine WHERE source = 'router' AND reason = $1 AND topic = $2`, reason, AlertsTopic)
}

// NS-21, NS-62 (router): a NEW event with two verified, enabled channels →
// two dispatch rows (with snapshot) and two outbox rows; offset committed
// only after the database commit; the trace id reaches the dispatch event.
func TestNS21_RouteNewEvent(t *testing.T) {
	e := newRouterEnv(t)
	em, _ := e.f.channel(e.keys, typeEmail, "ops@example.com", true, false)
	wh, _ := e.f.channel(e.keys, typeWebhook, "https://hooks.example.com/x", true, false)
	al := e.f.alert()
	eventID := uuid4()
	var mu sync.Mutex
	var seenAtCommit []int
	r := e.k.startRouter(t, e.router, nil, func(cl *kgo.Client) pollClient {
		return &commitHook{Client: cl, check: func([]*kgo.Record) {
			mu.Lock()
			seenAtCommit = append(seenAtCommit, e.dispatches(t, al))
			mu.Unlock()
		}}
	})
	e.k.produce(t, AlertsTopic, alertSpec{eventID: eventID, tenant: e.f.tenant, alert: al, trace: "trace-ns21-0001"}.record(t))
	waitFor(t, "offset commit", func() bool { return e.k.allCommitted(t, RouterGroup, AlertsTopic) })
	mu.Lock()
	if len(seenAtCommit) == 0 || seenAtCommit[0] != 2 {
		t.Fatalf("rows visible at offset commit: %v (want 2: committed before the offset)", seenAtCommit)
	}
	mu.Unlock()
	if e.dispatches(t, al) != 2 || e.outboxFor(t, al) != 2 {
		t.Fatalf("dispatches=%d outbox=%d", e.dispatches(t, al), e.outboxFor(t, al))
	}
	rows, err := e.owner.Query(context.Background(), `SELECT d.id::text, d.notification_channel_id::text, d.channel_type, d.status, d.attempts,
		d.alert_snapshot::text, o.event_id::text, o.attempt_number, o.payload, o.tenant_id::text
		FROM notification_dispatches d JOIN notification_outbox o ON o.notification_id = d.id WHERE d.alert_id = $1::uuid`, al)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]string{}
	for rows.Next() {
		var id, ch, typ, st, snap, oe, ten string
		var att, an int
		var payload []byte
		if err := rows.Scan(&id, &ch, &typ, &st, &att, &snap, &oe, &an, &payload, &ten); err != nil {
			t.Fatal(err)
		}
		seen[ch] = typ
		if id != delivery.NotificationID(eventID, ch) || st != "pending" || att != 0 || an != 1 || oe != delivery.DispatchEventID(id, 1) || ten != e.f.tenant {
			t.Fatalf("row: %s %s %d %d %s", id, st, att, an, oe)
		}
		var s map[string]any
		_ = json.Unmarshal([]byte(snap), &s)
		for _, k := range []string{"event_id", "alert_id", "alert_rule_id", "model_id", "model_version_id", "feature_name", "metric_type",
			"threshold", "observed_value", "consecutive_breach_count", "severity", "status", "occurred_at"} {
			if _, ok := s[k]; !ok {
				t.Fatalf("snapshot lacks %s", k)
			}
		}
		if s["status"] != "new" || s["severity"] != "critical" || s["alert_id"] != al || s["event_id"] != eventID {
			t.Fatalf("snapshot: %s", snap)
		}
		var ev eventsv1.NotificationDispatchEvent
		if err := proto.Unmarshal(payload, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.GetMetadata().GetTraceId() != "trace-ns21-0001" || ev.GetMetadata().GetTenantId() != e.f.tenant ||
			ev.GetNotificationId() != id || ev.GetNotificationChannelId() != ch || ev.GetAttemptNumber() != 1 || ev.GetAlertId() != al {
			t.Fatal("dispatch payload wrong")
		}
	}
	if seen[em] != typeEmail || seen[wh] != typeWebhook {
		t.Fatalf("channels routed: %v", seen)
	}
	routed := r.logs.lines("notification_routed")
	if len(routed) != 1 || routed[0]["trace_id"] != "trace-ns21-0001" || routed[0]["channels"] != float64(2) {
		t.Fatalf("notification_routed log: %v", routed)
	}
}

// NS-22, NS-23, NS-24: ESCALATED routes like NEW; a redelivered event adds
// no rows; a reminder (new event id, same alert) adds new rows (OD-11).
func TestNS22_NS23_NS24_EscalatedRedeliveryReminder(t *testing.T) {
	e := newRouterEnv(t)
	e.f.channel(e.keys, typeEmail, "a@example.com", true, false)
	e.f.channel(e.keys, typeWebhook, "https://hooks.example.com/y", true, false)
	al := e.f.alert()
	first := alertSpec{tenant: e.f.tenant, alert: al, status: eventsv1.AlertStatus_ALERT_STATUS_ESCALATED}.record(t)
	e.k.startRouter(t, e.router, nil, nil)
	e.k.produce(t, AlertsTopic, first)
	waitFor(t, "escalated routed", func() bool { return e.dispatches(t, al) == 2 })
	var st string
	_ = e.owner.QueryRow(context.Background(), `SELECT alert_snapshot->>'status' FROM notification_dispatches WHERE alert_id = $1::uuid LIMIT 1`, al).Scan(&st)
	if st != "escalated" {
		t.Fatalf("snapshot status %q", st)
	}
	// Redelivery: identical bytes again (a relay re-publish).
	e.k.produce(t, AlertsTopic, &kgo.Record{Key: first.Key, Value: first.Value})
	waitFor(t, "redelivery consumed", func() bool { return e.k.allCommitted(t, RouterGroup, AlertsTopic) })
	if e.dispatches(t, al) != 2 || e.outboxFor(t, al) != 2 {
		t.Fatal("NS-23: a redelivered event created rows")
	}
	// Reminder.
	e.k.produce(t, AlertsTopic, alertSpec{tenant: e.f.tenant, alert: al}.record(t))
	waitFor(t, "reminder routed", func() bool { return e.dispatches(t, al) == 4 })
	if e.outboxFor(t, al) != 4 {
		t.Fatal("NS-24: reminder outbox rows missing")
	}
}

// NS-25, NS-32 (expected behaviour changed on purpose by Task 21, proposal
// §4 item 10 and SP-12): unverified and disabled channels are never routed;
// verified, enabled slack and pagerduty channels with a stored credential
// ARE routed now (credential-less ones never: SP-14, and 0023 rejects new
// credential-less rows, so the Task 20 credential-less insert is gone);
// routing is tenant-wide (every routable channel of the tenant, any rule);
// other tenants' channels never.
func TestNS25_NS32_RoutableChannelsTenantWide(t *testing.T) {
	e := newRouterEnv(t)
	ok1, _ := e.f.channel(e.keys, typeEmail, "ok1@example.com", true, false)
	ok2, _ := e.f.channel(e.keys, typeWebhook, "https://hooks.example.com/ok2", true, false)
	e.f.channel(e.keys, typeEmail, "unverified@example.com", false, false)
	e.f.channel(e.keys, typeWebhook, "https://hooks.example.com/disabled", true, true)
	okSlack := e.f.providerChannel(e.keys, typeSlack, synthSlackURL, true, false)
	okPD := e.f.providerChannel(e.keys, typePagerDuty, synthRoutingKey, true, false)
	e.f.providerChannel(e.keys, typeSlack, synthSlackURL, false, false)
	e.f.providerChannel(e.keys, typePagerDuty, synthRoutingKey, true, true)
	other := newFixture(t, e.owner)
	foreign, _ := other.channel(e.keys, typeEmail, "foreign@example.com", true, false)
	// A second rule of the same tenant: tenant-wide routing ignores rules.
	rule2 := uuid4()
	mustExec(t, e.owner, `INSERT INTO alert_rules (id, model_version_id, tenant_id, feature_name, metric_type, threshold, comparison, enabled)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'age', 'ks', 0.1, 'gt', true)`, rule2, e.f.ver, e.f.tenant)
	al1 := e.f.alert()
	al2 := uuid4()
	mustExec(t, e.owner, `INSERT INTO alerts (id, alert_rule_id, tenant_id, severity, status) VALUES ($1::uuid, $2::uuid, $3::uuid, 'critical', 'new')`, al2, rule2, e.f.tenant)
	e.k.startRouter(t, e.router, nil, nil)
	e.k.produce(t, AlertsTopic, alertSpec{tenant: e.f.tenant, alert: al1}.record(t), alertSpec{tenant: e.f.tenant, alert: al2}.record(t))
	waitFor(t, "routed", func() bool { return e.k.allCommitted(t, RouterGroup, AlertsTopic) })
	for _, al := range []string{al1, al2} {
		rows, _ := e.owner.Query(context.Background(), `SELECT notification_channel_id::text FROM notification_dispatches WHERE alert_id = $1::uuid ORDER BY 1`, al)
		var got []string
		for rows.Next() {
			var s string
			_ = rows.Scan(&s)
			got = append(got, s)
		}
		rows.Close()
		want := []string{ok1, ok2, okSlack, okPD}
		sort.Strings(want)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("alert %s routed to %v, want %v", al, got, want)
		}
	}
	if count(t, e.owner, `SELECT count(*) FROM notification_dispatches WHERE notification_channel_id = $1::uuid`, foreign) != 0 {
		t.Fatal("another tenant's channel was routed")
	}
}

// NS-26: zero routable channels → no rows, notification_unrouted, offset
// committed.
func TestNS26_Unrouted(t *testing.T) {
	e := newRouterEnv(t)
	e.f.channel(e.keys, typeEmail, "u@example.com", false, false)
	al := e.f.alert()
	r := e.k.startRouter(t, e.router, nil, nil)
	e.k.produce(t, AlertsTopic, alertSpec{tenant: e.f.tenant, alert: al}.record(t))
	waitFor(t, "commit", func() bool { return e.k.allCommitted(t, RouterGroup, AlertsTopic) })
	if e.dispatches(t, al) != 0 || !r.logs.has("notification_unrouted") {
		t.Fatal("unrouted event handling wrong")
	}
}

// NS-27, NS-28, NS-30: poison records are quarantined before the offset
// commit (no dispatch); an alert not visible under the event's tenant is
// quarantined unknown_alert; the tenant comes only from metadata.tenant_id.
func TestNS27_NS28_NS30_Quarantine(t *testing.T) {
	e := newRouterEnv(t)
	e.f.channel(e.keys, typeEmail, "q@example.com", true, false)
	other := newFixture(t, e.owner)
	other.channel(e.keys, typeEmail, "other@example.com", true, false)
	foreignAlert := other.alert()
	al := e.f.alert()
	notProto := &kgo.Record{Value: []byte("\xff\xfe not a protobuf")}
	badEvent := alertSpec{eventID: "not-a-uuid", tenant: e.f.tenant, alert: al}.record(t)
	badTenant := alertSpec{tenant: "tenant-a OR 1=1", alert: al}.record(t)
	badAlert := alertSpec{tenant: e.f.tenant, alert: "123"}.record(t)
	unspecified := alertSpec{tenant: e.f.tenant, alert: al, status: eventsv1.AlertStatus(99)}.record(t)
	// The event claims tenant A but references tenant B's alert.
	crossTenant := alertSpec{tenant: e.f.tenant, alert: foreignAlert}.record(t)
	// A tenant_id header naming tenant B is ignored: only the metadata counts.
	headerSpoof := alertSpec{tenant: e.f.tenant, alert: al}.record(t)
	headerSpoof.Headers = []kgo.RecordHeader{{Key: "tenant_id", Value: []byte(other.tenant)}}
	var mu sync.Mutex
	var quarantinedAtCommit int
	e.k.startRouter(t, e.router, nil, func(cl *kgo.Client) pollClient {
		return &commitHook{Client: cl, check: func([]*kgo.Record) {
			mu.Lock()
			quarantinedAtCommit = count(t, e.owner, `SELECT count(*) FROM notification_quarantine WHERE topic = $1 AND source = 'router'`, AlertsTopic)
			mu.Unlock()
		}}
	})
	e.k.produce(t, AlertsTopic, notProto, badEvent, badTenant, badAlert, unspecified, crossTenant, headerSpoof)
	waitFor(t, "all committed", func() bool { return e.k.allCommitted(t, RouterGroup, AlertsTopic) })
	for reason, want := range map[string]int{reasonDecodeError: 1, reasonInvalidMetadata: 3, reasonUnsupportedStatus: 1, reasonUnknownAlert: 1} {
		if got := e.quarantined(t, reason); got < want {
			t.Errorf("%s quarantined %d, want %d", reason, got, want)
		}
	}
	mu.Lock()
	if quarantinedAtCommit < 6 {
		t.Errorf("quarantine rows at the last commit: %d (must precede the offset commit)", quarantinedAtCommit)
	}
	mu.Unlock()
	if e.dispatches(t, foreignAlert) != 0 {
		t.Fatal("NS-28: cross-tenant alert dispatched")
	}
	var ten string
	_ = e.owner.QueryRow(context.Background(), `SELECT DISTINCT tenant_id::text FROM notification_dispatches WHERE alert_id = $1::uuid`, al).Scan(&ten)
	if e.dispatches(t, al) != 1 || ten != e.f.tenant {
		t.Fatalf("NS-30: header-spoof event routed under %q (%d rows)", ten, e.dispatches(t, al))
	}
	var tid string
	_ = e.owner.QueryRow(context.Background(), `SELECT coalesce(tenant_id, '') FROM notification_quarantine WHERE reason = 'unknown_alert' ORDER BY id DESC LIMIT 1`).Scan(&tid)
	if tid != e.f.tenant {
		t.Fatal("quarantine row should carry the (untrusted) decoded tenant")
	}
}

// NS-29: a database outage → retried, not quarantined, offset not
// committed; applied exactly once after recovery.
func TestNS29_DatabaseOutage(t *testing.T) {
	e := newRouterEnv(t)
	e.f.channel(e.keys, typeEmail, "o@example.com", true, false)
	al := e.f.alert()
	px := newPGProxy(t)
	pool := px.pool(t)
	px.down()
	r := e.k.startRouter(t, pool, nil, nil)
	e.k.produce(t, AlertsTopic, alertSpec{tenant: e.f.tenant, alert: al}.record(t))
	waitFor(t, "transient failures", func() bool { return len(r.logs.lines("transient_failure")) >= 3 })
	if e.k.allCommitted(t, RouterGroup, AlertsTopic) || e.dispatches(t, al) != 0 {
		t.Fatal("offset committed or rows written during the outage")
	}
	if count(t, e.owner, `SELECT count(*) FROM notification_quarantine WHERE event_id IS NOT NULL AND tenant_id = $1`, e.f.tenant) != 0 {
		t.Fatal("outage quarantined the record")
	}
	px.up()
	waitFor(t, "recovery", func() bool { return e.k.allCommitted(t, RouterGroup, AlertsTopic) })
	if e.dispatches(t, al) != 1 || e.outboxFor(t, al) != 1 {
		t.Fatal("not applied exactly once after recovery")
	}
}

// NS-31: two router instances with a rebalance → each (event, channel)
// dispatched once.
func TestNS31_TwoRoutersRebalance(t *testing.T) {
	e := newRouterEnv(t)
	e.f.channel(e.keys, typeEmail, "r1@example.com", true, false)
	e.f.channel(e.keys, typeWebhook, "https://hooks.example.com/r2", true, false)
	const n = 60
	var recs []*kgo.Record
	alerts := make([]string, n)
	for i := 0; i < n; i++ {
		alerts[i] = e.f.alert()
		rec := alertSpec{tenant: e.f.tenant, alert: alerts[i]}.record(t)
		rec.Key = []byte(alerts[i]) // spread over partitions
		recs = append(recs, rec)
	}
	r1 := e.k.startRouter(t, e.router, nil, nil)
	e.k.produce(t, AlertsTopic, recs[:n/2]...)
	r2 := e.k.startRouter(t, e.router, nil, nil)
	e.k.produce(t, AlertsTopic, recs[n/2:]...)
	time.Sleep(300 * time.Millisecond)
	if err := r1.stop(t); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "drain", func() bool { return e.k.allCommitted(t, RouterGroup, AlertsTopic) })
	_ = r2.stop(t)
	got := count(t, e.owner, `SELECT count(*) FROM notification_dispatches WHERE tenant_id = $1::uuid`, e.f.tenant)
	dupes := count(t, e.owner, `SELECT count(*) FROM (SELECT alert_event_id, notification_channel_id FROM notification_dispatches
		WHERE tenant_id = $1::uuid GROUP BY 1, 2 HAVING count(*) > 1) x`, e.f.tenant)
	outbox := count(t, e.owner, `SELECT count(*) FROM notification_outbox WHERE tenant_id = $1::uuid`, e.f.tenant)
	if got != 2*n || dupes != 0 || outbox != 2*n {
		t.Fatalf("dispatches=%d dupes=%d outbox=%d, want %d/0/%d", got, dupes, outbox, 2*n, 2*n)
	}
}

// NS-63 (router, loop level): cancellation stops the loop cleanly while a
// record is being retried; its offset is not committed.
func TestNS63_RouterStopDuringRetry(t *testing.T) {
	e := newRouterEnv(t)
	e.f.channel(e.keys, typeEmail, "s@example.com", true, false)
	al := e.f.alert()
	px := newPGProxy(t)
	pool := px.pool(t)
	px.down()
	r := e.k.startRouter(t, pool, nil, nil)
	e.k.produce(t, AlertsTopic, alertSpec{tenant: e.f.tenant, alert: al}.record(t))
	waitFor(t, "retrying", func() bool { return r.logs.has("transient_failure") })
	if err := r.stop(t); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if len(e.k.committed(t, RouterGroup, AlertsTopic)) != 0 {
		t.Fatal("offset of unfinished work committed")
	}
}

// Unit: decodeAlertEvent rejects every malformed field class and bounds
// tenant-derived text.
func TestDecodeAlertEvent(t *testing.T) {
	tenant, al := uuid4(), uuid4()
	ok := alertSpec{tenant: strings.ToUpper(tenant), alert: al, trace: "abc-123", feature: "f\x00e\u0007a\r\nture" + strings.Repeat("x", 400)}.record(t)
	ev, err := decodeAlertEvent(ok)
	if err != nil {
		t.Fatal(err)
	}
	if ev.TenantID != tenant || ev.TraceID != "abc-123" || strings.ContainsAny(ev.Snapshot.FeatureName, "\x00\a\r\n") || len(ev.Snapshot.FeatureName) > maxTextField {
		t.Fatalf("decoded: %+v", ev)
	}
	bad := alertSpec{tenant: tenant, alert: al, trace: "bad trace\r\nX: y"}.record(t)
	if ev, _ := decodeAlertEvent(bad); ev.TraceID != "" {
		t.Fatal("an unsafe trace id propagated")
	}
	hdr := alertSpec{tenant: tenant, alert: al}.record(t)
	hdr.Headers = []kgo.RecordHeader{{Key: "trace_id", Value: []byte("from-header")}}
	if ev, _ := decodeAlertEvent(hdr); ev.TraceID != "from-header" {
		t.Fatal("header trace id not used as fallback")
	}
}
