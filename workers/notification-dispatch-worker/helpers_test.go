package main

// Shared helpers for the dispatch-worker tests.
//
// Integration tests use a REAL local PostgreSQL 16 in a DISPOSABLE scratch
// database (created and dropped by TestMain; migrations 0001–0020 applied
// directly as the owner, 0020 with the relay role renamed to a per-run
// role so the cluster-wide fddp_notification_relay is never altered).
// Webhook receivers are httptest TLS servers, SMTP is the in-repository
// smtptest responder and Kafka is kfake: none of these is evidence for
// the real-infrastructure criteria NS-81–NS-85.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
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
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	delivery "github.com/feature-drift-platform/packages/notification-delivery"
	"github.com/feature-drift-platform/packages/notification-delivery/smtptest"
	eventsv1 "github.com/feature-drift-platform/workers/notification-dispatch-worker/gen/eventsv1"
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

func adminUser() (string, string) {
	return env("POSTGRES_ADMIN_USER", "fddp_dev"), env("POSTGRES_ADMIN_PASSWORD", "fddp_dev_local_only")
}

func appCreds() (string, string) {
	return env("POSTGRES_USER", "fddp_app"), os.Getenv("POSTGRES_PASSWORD")
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func uuid4() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func pgCode(err error) string {
	if pe, ok := err.(*pgconn.PgError); ok {
		return pe.Code
	}
	return ""
}

var pkg struct {
	db, reason, relay string
}

func execAdmin(ctx context.Context, db, sql string) error {
	u, p := adminUser()
	conn, err := pgx.Connect(ctx, testDSN(u, p, db))
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	_, err = conn.Exec(ctx, sql)
	return err
}

func TestMain(m *testing.M) {
	_ = os.Setenv(delivery.EnvironmentVar, "test")
	os.Exit(providerEgressGuard(func() int {
		ctx := context.Background()
		u, p := adminUser()
		admin, err := pgx.Connect(ctx, testDSN(u, p, "postgres"))
		if err != nil {
			pkg.reason = "PostgreSQL unreachable"
			return m.Run()
		}
		defer admin.Close(context.Background())
		pkg.db, pkg.relay = "nw_pkg_"+randHex(4), "nw_relay_"+randHex(4)
		if _, err := admin.Exec(ctx, `CREATE DATABASE `+pkg.db); err != nil {
			pkg.reason, pkg.db = "cannot create scratch database", ""
			return m.Run()
		}
		defer func() {
			_, _ = admin.Exec(context.Background(), `DROP DATABASE IF EXISTS `+pkg.db+` WITH (FORCE)`)
			_, _ = admin.Exec(context.Background(), `DROP ROLE IF EXISTS `+pkg.relay)
		}()
		files, _ := filepath.Glob(filepath.Join("..", "..", "packages", "db-schema", "migrations", "*.sql"))
		sort.Strings(files)
		if len(files) < 20 {
			fmt.Fprintln(os.Stderr, "migrations not found")
			return 1
		}
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				return 1
			}
			sql := string(b)
			if strings.HasPrefix(filepath.Base(f), "0020") {
				sql = strings.ReplaceAll(sql, "fddp_notification_relay", pkg.relay)
			}
			if err := execAdmin(ctx, pkg.db, sql); err != nil {
				fmt.Fprintln(os.Stderr, "migration failed:", filepath.Base(f), errorClass(err))
				return 1
			}
		}
		return m.Run()
	}()))
}

func connectAs(t *testing.T, user, password string) *pgxpool.Pool {
	t.Helper()
	if pkg.db == "" {
		t.Skipf("skipping: %s", pkg.reason)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p, err := pgxpool.New(ctx, testDSN(user, password, pkg.db))
	if err == nil {
		err = p.Ping(ctx)
	}
	if err != nil {
		if p != nil {
			p.Close()
		}
		t.Skipf("skipping: cannot connect as %s: %s", user, errorClass(err))
	}
	t.Cleanup(p.Close)
	return p
}

func ownerPool(t *testing.T) *pgxpool.Pool { u, p := adminUser(); return connectAs(t, u, p) }
func appPool(t *testing.T) *pgxpool.Pool   { u, p := appCreds(); return connectAs(t, u, p) }

func mustExec(t *testing.T, p *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := p.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec: %s (%s)", errorClass(err), strings.Fields(sql)[0])
	}
}

func count(t *testing.T, p *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := p.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("count: %s", errorClass(err))
	}
	return n
}

func testKeyring(t *testing.T) (*delivery.Keyring, string) {
	t.Helper()
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	spec := "k1:" + base64.StdEncoding.EncodeToString(k)
	kr, err := delivery.ParseKeyring(spec, "k1")
	if err != nil {
		t.Fatal(err)
	}
	return kr, spec
}

// ---- logs ----

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}
func (l *logBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.buf.String() }

func (l *logBuffer) lines(event string) []map[string]any {
	var out []map[string]any
	for _, line := range strings.Split(l.String(), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil && m["event"] == event {
			out = append(out, m)
		}
	}
	return out
}

func (l *logBuffer) has(event string) bool { return len(l.lines(event)) > 0 }

func newTestLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// ---- webhook receiver ----

type received struct {
	Header http.Header
	Body   []byte
}

type receiver struct {
	srv    *httptest.Server
	pool   *x509.CertPool
	mu     sync.Mutex
	reqs   []received
	status int
	delay  time.Duration
	header http.Header
	body   []byte
	onReq  func()
}

func newReceiver(t *testing.T) *receiver {
	t.Helper()
	rc := &receiver{status: http.StatusOK}
	rc.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rc.mu.Lock()
		rc.reqs = append(rc.reqs, received{Header: r.Header.Clone(), Body: body})
		status, delay, extra, resp, hook := rc.status, rc.delay, rc.header, rc.body, rc.onReq
		rc.mu.Unlock()
		if hook != nil {
			hook()
		}
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		for k, vs := range extra {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(status)
		_, _ = w.Write(resp)
	}))
	rc.srv.StartTLS()
	t.Cleanup(rc.srv.Close)
	rc.pool = x509.NewCertPool()
	rc.pool.AddCert(rc.srv.Certificate())
	return rc
}

// newReceiverWithCert is a receiver with its own self-signed certificate
// that no test trust pool contains.
func newReceiverWithCert(t *testing.T) *receiver {
	t.Helper()
	cfg, _, err := smtptest.SelfSignedTLS()
	if err != nil {
		t.Fatal(err)
	}
	rc := &receiver{status: http.StatusOK}
	rc.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc.mu.Lock()
		rc.reqs = append(rc.reqs, received{Header: r.Header.Clone()})
		rc.mu.Unlock()
	}))
	rc.srv.TLS = cfg
	rc.srv.StartTLS()
	t.Cleanup(rc.srv.Close)
	return rc
}

func (rc *receiver) set(status int, delay time.Duration, hdr http.Header) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.status, rc.delay, rc.header = status, delay, hdr
}

func (rc *receiver) requests() []received {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return append([]received(nil), rc.reqs...)
}

func (rc *receiver) port() string {
	_, p, _ := net.SplitHostPort(rc.srv.Listener.Addr().String())
	return p
}

// fakeDNS answers every A query with ip (rebinding test).
func fakeDNS(t *testing.T, ip [4]byte) *net.Resolver {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			q := buf[:n]
			if n < 12 {
				continue
			}
			i := 12
			for i < n && q[i] != 0 {
				i += int(q[i]) + 1
			}
			if i+5 > n {
				continue
			}
			qtype := binary.BigEndian.Uint16(q[i+1:])
			question := q[12 : i+5]
			resp := make([]byte, 12, 64+len(question))
			copy(resp, q[:2])
			binary.BigEndian.PutUint16(resp[2:], 0x8180)
			binary.BigEndian.PutUint16(resp[4:], 1)
			if qtype == 1 {
				binary.BigEndian.PutUint16(resp[6:], 1)
			}
			resp = append(resp, question...)
			if qtype == 1 {
				resp = append(resp, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 0, 0, 4, ip[0], ip[1], ip[2], ip[3])
			}
			_, _ = pc.WriteTo(resp, addr)
		}
	}()
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "udp", pc.LocalAddr().String())
	}}
}

// ---- SMTP ----

func newSMTP(t *testing.T) (*smtptest.Server, delivery.SMTPConfig) {
	t.Helper()
	tlsCfg, pool, err := smtptest.SelfSignedTLS()
	if err != nil {
		t.Fatal(err)
	}
	s, err := smtptest.Start(tlsCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	host, port := s.Addr()
	return s, delivery.SMTPConfig{Host: host, Port: port, From: "alerts@fddp.example", MessageIDDomain: "fddp.example",
		RequireSTARTTLS: true, TLSConfig: &tls.Config{RootCAs: pool, ServerName: host, MinVersion: tls.VersionTLS12}}
}

// ---- TCP proxy for database outages ----

type pgProxy struct {
	ln     net.Listener
	mu     sync.Mutex
	isDown bool
	conns  map[net.Conn]struct{}
}

func newPGProxy(t *testing.T) *pgProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &pgProxy{ln: ln, conns: map[net.Conn]struct{}{}}
	target := env("POSTGRES_HOST", "localhost") + ":" + env("POSTGRES_PORT", "5432")
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			if p.isDown {
				p.mu.Unlock()
				_ = c.Close()
				continue
			}
			up, err := net.Dial("tcp", target)
			if err != nil {
				p.mu.Unlock()
				_ = c.Close()
				continue
			}
			p.conns[c], p.conns[up] = struct{}{}, struct{}{}
			p.mu.Unlock()
			go func() { _, _ = io.Copy(up, c); _ = up.Close(); _ = c.Close() }()
			go func() { _, _ = io.Copy(c, up); _ = up.Close(); _ = c.Close() }()
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); p.down() })
	return p
}

func (p *pgProxy) down() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.isDown = true
	for c := range p.conns {
		_ = c.Close()
	}
	p.conns = map[net.Conn]struct{}{}
}

func (p *pgProxy) up() { p.mu.Lock(); p.isDown = false; p.mu.Unlock() }

func (p *pgProxy) pool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if pkg.db == "" {
		t.Skip(pkg.reason)
	}
	u, pw := appCreds()
	_, port, _ := net.SplitHostPort(p.ln.Addr().String())
	dsn := url.URL{Scheme: "postgres", User: url.UserPassword(u, pw), Host: "127.0.0.1:" + port, Path: "/" + pkg.db, RawQuery: "sslmode=disable&connect_timeout=2"}
	pool, err := pgxpool.New(context.Background(), dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// openTxCount counts fddp_app backends with an open transaction (NS-51).
func openTxCount(owner *pgxpool.Pool) int {
	u, _ := appCreds()
	var n int
	_ = owner.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE datname = $1 AND usename = $2 AND xact_start IS NOT NULL`,
		pkg.db, u).Scan(&n)
	return n
}

// ---- dispatch fixture ----

type env20 struct {
	t      *testing.T
	owner  *pgxpool.Pool
	app    *pgxpool.Pool
	keys   *delivery.Keyring
	tenant string
	ver    string
	rcv    *receiver
	smtp   *smtptest.Server
	logs   *logBuffer
	w      *worker
}

func newEnv(t *testing.T) *env20 {
	t.Helper()
	e := &env20{t: t, owner: ownerPool(t), app: appPool(t), rcv: newReceiver(t), logs: &logBuffer{}}
	e.keys, _ = testKeyring(t)
	var smtpCfg delivery.SMTPConfig
	e.smtp, smtpCfg = newSMTP(t)
	e.tenant = e.newTenant()
	eg, err := delivery.NewEgressPolicy("", true)
	if err != nil {
		t.Fatal(err)
	}
	eg.RootCAs = e.rcv.pool
	e.w = &worker{pool: e.app, keys: e.keys, webhook: delivery.NewWebhookClient(eg), mail: delivery.NewMailer(smtpCfg), log: newTestLogger(e.logs),
		dbTimeout: 10 * time.Second, claimTTL: time.Minute, claimPoll: 20 * time.Millisecond, claimPollMax: 200 * time.Millisecond, sendTO: 2 * time.Second, commitTimeout: 5 * time.Second,
		maxPoll: 50, backoffMin: 10 * time.Millisecond, backoffMax: 100 * time.Millisecond, sleep: sleepCtx, now: time.Now,
		rnd: func(n int64) int64 { return n - 1 }}
	return e
}

func (e *env20) newTenant() string {
	tenant, model := uuid4(), uuid4()
	e.ver = uuid4()
	mustExec(e.t, e.owner, `INSERT INTO tenants (id, name, tier, region) VALUES ($1::uuid, $2, 'standard', 'us-east-1')`, tenant, "nw-"+tenant)
	mustExec(e.t, e.owner, `INSERT INTO models (id, tenant_id, name) VALUES ($1::uuid, $2::uuid, 'm')`, model, tenant)
	mustExec(e.t, e.owner, `INSERT INTO model_versions (id, model_id, tenant_id, version_label, feature_schema, status)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'v1', '{"age":"number"}'::jsonb, 'active')`, e.ver, model, tenant)
	return tenant
}

func (e *env20) alert(tenant string) string {
	id, rule := uuid4(), uuid4()
	var ver string
	_ = e.owner.QueryRow(context.Background(), `SELECT id::text FROM model_versions WHERE tenant_id = $1::uuid LIMIT 1`, tenant).Scan(&ver)
	mustExec(e.t, e.owner, `INSERT INTO alert_rules (id, model_version_id, tenant_id, feature_name, metric_type, threshold, comparison, enabled)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'age', 'psi', 0.2, 'gt', true)`, rule, ver, tenant)
	mustExec(e.t, e.owner, `INSERT INTO alerts (id, alert_rule_id, tenant_id, severity, status) VALUES ($1::uuid, $2::uuid, $3::uuid, 'critical', 'new')`, id, rule, tenant)
	return id
}

// channel inserts a channel; webhook channels get a sealed secret.
func (e *env20) channel(tenant, typ, target string, verified, disabled bool) (id, secret string) {
	id = uuid4()
	var cfg, ct []byte
	var kid *string
	if typ == "email" {
		cfg, _ = json.Marshal(map[string]string{"recipient": target})
	} else {
		cfg, _ = json.Marshal(map[string]string{"url": target})
		secret, _ = delivery.NewSigningSecret()
		var k string
		var err error
		if ct, k, err = e.keys.Seal(tenant, id, []byte(secret)); err != nil {
			e.t.Fatal(err)
		}
		kid = &k
	}
	var disabledAt *time.Time
	if disabled {
		n := time.Now()
		disabledAt = &n
	}
	mustExec(e.t, e.owner, `INSERT INTO notification_channels (id, tenant_id, type, config, verified, disabled_at, secret_ciphertext, secret_key_id)
		VALUES ($1::uuid, $2::uuid, $3, $4::jsonb, $5, $6, $7, $8)`, id, tenant, typ, cfg, verified, disabledAt, ct, kid)
	return id, secret
}

type dispatchRow struct {
	nid, alertEvent, alert, channel, typ, tenant string
}

const plantedFeature = "planted_feature_name_9d1"

// dispatch inserts a pending dispatch row (as the router would) for the
// channel; returns it.
func (e *env20) dispatch(tenant, channel, typ string) dispatchRow {
	d := dispatchRow{alertEvent: uuid4(), alert: e.alert(tenant), channel: channel, typ: typ, tenant: tenant}
	d.nid = delivery.NotificationID(d.alertEvent, channel)
	snap, _ := json.Marshal(map[string]any{"event_id": d.alertEvent, "alert_id": d.alert, "alert_rule_id": uuid4(), "model_id": uuid4(),
		"model_version_id": uuid4(), "feature_name": plantedFeature, "metric_type": "psi", "threshold": 0.2, "observed_value": 0.37,
		"consecutive_breach_count": 3, "severity": "critical", "status": "new", "occurred_at": "2026-10-07T12:05:00Z"})
	mustExec(e.t, e.owner, `INSERT INTO notification_dispatches (id, tenant_id, alert_id, alert_event_id, notification_channel_id, channel_type, alert_snapshot)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6, $7::jsonb)`, d.nid, tenant, d.alert, d.alertEvent, channel, typ, snap)
	return d
}

// record builds the NotificationDispatchEvent record of attempt n.
func (d dispatchRow) record(t *testing.T, attempt int, trace string) *kgo.Record {
	t.Helper()
	ct := eventsv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK
	if d.typ == "email" {
		ct = eventsv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL
	}
	ev := &eventsv1.NotificationDispatchEvent{
		Metadata:       &eventsv1.EventMetadata{EventId: delivery.DispatchEventID(d.nid, attempt), TenantId: d.tenant, TraceId: trace, OccurredAt: timestamppb.Now()},
		NotificationId: d.nid, AlertId: d.alert, NotificationChannelId: d.channel, ChannelType: ct, AttemptNumber: int32(attempt),
	}
	b, err := proto.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	return &kgo.Record{Topic: DispatchTopic, Partition: 0, Offset: int64(attempt), Key: delivery.DispatchRecordKey(d.tenant, d.channel), Value: b}
}

type dispatchState struct {
	status, code    string
	attempts        int
	next, delivered *time.Time
	claimed         *time.Time
}

func (e *env20) state(nid string) dispatchState {
	var s dispatchState
	var code *string
	if err := e.owner.QueryRow(context.Background(), `SELECT status, last_result_code, attempts, next_attempt_at, delivered_at, claimed_until
		FROM notification_dispatches WHERE id = $1::uuid`, nid).Scan(&s.status, &code, &s.attempts, &s.next, &s.delivered, &s.claimed); err != nil {
		e.t.Fatalf("state: %s", errorClass(err))
	}
	if code != nil {
		s.code = *code
	}
	return s
}

func (e *env20) outboxRows(nid string) int {
	return count(e.t, e.owner, `SELECT count(*) FROM notification_outbox WHERE notification_id = $1::uuid`, nid)
}

func (e *env20) handle(r *kgo.Record) {
	e.t.Helper()
	if err := e.w.handle(context.Background(), r); err != nil {
		e.t.Fatalf("handle: %v", err)
	}
}

func (e *env20) webhookChannel(path string) (string, string) {
	return e.channel(e.tenant, "webhook", e.rcv.srv.URL+path, true, false)
}
