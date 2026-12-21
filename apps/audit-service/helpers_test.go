package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	"github.com/feature-drift-platform/packages/audit"

	eventsv1 "github.com/feature-drift-platform/apps/audit-service/gen/eventsv1"
)

// Obviously-fake test credentials (never real secrets).
const (
	testAccessKey = "AKIDTESTONLYNOTREAL0002"
	testSecretKey = "test-only-audit-secret-NOT-REAL-0123456789"
	testTopic     = "audit.events"
	testBucket    = "fddp-audit"
)

// ---- PostgreSQL: one scratch database per test binary ----
//
// Environment (local-stack conventions, as in packages/audit):
//
//	POSTGRES_HOST / POSTGRES_PORT                  (localhost / 5432)
//	POSTGRES_PASSWORD                              fddp_app password
//	POSTGRES_ADMIN_USER / POSTGRES_ADMIN_PASSWORD  table owner (fddp_dev)
//	AUDIT_TEST_RELAY_PASSWORD / AUDIT_TEST_WRITER_PASSWORD
//
// TestMain creates an empty database, applies every OLTP migration as the
// owner, runs the tests and drops it. audit_log_pointers is append-only,
// so tests never share rows with the developer's fddp database.

type testDB struct {
	name                      string
	owner, app, relay, writer *pgxpool.Pool
}

var (
	tdb       *testDB
	tdbReason string
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func testDSN(user, password, db string) string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(user, password),
		Host: env("POSTGRES_HOST", "localhost") + ":" + env("POSTGRES_PORT", "5432"), Path: "/" + db, RawQuery: "sslmode=disable"}
	return u.String()
}

func adminUser() string     { return env("POSTGRES_ADMIN_USER", "fddp_dev") }
func adminPassword() string { return env("POSTGRES_ADMIN_PASSWORD", "fddp_dev_local_only") }

func TestMain(m *testing.M) {
	cleanup, err := setupDB()
	if err != nil {
		tdbReason = err.Error()
	}
	code := m.Run()
	if cleanup != nil {
		cleanup()
	}
	os.Exit(code)
}

func setupDB() (func(), error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, testDSN(adminUser(), adminPassword(), "postgres"))
	if err != nil {
		return nil, fmt.Errorf("PostgreSQL unreachable as %s: %v", adminUser(), err)
	}
	defer admin.Close(context.Background())
	name := "aud_svc_test_" + randHex(4)
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		return nil, fmt.Errorf("create scratch database: %v", err)
	}
	drop := func() {
		c, err := pgx.Connect(context.Background(), testDSN(adminUser(), adminPassword(), "postgres"))
		if err == nil {
			_, _ = c.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
			c.Close(context.Background())
		}
	}
	files, _ := filepath.Glob(filepath.Join("..", "..", "packages", "db-schema", "migrations", "*.sql"))
	sort.Strings(files)
	if len(files) < 17 {
		drop()
		return nil, fmt.Errorf("found %d migrations, want >= 17", len(files))
	}
	owner, err := pgx.Connect(ctx, testDSN(adminUser(), adminPassword(), name))
	if err != nil {
		drop()
		return nil, err
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err == nil {
			_, err = owner.Exec(ctx, string(b))
		}
		if err != nil {
			owner.Close(context.Background())
			drop()
			return nil, fmt.Errorf("migration %s: %v", filepath.Base(f), err)
		}
	}
	owner.Close(context.Background())

	t := &testDB{name: name}
	pools := []struct {
		p              **pgxpool.Pool
		user, password string
	}{
		{&t.owner, adminUser(), adminPassword()},
		{&t.app, env("POSTGRES_USER", "fddp_app"), os.Getenv("POSTGRES_PASSWORD")},
		{&t.relay, "fddp_audit_relay", env("AUDIT_TEST_RELAY_PASSWORD", "fddp_audit_relay_local_only")},
		{&t.writer, "fddp_audit_writer", env("AUDIT_TEST_WRITER_PASSWORD", "fddp_audit_writer_local_only")},
	}
	closeAll := func() {
		for _, p := range pools {
			if *p.p != nil {
				(*p.p).Close()
			}
		}
	}
	for _, p := range pools {
		pool, err := pgxpool.New(ctx, testDSN(p.user, p.password, name))
		if err == nil {
			err = pool.Ping(ctx)
		}
		if err != nil {
			if pool != nil {
				pool.Close()
			}
			closeAll()
			drop()
			return nil, fmt.Errorf("connect as %s: %v", p.user, err)
		}
		*p.p = pool
	}
	tdb = t
	return func() { closeAll(); drop() }, nil
}

func needDB(t *testing.T) *testDB {
	t.Helper()
	if tdb == nil {
		t.Skipf("skipping: no test database (%s)", tdbReason)
	}
	return tdb
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func newUUID(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func seedTenant(t *testing.T, d *testDB) string {
	t.Helper()
	id := newUUID(t)
	if _, err := d.owner.Exec(context.Background(),
		`INSERT INTO tenants (id, name, tier, region) VALUES ($1::uuid, $2, 'standard', 'us-east-1')`, id, "audit-svc-"+id); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	// Tests run sequentially and every relay pass reads all tenants'
	// unpublished rows, so leave none behind for the next test.
	t.Cleanup(func() {
		_, _ = d.owner.Exec(context.Background(), `UPDATE audit_outbox SET published_at = now() WHERE tenant_id = $1::uuid AND published_at IS NULL`, id)
	})
	return id
}

func seedUser(t *testing.T, d *testDB, tenant, ssoSubject string) string {
	t.Helper()
	var id string
	if err := d.owner.QueryRow(context.Background(),
		`INSERT INTO users (tenant_id, email, role, sso_subject) VALUES ($1::uuid, $2, 'admin', $3) RETURNING id::text`,
		tenant, randHex(6)+"@example.test", ssoSubject).Scan(&id); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	return id
}

// payloadMarker is embedded in every test payload; AUD-24 asserts it never
// appears in any log line.
const payloadMarker = "payload-marker-7f3a"

// produceOutbox records one audit event the way a producing service does:
// a tenant transaction as fddp_app calling packages/audit. Returns the
// event id.
func produceOutbox(t *testing.T, d *testDB, tenant string, p audit.Principal, traceID string) string {
	t.Helper()
	ctx := audit.WithTraceID(context.Background(), traceID)
	tx, err := d.app.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant); err != nil {
		t.Fatal(err)
	}
	rid := newUUID(t)
	id, err := audit.NewRecorder().Record(ctx, tx, p, audit.Event{
		Action: "model.created", ResourceType: "model", ResourceID: rid, Summary: "Model created",
		After: []byte(fmt.Sprintf(`{"id":%q,"name":%q}`, rid, payloadMarker)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return id
}

func oidc(tenant, sub string) audit.Principal {
	return audit.Principal{TenantID: tenant, Subject: sub, AuthMethod: "oidc"}
}

type outboxState struct {
	Published   bool
	Quarantined bool
	Attempts    int
	LastError   string
	Payload     []byte
	SHA         string
	Occurred    time.Time
}

func readOutbox(t *testing.T, d *testDB, eventID string) outboxState {
	t.Helper()
	var s outboxState
	var lastErr *string
	if err := d.owner.QueryRow(context.Background(), `SELECT published_at IS NOT NULL, quarantined_at IS NOT NULL, attempts, last_error, payload, payload_sha256, occurred_at
		FROM audit_outbox WHERE event_id = $1::uuid`, eventID).Scan(&s.Published, &s.Quarantined, &s.Attempts, &lastErr, &s.Payload, &s.SHA, &s.Occurred); err != nil {
		t.Fatalf("read outbox %s: %v", eventID, err)
	}
	if lastErr != nil {
		s.LastError = *lastErr
	}
	return s
}

type quarantineRow struct {
	Topic, Reason, SHA string
	Partition          int32
	Offset             int64
	Value              []byte
	EventID, TenantID  *string
}

// quarantinedValues returns the audit_sink_quarantine rows whose record
// value is one of values (rows are matched by digest, so tests sharing the
// scratch database never see each other's rows).
func quarantinedValues(t *testing.T, d *testDB, values ...[]byte) []quarantineRow {
	t.Helper()
	var shas []string
	for _, v := range values {
		shas = append(shas, sha256Hex(v))
	}
	rows, err := d.owner.Query(context.Background(), `SELECT topic, reason, record_sha256, kafka_partition, kafka_offset, record_value, event_id, tenant_id
		FROM audit_sink_quarantine WHERE record_sha256 = ANY($1) ORDER BY kafka_offset`, shas)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []quarantineRow
	for rows.Next() {
		var q quarantineRow
		if err := rows.Scan(&q.Topic, &q.Reason, &q.SHA, &q.Partition, &q.Offset, &q.Value, &q.EventID, &q.TenantID); err != nil {
			t.Fatal(err)
		}
		out = append(out, q)
	}
	return out
}

// committedOffsets sums the consumer group's committed offsets.
func committedOffsets(t *testing.T, c *kfake.Cluster) int64 {
	t.Helper()
	ac, err := kgo.NewClient(kgo.SeedBrokers(c.ListenAddrs()...))
	if err != nil {
		t.Fatal(err)
	}
	defer ac.Close()
	offs, err := kadm.NewClient(ac).FetchOffsets(context.Background(), ConsumerGroup)
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	offs.Each(func(o kadm.OffsetResponse) {
		if o.At > 0 {
			n += o.At
		}
	})
	return n
}

type pointerRow struct {
	TenantID, EventRef, Summary, Action, ResourceType, ResourceID string
	ActorSubject, ActorType, SHA                                  string
	ActorID                                                       *string
	OccurredAt                                                    *time.Time
}

func pointersFor(t *testing.T, d *testDB, eventID string) []pointerRow {
	t.Helper()
	rows, err := d.owner.Query(context.Background(), `SELECT tenant_id::text, event_ref, summary, action, resource_type, resource_id,
		actor_subject, actor_type, payload_sha256, actor_id::text, occurred_at FROM audit_log_pointers WHERE event_id = $1::uuid`, eventID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []pointerRow
	for rows.Next() {
		var r pointerRow
		if err := rows.Scan(&r.TenantID, &r.EventRef, &r.Summary, &r.Action, &r.ResourceType, &r.ResourceID,
			&r.ActorSubject, &r.ActorType, &r.SHA, &r.ActorID, &r.OccurredAt); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func countPointersForTenant(t *testing.T, d *testDB, tenant string) int {
	t.Helper()
	var n int
	if err := d.owner.QueryRow(context.Background(), `SELECT count(*) FROM audit_log_pointers WHERE tenant_id = $1::uuid`, tenant).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// ---- Kafka: in-process kfake cluster (SIMULATED broker) ----
//
// kfake speaks the Kafka wire protocol over TCP and is the repository's
// convention for broker tests (see workers/archival-worker). It is not a
// substitute for a real Kafka broker.

func newCluster(t *testing.T, opts ...kfake.Opt) *kfake.Cluster {
	t.Helper()
	c, err := kfake.NewCluster(append([]kfake.Opt{kfake.NumBrokers(1), kfake.SeedTopics(3, testTopic)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func testConfig(c *kfake.Cluster, s3 *fakeS3) config {
	cfg := config{
		RelayEnabled: true, SinkEnabled: true,
		KafkaBootstrapServers: c.ListenAddrs(), Topic: testTopic, Partitions: 3, ReplicationFactor: 1,
		DeliveryTimeout: 3 * time.Second, UploadTimeout: 3 * time.Second,
		S3Region: "us-east-1", Bucket: testBucket, AccessKeyID: testAccessKey, SecretAccessKey: testSecretKey, ForcePathStyle: true,
		RelayBatchSize: 100, RelayPollInterval: 50 * time.Millisecond,
	}
	if s3 != nil {
		cfg.S3Endpoint = s3.srv.URL
	}
	return cfg
}

// newTestRelay builds a relay on the real relay pool, a fake S3 store
// (bucket ensured) and a real franz-go producer to the kfake cluster.
func newTestRelay(t *testing.T, d *testDB, cfg config, logs *logBuf) *relay {
	t.Helper()
	store := newS3Store(cfg, nil, 1)
	if _, err := store.EnsureBucket(context.Background()); err != nil {
		t.Fatal(err)
	}
	cl, err := newProducerClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cl.Close)
	r := newRelay(cfg, d.relay, store, &kafkaPublisher{client: cl, topic: cfg.Topic})
	r.logf = logs.logf
	r.backoffInitial, r.backoffMax = 10*time.Millisecond, 50*time.Millisecond
	return r
}

func newTestSink(t *testing.T, d *testDB, cfg config, logs *logBuf) *sink {
	t.Helper()
	s := newSink(cfg, d.writer)
	s.logf = logs.logf
	s.backoffInitial, s.backoffMax = 10*time.Millisecond, 50*time.Millisecond
	s.pollWait = 200 * time.Millisecond
	return s
}

// runSink runs the sink in the consumer group until stop() is called; it
// returns stop, which cancels the loop, closes the client and waits.
func runSink(t *testing.T, cfg config, s *sink, cm func(*kgo.Client) committer) (stop func()) {
	t.Helper()
	cl, err := newConsumerClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var c committer = cl
	if cm != nil {
		c = cm(cl)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.run(ctx, cl, c)
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			<-done
			cl.Close()
		})
	}
	t.Cleanup(stop)
	return stop
}

// consumeAll reads every record currently in the topic (no group).
func consumeAll(t *testing.T, c *kfake.Cluster, want int) []*kgo.Record {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(c.ListenAddrs()...), kgo.ConsumeTopics(testTopic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	var out []*kgo.Record
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		f := cl.PollFetches(ctx)
		cancel()
		f.EachRecord(func(r *kgo.Record) { out = append(out, r) })
		if len(out) >= want {
			// Give stray duplicates a moment to show up too.
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			cl.PollFetches(ctx).EachRecord(func(r *kgo.Record) { out = append(out, r) })
			cancel()
			break
		}
	}
	return out
}

func produceRaw(t *testing.T, c *kfake.Cluster, key string, values ...[]byte) {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(c.ListenAddrs()...), kgo.DefaultProduceTopic(testTopic))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	for _, v := range values {
		if err := cl.ProduceSync(context.Background(), &kgo.Record{Key: []byte(key), Value: v}).FirstErr(); err != nil {
			t.Fatal(err)
		}
	}
}

func marshalEvent(t *testing.T, ev *eventsv1.AuditEvent) []byte {
	t.Helper()
	b, err := proto.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// ---- logs ----

type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(&l.b, format+"\n", args...)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// assertNoSecrets is AUD-24's log check: no credentials, no DSNs and no
// payload content in captured logs.
func assertNoSecrets(t *testing.T, logs string) {
	t.Helper()
	for _, s := range []string{testSecretKey, testAccessKey, payloadMarker, adminPassword(),
		env("AUDIT_TEST_RELAY_PASSWORD", "fddp_audit_relay_local_only"), env("AUDIT_TEST_WRITER_PASSWORD", "fddp_audit_writer_local_only"),
		"postgres://", "Authorization", "Bearer"} {
		if s != "" && strings.Contains(logs, s) {
			t.Fatalf("logs contain forbidden content %q:\n%s", s, logs)
		}
	}
	if p := os.Getenv("POSTGRES_PASSWORD"); p != "" && strings.Contains(logs, p) {
		t.Fatal("logs contain the fddp_app password")
	}
}

// ---- in-process S3-compatible fake (SIMULATED object storage) ----
//
// Path-style subset of the S3 REST API the relay uses: HeadBucket,
// CreateBucket, GetObject, PutObject, with x-amz-meta-* metadata. It does
// not verify SigV4 signatures. It is a stand-in for MinIO, not a
// substitute for it. down=true answers every request with 503.

type fakeS3 struct {
	mu          sync.Mutex
	buckets     map[string]map[string]fakeObject
	down        bool
	putCount    int
	authHeaders int
	srv         *httptest.Server
}

type fakeObject struct {
	body []byte
	meta map[string]string
}

func newFakeS3(t *testing.T) *fakeS3 {
	f := &fakeS3{buckets: map[string]map[string]fakeObject{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func s3Err(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, code)
}

func (f *fakeS3) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		s3Err(w, http.StatusServiceUnavailable, "ServiceUnavailable")
		return
	}
	if strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256") {
		f.authHeaders++
	}
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)
	bucket, key := parts[0], ""
	if len(parts) == 2 {
		key = parts[1]
	}
	objs, exists := f.buckets[bucket]
	switch {
	case key == "" && r.Method == http.MethodHead:
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	case key == "" && r.Method == http.MethodPut:
		if exists {
			s3Err(w, http.StatusConflict, "BucketAlreadyOwnedByYou")
			return
		}
		f.buckets[bucket] = map[string]fakeObject{}
		w.WriteHeader(http.StatusOK)
	case key != "" && r.Method == http.MethodPut:
		if !exists {
			s3Err(w, http.StatusNotFound, "NoSuchBucket")
			return
		}
		body, _ := io.ReadAll(r.Body)
		meta := map[string]string{}
		for k, v := range r.Header {
			if lk := strings.ToLower(k); strings.HasPrefix(lk, "x-amz-meta-") && len(v) > 0 {
				meta[strings.TrimPrefix(lk, "x-amz-meta-")] = v[0]
			}
		}
		objs[key] = fakeObject{body: body, meta: meta}
		f.putCount++
		w.Header().Set("ETag", `"fake"`)
		w.WriteHeader(http.StatusOK)
	case key != "" && r.Method == http.MethodGet:
		if !exists {
			s3Err(w, http.StatusNotFound, "NoSuchBucket")
			return
		}
		o, ok := objs[key]
		if !ok {
			s3Err(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		for k, v := range o.meta {
			w.Header().Set("X-Amz-Meta-"+k, v)
		}
		_, _ = w.Write(o.body)
	default:
		s3Err(w, http.StatusNotImplemented, "NotImplemented")
	}
}

func (f *fakeS3) object(key string) (fakeObject, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.buckets[testBucket][key]
	return o, ok
}

func (f *fakeS3) setObject(key string, body []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.buckets[testBucket] == nil {
		f.buckets[testBucket] = map[string]fakeObject{}
	}
	f.buckets[testBucket][key] = fakeObject{body: body, meta: map[string]string{}}
}

func (f *fakeS3) setDown(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = v
}

func (f *fakeS3) puts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.putCount
}

func (f *fakeS3) allObjects() map[string]fakeObject {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]fakeObject{}
	for k, v := range f.buckets[testBucket] {
		out[k] = v
	}
	return out
}
