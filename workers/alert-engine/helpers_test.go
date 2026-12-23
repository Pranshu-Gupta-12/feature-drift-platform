package main

// Shared helpers for the integration tests. Integration tests run against
// a real PostgreSQL with OLTP migrations 0001–0019 applied
// (packages/db-schema/migrate.sh) and skip, never fail, when no database is
// reachable. Environment (local-stack conventions):
//
//	POSTGRES_HOST / POSTGRES_PORT / POSTGRES_DB    (localhost / 5432 / fddp)
//	POSTGRES_USER / POSTGRES_PASSWORD              runtime role (fddp_app)
//	POSTGRES_ADMIN_USER / POSTGRES_ADMIN_PASSWORD  table owner (fddp_dev)
//	ALERT_ENGINE_TEST_RELAY_PASSWORD               fddp_alert_relay password

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/feature-drift-platform/workers/alert-engine/gen/eventsv1"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func testDSN(user, password, db string) string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(user, password),
		Host: env("POSTGRES_HOST", "localhost") + ":" + env("POSTGRES_PORT", "5432"), Path: "/" + db,
		RawQuery: "sslmode=disable"}
	return u.String()
}

func adminUser() (string, string) {
	return env("POSTGRES_ADMIN_USER", "fddp_dev"), env("POSTGRES_ADMIN_PASSWORD", "fddp_dev_local_only")
}

func appCreds() (string, string) {
	return env("POSTGRES_USER", "fddp_app"), os.Getenv("POSTGRES_PASSWORD")
}

func relayCreds() (string, string) {
	return relayRole, env("ALERT_ENGINE_TEST_RELAY_PASSWORD", "fddp_alert_relay_local_only")
}

// rulesCreds is the Alert Rule Service's login (Task 22, 0024). Tests that
// imitate Task 18's PATCH/DELETE use it: the evaluator login cannot write rules.
func rulesCreds() (string, string) {
	return env("ALERT_ENGINE_TEST_RULES_USER", "fddp_alert_rules"), env("ALERT_ENGINE_TEST_RULES_PASSWORD", "fddp_alert_rules_local_only")
}

func rulesPool(t *testing.T, db string) *pgxpool.Pool {
	u, p := rulesCreds()
	return connectAs(t, u, p, db)
}

func connectAs(t *testing.T, user, password, db string) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	p, err := pgxpool.New(ctx, testDSN(user, password, db))
	if err == nil {
		err = p.Ping(ctx)
	}
	if err != nil {
		if p != nil {
			p.Close()
		}
		t.Skipf("skipping: cannot connect as %s to %s: %v", user, db, err)
	}
	t.Cleanup(p.Close)
	return p
}

func sharedDB() string { return env("POSTGRES_DB", "fddp") }

func appPool(t *testing.T, db string) *pgxpool.Pool {
	u, p := appCreds()
	return connectAs(t, u, p, db)
}

func ownerPool(t *testing.T, db string) *pgxpool.Pool {
	u, p := adminUser()
	return connectAs(t, u, p, db)
}

func relayPool(t *testing.T, db string) *pgxpool.Pool {
	u, p := relayCreds()
	return connectAs(t, u, p, db)
}

func uuid4(t *testing.T) string {
	t.Helper()
	var b [16]byte
	if _, err := io.ReadFull(rand.Reader, b[:]); err != nil {
		t.Fatal(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func pgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func migrationFiles(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(repoRoot(t), "packages", "db-schema", "migrations", "*.sql"))
	if err != nil || len(files) < 19 {
		t.Fatalf("migrations: %v (%d files)", err, len(files))
	}
	sort.Strings(files)
	return files
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func migration0019(t *testing.T) string {
	return readFile(t, filepath.Join(repoRoot(t), "packages", "db-schema", "migrations", "0019_alert_engine_state.sql"))
}

// scratchDB creates an empty database owned by the admin role and drops it
// at cleanup. Returns its name and an admin pool on the postgres database.
func scratchDB(t *testing.T) (string, *pgxpool.Pool) {
	t.Helper()
	u, p := adminUser()
	admin := connectAs(t, u, p, "postgres")
	name := "ae_test_" + strings.ReplaceAll(uuid4(t)[:8], "-", "")
	if _, err := admin.Exec(context.Background(), `CREATE DATABASE `+name); err != nil {
		t.Fatalf("create scratch db: %v", err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`) })
	return name, admin
}

// execSQL runs a multi-statement script as the admin role on db.
func execSQL(t *testing.T, db, sql string) error {
	t.Helper()
	u, p := adminUser()
	conn, err := pgx.Connect(context.Background(), testDSN(u, p, db))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	_, err = conn.Exec(context.Background(), sql)
	return err
}

// applyMigrations applies every migration whose basename sorts before
// upTo (or all when upTo is "") directly, as the owner.
func applyMigrations(t *testing.T, db, upTo string) {
	t.Helper()
	for _, f := range migrationFiles(t) {
		if upTo != "" && filepath.Base(f) >= upTo {
			break
		}
		if err := execSQL(t, db, readFile(t, f)); err != nil {
			t.Fatalf("%s: %v", filepath.Base(f), err)
		}
	}
}

// runMigrate runs packages/db-schema/migrate.sh (or a copy) against db.
func runMigrate(t *testing.T, script, db string) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("psql"); err != nil {
		t.Skip("skipping: psql not available")
	}
	u, p := adminUser()
	cmd := exec.Command("bash", script)
	cmd.Env = append(os.Environ(),
		"POSTGRES_HOST="+env("POSTGRES_HOST", "localhost"), "POSTGRES_PORT="+env("POSTGRES_PORT", "5432"),
		"POSTGRES_USER="+u, "POSTGRES_PASSWORD="+p, "POSTGRES_DB="+db)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// fixture is one tenant with a model, a version and helpers to create
// rules, all written as the table owner.
type fixture struct {
	t       *testing.T
	owner   *pgxpool.Pool
	tenant  string
	model   string
	version string
}

func newFixture(t *testing.T, owner *pgxpool.Pool) *fixture {
	t.Helper()
	ctx := context.Background()
	f := &fixture{t: t, owner: owner, tenant: uuid4(t), model: uuid4(t), version: uuid4(t)}
	if _, err := owner.Exec(ctx, `INSERT INTO tenants (id, name, tier, region) VALUES ($1::uuid, $2, 'standard', 'us-east-1')`,
		f.tenant, "ae-test-"+f.tenant); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO models (id, tenant_id, name) VALUES ($1::uuid, $2::uuid, $3)`,
		f.model, f.tenant, "ae-model-"+f.model[:8]); err != nil {
		t.Fatalf("seed model: %v", err)
	}
	f.version = f.addVersion("v1", "active")
	return f
}

func (f *fixture) addVersion(label, status string) string {
	f.t.Helper()
	id := uuid4(f.t)
	if _, err := f.owner.Exec(context.Background(),
		`INSERT INTO model_versions (id, model_id, tenant_id, version_label, feature_schema, status)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, $4, '{"age":"number","city":"string"}'::jsonb, $5)`,
		id, f.model, f.tenant, label, status); err != nil {
		f.t.Fatalf("seed version: %v", err)
	}
	return id
}

type ruleSpec struct {
	version, feature, metric, comparison string
	threshold                            float64
	window                               *string
	enabled                              bool
	critical                             *float64 // Task 39A: needs migration 0039
	criticalAfter                        *int
}

func (f *fixture) addRule(s ruleSpec) string {
	f.t.Helper()
	if s.version == "" {
		s.version = f.version
	}
	if s.feature == "" {
		s.feature = "age"
	}
	if s.metric == "" {
		s.metric = "psi"
	}
	if s.comparison == "" {
		s.comparison = "gt"
	}
	id := uuid4(f.t)
	if _, err := f.owner.Exec(context.Background(),
		`INSERT INTO alert_rules (id, model_version_id, tenant_id, feature_name, metric_type, threshold, comparison, suppression_window, enabled)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, $7, $8, $9)`,
		id, s.version, f.tenant, s.feature, s.metric, s.threshold, s.comparison, s.window, s.enabled); err != nil {
		f.t.Fatalf("seed rule: %v", err)
	}
	if s.critical != nil || s.criticalAfter != nil {
		if _, err := f.owner.Exec(context.Background(), `UPDATE alert_rules SET critical_threshold = $2, critical_after = $3 WHERE id = $1::uuid`,
			id, s.critical, s.criticalAfter); err != nil {
			f.t.Fatalf("seed rule: %v", err)
		}
	}
	return id
}

func strp(s string) *string { return &s }

// logBuffer collects slog output for assertions on what is (not) logged.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func newTestLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// t0 is a 5-minute boundary used as a reference window start.
var t0 = time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)

const windowLen = 5 * time.Minute

type m struct {
	feature, metric string
	value           float64
}

// eventSpec builds DriftMetricsComputedEvent bytes exactly as the stream
// worker publishes them (deterministic event id per window and chunk).
type eventSpec struct {
	tenant, version string
	start           time.Time
	computedBy      string
	chunk, chunks   int32
	trace           string
	ms              []m
}

func (s eventSpec) proto() *eventsv1.DriftMetricsComputedEvent {
	if s.computedBy == "" {
		s.computedBy = "stream"
	}
	if s.chunks == 0 {
		s.chunks = 1
	}
	ev := &eventsv1.DriftMetricsComputedEvent{
		Metadata: &eventsv1.EventMetadata{
			EventId:  uuidV5(alertEventNamespace, fmt.Sprintf("test|%s|%s|%s|%d/%d", s.tenant, s.version, s.start.Format(time.RFC3339), s.chunk, s.chunks)),
			TenantId: s.tenant, TraceId: s.trace, OccurredAt: timestamppb.New(s.start.Add(windowLen)),
		},
		ModelVersionId: s.version,
		WindowStart:    timestamppb.New(s.start),
		WindowEnd:      timestamppb.New(s.start.Add(windowLen)),
		ComputedBy:     s.computedBy,
		ChunkIndex:     s.chunk,
		ChunkCount:     s.chunks,
	}
	for _, x := range s.ms {
		ev.Measurements = append(ev.Measurements, &eventsv1.DriftMeasurement{FeatureName: x.feature, MetricType: x.metric, Value: x.value, SampleCount: 10})
	}
	return ev
}

func (s eventSpec) bytes(t testing.TB) []byte {
	t.Helper()
	b, err := proto.Marshal(s.proto())
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (s eventSpec) decoded(t testing.TB) *measurementEvent {
	t.Helper()
	ev, err := decodeEvent(s.bytes(t))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	return ev
}
