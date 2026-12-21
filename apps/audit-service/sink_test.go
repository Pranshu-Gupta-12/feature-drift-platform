package main

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/feature-drift-platform/packages/audit"

	eventsv1 "github.com/feature-drift-platform/apps/audit-service/gen/eventsv1"
)

var occurred = time.Date(2026, 10, 15, 8, 9, 10, 123456000, time.UTC)

// validEvent is a well-formed AuditEvent for tenant (no outbox row needed:
// the sink only trusts the event's own fields).
func validEvent(t *testing.T, tenant, actor, actorType string) *eventsv1.AuditEvent {
	id := newUUID(t)
	return &eventsv1.AuditEvent{
		Metadata: &eventsv1.EventMetadata{EventId: id, TenantId: tenant, TraceId: "trace-sink", OccurredAt: timestamppb.New(occurred)},
		ActorId:  actor, ActorType: actorType, Action: "model.created", ResourceType: "model", ResourceId: "m-1",
		Summary: "Model created", PayloadRef: objectKey(tenant, id, occurred), PayloadSha256: strings.Repeat("ab", 32),
	}
}

func TestDecodeAuditEvent_Malformed(t *testing.T) {
	tenant := "11111111-1111-4111-8111-111111111111"
	mut := map[string]func(*eventsv1.AuditEvent){
		"no metadata":     func(e *eventsv1.AuditEvent) { e.Metadata = nil },
		"event id":        func(e *eventsv1.AuditEvent) { e.Metadata.EventId = "nope" },
		"tenant id":       func(e *eventsv1.AuditEvent) { e.Metadata.TenantId = "tenant-a" },
		"upper tenant":    func(e *eventsv1.AuditEvent) { e.Metadata.TenantId = "AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA" },
		"no occurred_at":  func(e *eventsv1.AuditEvent) { e.Metadata.OccurredAt = nil },
		"trace id":        func(e *eventsv1.AuditEvent) { e.Metadata.TraceId = "bad trace" },
		"action":          func(e *eventsv1.AuditEvent) { e.Action = "created" },
		"resource type":   func(e *eventsv1.AuditEvent) { e.ResourceType = "Model" },
		"resource id":     func(e *eventsv1.AuditEvent) { e.ResourceId = "" },
		"actor":           func(e *eventsv1.AuditEvent) { e.ActorId = "" },
		"actor type":      func(e *eventsv1.AuditEvent) { e.ActorType = "root" },
		"summary NUL":     func(e *eventsv1.AuditEvent) { e.Summary = "a\x00b" },
		"summary long":    func(e *eventsv1.AuditEvent) { e.Summary = strings.Repeat("s", 513) },
		"sha":             func(e *eventsv1.AuditEvent) { e.PayloadSha256 = "xyz" },
		"payload ref":     func(e *eventsv1.AuditEvent) { e.PayloadRef = "audit/other.json" },
		"empty event":     func(e *eventsv1.AuditEvent) { *e = eventsv1.AuditEvent{} },
		"missing summary": func(e *eventsv1.AuditEvent) { e.Summary = "" },
	}
	for name, m := range mut {
		t.Run(name, func(t *testing.T) {
			ev := validEvent(t, tenant, "sub", "oidc")
			m(ev)
			if _, err := decodeAuditEvent(marshalEvent(t, ev)); !errors.Is(err, errMalformed) {
				t.Fatalf("err = %v", err)
			}
		})
	}
	// Invalid UTF-8 cannot be marshalled, so corrupt valid bytes instead.
	ev := validEvent(t, tenant, "sub", "oidc")
	ev.Summary = "utf8-probe"
	raw := marshalEvent(t, ev)
	raw = []byte(strings.Replace(string(raw), "utf8-probe", "utf8-\xffrobe", 1))
	if _, err := decodeAuditEvent(raw); !errors.Is(err, errMalformed) {
		t.Fatalf("invalid UTF-8 summary: %v", err)
	}
	if _, err := decodeAuditEvent([]byte{0xff, 0x01, 0x02}); !errors.Is(err, errMalformed) {
		t.Fatalf("garbage bytes: %v", err)
	}
	if _, err := decodeAuditEvent(marshalEvent(t, validEvent(t, tenant, "sub", "oidc"))); err != nil {
		t.Fatalf("valid event rejected: %v", err)
	}
}

// AUD-16 + AUD-23: one row with every column filled; event_ref = object
// key; actor_id only for an OIDC subject matching users.sso_subject.
func TestSink_StoresRecordAndAttributesActor(t *testing.T) {
	d := needDB(t)
	c, logs := newCluster(t), &logBuf{}
	cfg := testConfig(c, nil)
	tenant := seedTenant(t, d)
	sub := "oidc-sub-" + randHex(4)
	userID := seedUser(t, d, tenant, sub)

	matched := validEvent(t, tenant, sub, "oidc")
	unmatched := validEvent(t, tenant, "oidc-sub-nobody-"+randHex(4), "oidc")
	apiKey := validEvent(t, tenant, sub, "api_key") // same string, but not an OIDC subject
	system := validEvent(t, tenant, "retention-job", "system")
	produceRaw(t, c, tenant, marshalEvent(t, matched), marshalEvent(t, unmatched), marshalEvent(t, apiKey), marshalEvent(t, system))

	s := newTestSink(t, d, cfg, logs)
	stop := runSink(t, cfg, s, nil)
	waitFor(t, "4 stored", 10*time.Second, func() bool { return s.stored.Load() == 4 })
	stop()

	for _, tc := range []struct {
		ev      *eventsv1.AuditEvent
		actorID *string
	}{{matched, &userID}, {unmatched, nil}, {apiKey, nil}, {system, nil}} {
		rows := pointersFor(t, d, tc.ev.Metadata.EventId)
		if len(rows) != 1 {
			t.Fatalf("rows = %d", len(rows))
		}
		r := rows[0]
		if r.TenantID != tenant || r.EventRef != tc.ev.PayloadRef || r.Summary != "Model created" || r.Action != "model.created" ||
			r.ResourceType != "model" || r.ResourceID != "m-1" || r.ActorSubject != tc.ev.ActorId || r.ActorType != tc.ev.ActorType ||
			r.SHA != tc.ev.PayloadSha256 || r.OccurredAt == nil || !r.OccurredAt.Equal(occurred) {
			t.Fatalf("row: %+v", r)
		}
		if (tc.actorID == nil) != (r.ActorID == nil) || (tc.actorID != nil && *tc.actorID != *r.ActorID) {
			t.Fatalf("%s/%s actor_id = %v, want %v", tc.ev.ActorType, tc.ev.ActorId, r.ActorID, tc.actorID)
		}
	}
	assertNoSecrets(t, logs.String())
}

// AUD-17 (G-3): the same event delivered three times → one row.
func TestSink_Idempotent(t *testing.T) {
	d := needDB(t)
	c, logs := newCluster(t), &logBuf{}
	cfg := testConfig(c, nil)
	tenant := seedTenant(t, d)
	ev := marshalEvent(t, validEvent(t, tenant, "s", "oidc"))
	produceRaw(t, c, tenant, ev, ev, ev)
	s := newTestSink(t, d, cfg, logs)
	stop := runSink(t, cfg, s, nil)
	waitFor(t, "3 handled", 10*time.Second, func() bool { return s.stored.Load()+s.duplicates.Load() == 3 })
	stop()
	if s.stored.Load() != 1 || s.duplicates.Load() != 2 || countPointersForTenant(t, d, tenant) != 1 {
		t.Fatalf("stored=%d duplicates=%d rows=%d", s.stored.Load(), s.duplicates.Load(), countPointersForTenant(t, d, tenant))
	}
}

type crashingCommitter struct {
	inner  committer
	cancel func()
	fired  atomic.Bool
}

func (c *crashingCommitter) CommitRecords(ctx context.Context, rs ...*kgo.Record) error {
	if c.fired.CompareAndSwap(false, true) {
		c.cancel() // the process "dies" before the offset reaches the broker
		return errors.New("simulated crash before offset commit")
	}
	return c.inner.CommitRecords(ctx, rs...)
}

// AUD-18 (G-4): a crash before the DB commit or between the DB commit and
// the offset commit loses nothing and stores nothing twice.
func TestSink_OffsetsAfterCommit(t *testing.T) {
	d := needDB(t)
	t.Run("crash_before_db_commit", func(t *testing.T) {
		c, logs := newCluster(t), &logBuf{}
		cfg := testConfig(c, nil)
		tenant := seedTenant(t, d)
		ev := validEvent(t, tenant, "s", "oidc")
		produceRaw(t, c, tenant, marshalEvent(t, ev))

		s1 := newTestSink(t, d, cfg, logs)
		ctx, cancel := context.WithCancel(context.Background())
		s1.beforeCommit = func(storedEvent) error { cancel(); return errSimulatedCrash }
		cl, err := newConsumerClient(cfg)
		if err != nil {
			t.Fatal(err)
		}
		_ = s1.run(ctx, cl, cl)
		cl.Close()
		if n := countPointersForTenant(t, d, tenant); n != 0 {
			t.Fatalf("rows after crash = %d", n)
		}
		s2 := newTestSink(t, d, cfg, logs)
		stop := runSink(t, cfg, s2, nil)
		waitFor(t, "redelivery", 15*time.Second, func() bool { return s2.stored.Load() == 1 })
		stop()
		if n := countPointersForTenant(t, d, tenant); n != 1 {
			t.Fatalf("rows = %d", n)
		}
	})
	t.Run("crash_after_db_commit", func(t *testing.T) {
		c, logs := newCluster(t), &logBuf{}
		cfg := testConfig(c, nil)
		tenant := seedTenant(t, d)
		produceRaw(t, c, tenant, marshalEvent(t, validEvent(t, tenant, "s", "oidc")))

		s1 := newTestSink(t, d, cfg, logs)
		ctx, cancel := context.WithCancel(context.Background())
		cl, err := newConsumerClient(cfg)
		if err != nil {
			t.Fatal(err)
		}
		_ = s1.run(ctx, cl, &crashingCommitter{inner: cl, cancel: cancel})
		cl.Close()
		if s1.stored.Load() != 1 || countPointersForTenant(t, d, tenant) != 1 {
			t.Fatalf("first run stored=%d", s1.stored.Load())
		}
		s2 := newTestSink(t, d, cfg, logs)
		stop := runSink(t, cfg, s2, nil)
		waitFor(t, "redelivery", 15*time.Second, func() bool { return s2.duplicates.Load() == 1 })
		stop()
		if s2.stored.Load() != 0 || countPointersForTenant(t, d, tenant) != 1 {
			t.Fatalf("stored=%d rows=%d", s2.stored.Load(), countPointersForTenant(t, d, tenant))
		}
	})
}

// AUD-19 (G-4): malformed records — and an event refused by a permanent
// database error (unknown tenant) — are QUARANTINED durably in
// audit_sink_quarantine (position, reason, exact bytes and digest), logged
// with coordinates and reason only, and only then committed; nothing is
// stored as an audit record, and later valid events are not blocked.
func TestSink_MalformedEventsQuarantined(t *testing.T) {
	d := needDB(t)
	c, logs := newCluster(t), &logBuf{}
	cfg := testConfig(c, nil)
	tenant := seedTenant(t, d)
	badTenant := validEvent(t, tenant, "s", "oidc")
	badTenant.Metadata.TenantId = "not-a-uuid"
	missing := validEvent(t, tenant, "s", "oidc")
	missing.Action, missing.Summary = "", ""
	ghost := validEvent(t, newUUID(t), "s", "oidc") // well-formed, tenant does not exist
	good := validEvent(t, tenant, "s", "oidc")
	good.Summary = "valid after malformed"
	garbage := []byte("\xff\xfe" + payloadMarker + randHex(4))
	values := [][]byte{garbage, marshalEvent(t, badTenant), marshalEvent(t, missing), marshalEvent(t, ghost), marshalEvent(t, good)}
	cl, err := kgo.NewClient(kgo.SeedBrokers(c.ListenAddrs()...), kgo.DefaultProduceTopic(testTopic))
	if err != nil {
		t.Fatal(err)
	}
	// One partition key so ordering is fixed: three bad, one ghost, one good.
	for _, v := range values {
		if err := cl.ProduceSync(context.Background(), &kgo.Record{Key: []byte("k"), Value: v}).FirstErr(); err != nil {
			t.Fatal(err)
		}
	}
	cl.Close()

	s := newTestSink(t, d, cfg, logs)
	stop := runSink(t, cfg, s, nil)
	waitFor(t, "all handled", 10*time.Second, func() bool { return s.skipped.Load() == 4 && s.stored.Load() == 1 })
	stop()
	if countPointersForTenant(t, d, tenant) != 1 {
		t.Fatal("malformed events stored")
	}
	if committed := committedOffsets(t, c); committed != 5 {
		t.Fatalf("committed offsets sum = %d, want 5 (all records, including quarantined ones)", committed)
	}
	q := quarantinedValues(t, d, values[:4]...)
	if len(q) != 4 {
		t.Fatalf("quarantine rows = %d, want 4", len(q))
	}
	for i, row := range q {
		if row.Topic != testTopic || row.Offset != int64(i) || string(row.Value) != string(values[i]) || row.SHA != sha256Hex(values[i]) || row.Reason == "" {
			t.Fatalf("quarantine row %d: %+v", i, row)
		}
	}
	if !strings.Contains(q[0].Reason, "undecodable protobuf") || !strings.Contains(q[3].Reason, "permanent database error") ||
		q[3].EventID == nil || *q[3].EventID != ghost.Metadata.EventId || q[0].EventID != nil {
		t.Fatalf("reasons/ids: %q %q %v", q[0].Reason, q[3].Reason, q[3].EventID)
	}
	l := logs.String()
	if strings.Count(l, "QUARANTINED record") != 4 {
		t.Fatalf("logs:\n%s", l)
	}
	assertNoSecrets(t, l)

	// Redelivery of the same records (same position, same bytes) does not
	// duplicate quarantine rows.
	s2 := newTestSink(t, d, cfg, logs)
	for i, v := range values[:4] {
		if err := s2.handleRecord(context.Background(), &kgo.Record{Topic: testTopic, Partition: q[i].Partition, Offset: int64(i), Value: v}); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(quarantinedValues(t, d, values[:4]...)); n != 4 {
		t.Fatalf("redelivery duplicated quarantine rows: %d", n)
	}
}

// failingDB fails Begin while fail > 0 (simulated database outage).
type failingDB struct {
	inner TxBeginner
	fail  atomic.Bool
}

func (f *failingDB) Begin(ctx context.Context) (pgx.Tx, error) {
	if f.fail.Load() {
		return nil, errors.New("simulated database outage")
	}
	return f.inner.Begin(ctx)
}

// AUD-19 / remediation D: while a malformed record cannot be quarantined
// (database down), its offset is NOT committed; once the database is back
// it is quarantined and only then committed.
func TestSink_QuarantineDurableBeforeOffsetCommit(t *testing.T) {
	d := needDB(t)
	c, logs := newCluster(t), &logBuf{}
	cfg := testConfig(c, nil)
	bad := []byte("not-protobuf-" + randHex(8))
	produceRaw(t, c, "k", bad)
	db := &failingDB{inner: d.writer}
	db.fail.Store(true)
	s := newSink(cfg, db)
	s.logf = logs.logf
	s.backoffInitial, s.backoffMax, s.pollWait = 10*time.Millisecond, 50*time.Millisecond, 200*time.Millisecond
	stop := runSink(t, cfg, s, nil)
	waitFor(t, "quarantine retries", 10*time.Second, func() bool { return strings.Count(logs.String(), "could not be quarantined") >= 3 })
	if committedOffsets(t, c) != 0 || len(quarantinedValues(t, d, bad)) != 0 {
		t.Fatal("offset committed (or row written) while the quarantine write was failing")
	}
	db.fail.Store(false)
	waitFor(t, "quarantined", 10*time.Second, func() bool { return s.skipped.Load() == 1 })
	waitFor(t, "offset committed", 10*time.Second, func() bool { return committedOffsets(t, c) == 1 })
	stop()
	if q := quarantinedValues(t, d, bad); len(q) != 1 || string(q[0].Value) != string(bad) {
		t.Fatalf("quarantine rows: %+v", q)
	}
	if strings.Contains(logs.String(), string(bad)) {
		t.Fatal("record content logged")
	}
}

// AUD-22 (G-7): stored audit records are tenant-isolated under RLS.
func TestSink_TenantIsolation(t *testing.T) {
	d := needDB(t)
	c, logs := newCluster(t), &logBuf{}
	cfg := testConfig(c, nil)
	a, b := seedTenant(t, d), seedTenant(t, d)
	produceRaw(t, c, a, marshalEvent(t, validEvent(t, a, "s", "oidc")), marshalEvent(t, validEvent(t, a, "s", "oidc")))
	produceRaw(t, c, b, marshalEvent(t, validEvent(t, b, "s", "oidc")))
	s := newTestSink(t, d, cfg, logs)
	stop := runSink(t, cfg, s, nil)
	waitFor(t, "3 stored", 10*time.Second, func() bool { return s.stored.Load() == 3 })
	stop()
	count := func(pool interface {
		Begin(context.Context) (pgx.Tx, error)
	}, ctxTenant, rowTenant string) int {
		tx, err := pool.Begin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if _, err := tx.Exec(context.Background(), `SELECT set_config('app.tenant_id', $1, true)`, ctxTenant); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := tx.QueryRow(context.Background(), `SELECT count(*) FROM audit_log_pointers WHERE tenant_id = $1::uuid`, rowTenant).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, pool := range []*struct {
		name string
		p    interface {
			Begin(context.Context) (pgx.Tx, error)
		}
	}{{"fddp_app", d.app}} {
		if got := count(pool.p, b, a); got != 0 {
			t.Fatalf("%s in tenant B sees %d of A's rows", pool.name, got)
		}
		if got := count(pool.p, a, a); got != 2 {
			t.Fatalf("%s in tenant A sees %d of its rows, want 2", pool.name, got)
		}
	}
	// Task 30 (0031): the writer's login reads no pointer at all, whatever
	// app.tenant_id it sets; it only executes its definer functions.
	tx, err := d.writer.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(context.Background(), `SELECT set_config('app.tenant_id', $1, true)`, a); err != nil {
		t.Fatal(err)
	}
	var n int
	err = tx.QueryRow(context.Background(), `SELECT count(*) FROM audit_log_pointers`).Scan(&n)
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Code != "42501" {
		t.Fatalf("fddp_audit_writer reads audit_log_pointers: %v, want 42501", err)
	}
}

// AUD-24: no credentials, tokens or payload content are stored in the
// pointer table or the outbox error column, and the relay+sink logs from
// an end-to-end run with failures contain none either.
func TestSecretsNeverStoredOrLogged(t *testing.T) {
	d := needDB(t)
	c, s3, logs := newCluster(t), newFakeS3(t), &logBuf{}
	cfg := testConfig(c, s3)
	r := newTestRelay(t, d, cfg, logs)
	tenant := seedTenant(t, d)
	id := produceOutbox(t, d, tenant, audit.Principal{TenantID: tenant, Subject: "key-24", AuthMethod: "api_key"}, "t-24")
	s3.setDown(true)
	_, _, _ = r.pass(context.Background()) // failure path logs and stores last_error
	s3.setDown(false)
	if _, _, err := r.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := newTestSink(t, d, cfg, logs)
	stop := runSink(t, cfg, s, nil)
	waitFor(t, "stored", 10*time.Second, func() bool { return s.stored.Load() == 1 })
	stop()

	var dump string
	if err := d.owner.QueryRow(context.Background(), `SELECT coalesce(string_agg(p::text, ' '), '') FROM audit_log_pointers p WHERE tenant_id = $1::uuid`, tenant).Scan(&dump); err != nil {
		t.Fatal(err)
	}
	var lastErrors string
	_ = d.owner.QueryRow(context.Background(), `SELECT coalesce(string_agg(coalesce(last_error, ''), ' '), '') FROM audit_outbox`).Scan(&lastErrors)
	for _, stored := range []string{dump, lastErrors} {
		assertNoSecrets(t, stored)
	}
	for _, o := range s3.allObjects() {
		for _, sec := range []string{testSecretKey, testAccessKey, "Bearer", "password"} {
			if strings.Contains(string(o.body), sec) {
				t.Fatalf("object contains %q", sec)
			}
		}
	}
	if !strings.Contains(logs.String(), "stage=object_get") || len(pointersFor(t, d, id)) != 1 {
		t.Fatalf("expected a logged failure and one stored pointer; logs:\n%s", logs.String())
	}
	assertNoSecrets(t, logs.String())
}
