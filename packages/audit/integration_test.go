package audit_test

// Integration tests against a real PostgreSQL with OLTP migrations
// 0001–0017 applied (packages/db-schema/migrate.sh). They skip, never fail,
// when no database is reachable. Environment (local-stack conventions):
//
//	POSTGRES_HOST / POSTGRES_PORT / POSTGRES_DB    (localhost / 5432 / fddp)
//	POSTGRES_USER / POSTGRES_PASSWORD              runtime role (fddp_app)
//	POSTGRES_ADMIN_USER / POSTGRES_ADMIN_PASSWORD  table owner (fddp_dev)
//	AUDIT_TEST_WRITER_PASSWORD                     fddp_audit_writer password
//	AUDIT_TEST_RELAY_PASSWORD                      fddp_audit_relay password

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/feature-drift-platform/packages/audit"
	"github.com/feature-drift-platform/packages/audit/audittest"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func dsn(user, password, db string) string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(user, password),
		Host: env("POSTGRES_HOST", "localhost") + ":" + env("POSTGRES_PORT", "5432"), Path: "/" + db,
		RawQuery: "sslmode=disable"}
	return u.String()
}

func connectAs(t *testing.T, user, password, db string) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	p, err := pgxpool.New(ctx, dsn(user, password, db))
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

func appPool(t *testing.T) *pgxpool.Pool {
	return connectAs(t, env("POSTGRES_USER", "fddp_app"), os.Getenv("POSTGRES_PASSWORD"), env("POSTGRES_DB", "fddp"))
}

func ownerPool(t *testing.T) *pgxpool.Pool {
	return connectAs(t, env("POSTGRES_ADMIN_USER", "fddp_dev"), env("POSTGRES_ADMIN_PASSWORD", "fddp_dev_local_only"), env("POSTGRES_DB", "fddp"))
}

func newID(t *testing.T) string {
	t.Helper()
	id, err := audit.NewUUIDv4ForTest()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func seedTenant(t *testing.T, owner *pgxpool.Pool) string {
	t.Helper()
	id := newID(t)
	if _, err := owner.Exec(context.Background(),
		`INSERT INTO tenants (id, name, tier, region) VALUES ($1::uuid, $2, 'standard', 'us-east-1')`, id, "audit-test-"+id); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	return id
}

// inTenantTx runs fn in a fddp_app transaction with SET LOCAL app.tenant_id,
// committing when commit is true and fn succeeds, rolling back otherwise.
func inTenantTx(t *testing.T, pool *pgxpool.Pool, tenant string, commit bool, fn func(tx pgx.Tx) error) error {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL app.tenant_id = '%s'", tenant)); err != nil {
		t.Fatal(err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	if commit {
		return tx.Commit(ctx)
	}
	return nil
}

func insertModel(ctx context.Context, tx pgx.Tx, tenant, name string) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `INSERT INTO models (tenant_id, name) VALUES ($1::uuid, $2) RETURNING id::text`, tenant, name).Scan(&id)
	return id, err
}

func modelEvent(id string) audit.Event {
	return audit.Event{Action: "model.created", ResourceType: "model", ResourceID: id, Summary: "Model created",
		After: []byte(fmt.Sprintf(`{"id":%q,"name":"churn"}`, id))}
}

func pgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// AUD-05 / G-1: commit → exactly one outbox row with the expected columns.
func TestIntegration_RecordCommitWritesOneRow(t *testing.T) {
	app, owner := appPool(t), ownerPool(t)
	tenant := seedTenant(t, owner)
	ctx := audit.WithTraceID(context.Background(), "trace-aud05")
	var eventID, modelID string
	err := inTenantTx(t, app, tenant, true, func(tx pgx.Tx) error {
		var err error
		if modelID, err = insertModel(ctx, tx, tenant, "m-"+newID(t)); err != nil {
			return err
		}
		eventID, err = audit.NewRecorder().Record(ctx, tx, audit.Principal{TenantID: tenant, Subject: "sub-1", AuthMethod: "oidc"}, modelEvent(modelID))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := audittest.OutboxForResource(ctx, owner, tenant, "model", modelID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("outbox rows = %d (%v)", len(rows), err)
	}
	o := rows[0]
	sum := sha256.Sum256(o.Payload)
	if o.EventID != eventID || o.TenantID != tenant || o.Action != "model.created" || o.ActorSubject != "sub-1" ||
		o.ActorType != "oidc" || o.TraceID != "trace-aud05" || o.PublishedAt != nil ||
		o.PayloadSHA256 != hex.EncodeToString(sum[:]) || string(o.Payload) != fmt.Sprintf(`{"after":{"id":%q,"name":"churn"}}`, modelID) {
		t.Fatalf("unexpected outbox row: %+v payload=%s", o, o.Payload)
	}
}

// AUD-06 / G-1: rollback → no outbox row and no mutation.
func TestIntegration_RecordRollbackWritesNothing(t *testing.T) {
	app, owner := appPool(t), ownerPool(t)
	tenant := seedTenant(t, owner)
	ctx := context.Background()
	_ = inTenantTx(t, app, tenant, false, func(tx pgx.Tx) error {
		id, err := insertModel(ctx, tx, tenant, "rolled-back")
		if err != nil {
			return err
		}
		_, err = audit.NewRecorder().Record(ctx, tx, audit.Principal{TenantID: tenant, Subject: "s", AuthMethod: "oidc"}, modelEvent(id))
		return err
	})
	if n, err := audittest.CountOutboxForTenant(ctx, owner, tenant); err != nil || n != 0 {
		t.Fatalf("outbox rows after rollback = %d (%v)", n, err)
	}
	var models int
	_ = owner.QueryRow(ctx, `SELECT count(*) FROM models WHERE tenant_id = $1::uuid`, tenant).Scan(&models)
	if models != 0 {
		t.Fatalf("models after rollback = %d", models)
	}
}

// AUD-07 / G-1: an outbox write failure fails the transaction, so the
// mutation is not committed either.
func TestIntegration_OutboxFailureRollsBackMutation(t *testing.T) {
	app, owner := appPool(t), ownerPool(t)
	tenant := seedTenant(t, owner)
	ctx := context.Background()
	fixed := newID(t)
	rec := audit.NewRecorder(audit.WithIDGenerator(func() (string, error) { return fixed, nil }))
	p := audit.Principal{TenantID: tenant, Subject: "s", AuthMethod: "oidc"}
	if err := inTenantTx(t, app, tenant, true, func(tx pgx.Tx) error {
		id, err := insertModel(ctx, tx, tenant, "first")
		if err != nil {
			return err
		}
		_, err = rec.Record(ctx, tx, p, modelEvent(id))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Same event id again → unique violation inside the second transaction.
	err := inTenantTx(t, app, tenant, true, func(tx pgx.Tx) error {
		id, err := insertModel(ctx, tx, tenant, "second")
		if err != nil {
			return err
		}
		_, err = rec.Record(ctx, tx, p, modelEvent(id))
		return err
	})
	if !errors.Is(err, audit.ErrWrite) {
		t.Fatalf("err = %v, want audit.ErrWrite", err)
	}
	var n int
	_ = owner.QueryRow(ctx, `SELECT count(*) FROM models WHERE tenant_id = $1::uuid AND name = 'second'`, tenant).Scan(&n)
	if n != 0 {
		t.Fatal("mutation committed although its audit write failed")
	}
}

// AUD-04 / G-7: principal tenant ≠ transaction tenant → no row.
func TestIntegration_TenantMismatch(t *testing.T) {
	app, owner := appPool(t), ownerPool(t)
	a, b := seedTenant(t, owner), seedTenant(t, owner)
	ctx := context.Background()
	err := inTenantTx(t, app, a, true, func(tx pgx.Tx) error {
		_, err := audit.NewRecorder().Record(ctx, tx, audit.Principal{TenantID: b, Subject: "s", AuthMethod: "oidc"}, modelEvent(newID(t)))
		return err
	})
	if !errors.Is(err, audit.ErrTenantMismatch) {
		t.Fatalf("err = %v", err)
	}
	for _, tn := range []string{a, b} {
		if n, _ := audittest.CountOutboxForTenant(ctx, owner, tn); n != 0 {
			t.Fatalf("tenant %s has %d outbox rows", tn, n)
		}
	}
}

// AUD-08 / G-7: producers can only insert their own tenant's rows.
func TestIntegration_ProducerLeastPrivilege(t *testing.T) {
	app, owner := appPool(t), ownerPool(t)
	a, b := seedTenant(t, owner), seedTenant(t, owner)
	ctx := context.Background()
	for name, stmt := range map[string]string{
		"select": `SELECT count(*) FROM audit_outbox`,
		"update": `UPDATE audit_outbox SET attempts = 1`,
		"delete": `DELETE FROM audit_outbox`,
	} {
		err := inTenantTx(t, app, a, false, func(tx pgx.Tx) error { _, err := tx.Exec(ctx, stmt); return err })
		if pgCode(err) != "42501" {
			t.Fatalf("%s: err = %v, want 42501", name, err)
		}
	}
	err := inTenantTx(t, app, a, false, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO audit_outbox (event_id, tenant_id, action, resource_type, resource_id,
			actor_subject, actor_type, summary, payload, payload_sha256)
			VALUES ($1::uuid, $2::uuid, 'model.created', 'model', 'x', 's', 'oidc', 'x', '{}'::bytea, repeat('a', 64))`, newID(t), b)
		return err
	})
	if pgCode(err) != "42501" {
		t.Fatalf("cross-tenant insert: err = %v, want 42501 (RLS)", err)
	}
	// No tenant context at all → nothing can be inserted (fail-closed).
	c, err := app.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	_, err = c.Exec(ctx, `INSERT INTO audit_outbox (event_id, tenant_id, action, resource_type, resource_id,
		actor_subject, actor_type, summary, payload, payload_sha256)
		VALUES ($1::uuid, $2::uuid, 'model.created', 'model', 'x', 's', 'oidc', 'x', '{}'::bytea, repeat('a', 64))`, newID(t), a)
	if pgCode(err) != "42501" {
		t.Fatalf("insert without tenant context: err = %v, want 42501", err)
	}
}

// AUD-09 / G-6: audit_log_pointers is append-only for every role. Uses a
// scratch database so the owner's test rows (which cannot be deleted) do
// not accumulate in the shared database.
func TestIntegration_AuditLogPointersAppendOnly(t *testing.T) {
	db, admin := scratchDB(t)
	applyAllMigrations(t, admin, db)
	owner := connectAs(t, env("POSTGRES_ADMIN_USER", "fddp_dev"), env("POSTGRES_ADMIN_PASSWORD", "fddp_dev_local_only"), db)
	app := connectAs(t, env("POSTGRES_USER", "fddp_app"), os.Getenv("POSTGRES_PASSWORD"), db)
	writer := connectAs(t, "fddp_audit_writer", env("AUDIT_TEST_WRITER_PASSWORD", "fddp_audit_writer_local_only"), db)
	ctx := context.Background()
	tenant := seedTenant(t, owner)
	if _, err := owner.Exec(ctx, `INSERT INTO audit_log_pointers (tenant_id, event_ref, summary, event_id) VALUES ($1::uuid, 'k', 's', $2::uuid)`, tenant, newID(t)); err != nil {
		t.Fatal(err)
	}
	for name, stmt := range map[string]string{
		"insert": `INSERT INTO audit_log_pointers (tenant_id, event_ref, summary) VALUES ('` + tenant + `'::uuid, 'k', 's')`,
		"update": `UPDATE audit_log_pointers SET summary = 'x'`,
		"delete": `DELETE FROM audit_log_pointers`,
	} {
		err := inTenantTx(t, app, tenant, false, func(tx pgx.Tx) error { _, err := tx.Exec(ctx, stmt); return err })
		if pgCode(err) != "42501" {
			t.Fatalf("fddp_app %s: err = %v, want 42501", name, err)
		}
	}
	for name, stmt := range map[string]string{
		"update": `UPDATE audit_log_pointers SET summary = 'x'`,
		"delete": `DELETE FROM audit_log_pointers`,
	} {
		err := inTenantTx(t, writer, tenant, false, func(tx pgx.Tx) error { _, err := tx.Exec(ctx, stmt); return err })
		if pgCode(err) != "42501" {
			t.Fatalf("writer %s: err = %v, want 42501", name, err)
		}
	}
	for name, stmt := range map[string]string{
		"update":   `UPDATE audit_log_pointers SET summary = 'x'`,
		"delete":   `DELETE FROM audit_log_pointers`,
		"truncate": `TRUNCATE audit_log_pointers`,
	} {
		_, err := owner.Exec(ctx, stmt)
		if err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Fatalf("owner %s: err = %v, want trigger exception", name, err)
		}
	}
	var n int
	_ = owner.QueryRow(ctx, `SELECT count(*) FROM audit_log_pointers`).Scan(&n)
	if n != 1 {
		t.Fatalf("rows = %d, want 1 (unchanged)", n)
	}
}

// ---- migration tests (AUD-10, AUD-11) on scratch databases ----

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
	if err != nil || len(files) < 17 {
		t.Fatalf("migrations: %v (%d files)", err, len(files))
	}
	sort.Strings(files)
	return files
}

// scratchDB creates an empty database owned by the admin role and drops it
// at cleanup. Returns its name and an admin pool on the postgres database.
func scratchDB(t *testing.T) (string, *pgxpool.Pool) {
	t.Helper()
	admin := connectAs(t, env("POSTGRES_ADMIN_USER", "fddp_dev"), env("POSTGRES_ADMIN_PASSWORD", "fddp_dev_local_only"), "postgres")
	name := "aud_test_" + strings.ReplaceAll(newID(t)[:8], "-", "")
	if _, err := admin.Exec(context.Background(), `CREATE DATABASE `+name); err != nil {
		t.Fatalf("create scratch db: %v", err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`) })
	return name, admin
}

func execFile(t *testing.T, db, sql string) error {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), dsn(env("POSTGRES_ADMIN_USER", "fddp_dev"), env("POSTGRES_ADMIN_PASSWORD", "fddp_dev_local_only"), db))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	_, err = conn.Exec(context.Background(), sql)
	return err
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func applyAllMigrations(t *testing.T, _ *pgxpool.Pool, db string) {
	t.Helper()
	for _, f := range migrationFiles(t) {
		if err := execFile(t, db, readFile(t, f)); err != nil {
			t.Fatalf("%s: %v", filepath.Base(f), err)
		}
	}
}

type roleState struct{ attrs, members, owns, outbox string }

func snapshot(t *testing.T, db, role string) roleState {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), dsn(env("POSTGRES_ADMIN_USER", "fddp_dev"), env("POSTGRES_ADMIN_PASSWORD", "fddp_dev_local_only"), db))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	var s roleState
	ctx := context.Background()
	_ = conn.QueryRow(ctx, `SELECT coalesce(string_agg(format('%s/%s/%s/%s/%s/%s', rolsuper, rolbypassrls, rolcanlogin, rolcreaterole, rolcreatedb, rolreplication), ''), '') FROM pg_roles WHERE rolname = $1`, role).Scan(&s.attrs)
	_ = conn.QueryRow(ctx, `SELECT count(*)::text FROM pg_auth_members m JOIN pg_roles r ON r.oid = m.member WHERE r.rolname = $1`, role).Scan(&s.members)
	_ = conn.QueryRow(ctx, `SELECT coalesce(pg_get_userbyid(relowner)::text, '') FROM pg_class WHERE oid = to_regclass('audit_log_pointers')`).Scan(&s.owns)
	_ = conn.QueryRow(ctx, `SELECT (to_regclass('audit_outbox') IS NOT NULL)::text`).Scan(&s.outbox)
	return s
}

// AUD-10: unsafe pre-existing audit roles make 0016 fail before any change.
// The migration text is run with renamed roles so the cluster-wide real
// roles are never altered.
func TestIntegration_Migration0016RolesFailClosed(t *testing.T) {
	db, admin := scratchDB(t)
	files := migrationFiles(t)
	for _, f := range files {
		if strings.HasPrefix(filepath.Base(f), "0016") {
			break
		}
		if err := execFile(t, db, readFile(t, f)); err != nil {
			t.Fatalf("%s: %v", filepath.Base(f), err)
		}
	}
	m0016 := readFile(t, filepath.Join(repoRoot(t), "packages", "db-schema", "migrations", "0016_create_audit_outbox.sql"))
	ctx := context.Background()
	cases := map[string]string{
		"superuser":   `CREATE ROLE %s NOLOGIN SUPERUSER`,
		"bypassrls":   `CREATE ROLE %s NOLOGIN BYPASSRLS`,
		"createrole":  `CREATE ROLE %s NOLOGIN CREATEROLE`,
		"createdb":    `CREATE ROLE %s NOLOGIN CREATEDB`,
		"replication": `CREATE ROLE %s NOLOGIN REPLICATION`,
		"membership":  `CREATE ROLE %s NOLOGIN; GRANT fddp_app TO %s`,
		"owner":       `CREATE ROLE %s NOLOGIN; ALTER TABLE audit_log_pointers OWNER TO %s`,
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			suffix := strings.ReplaceAll(newID(t)[:8], "-", "")
			relay, writer := "aud_t_relay_"+suffix, "aud_t_writer_"+suffix
			sql := strings.NewReplacer("fddp_audit_relay", relay, "fddp_audit_writer", writer).Replace(m0016)
			t.Cleanup(func() {
				_ = execFile(t, db, `ALTER TABLE audit_log_pointers OWNER TO `+env("POSTGRES_ADMIN_USER", "fddp_dev"))
				_, _ = admin.Exec(ctx, `DROP ROLE IF EXISTS `+relay)
				_, _ = admin.Exec(ctx, `DROP ROLE IF EXISTS `+writer)
			})
			if err := execFile(t, db, strings.ReplaceAll(setup, "%s", writer)); err != nil {
				t.Fatal(err)
			}
			before := snapshot(t, db, writer)
			for run := 1; run <= 2; run++ {
				err := execFile(t, db, sql)
				if err == nil || !strings.Contains(err.Error(), "refusing to use it as an audit role") {
					t.Fatalf("run %d: err = %v, want fail-closed", run, err)
				}
				if after := snapshot(t, db, writer); after != before || after.outbox != "false" {
					t.Fatalf("run %d: state changed: %+v -> %+v", run, before, after)
				}
			}
			var relayExists bool
			_ = admin.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, relay).Scan(&relayExists)
			if relayExists {
				t.Fatal("failed migration left a created role behind")
			}
		})
	}
	t.Run("safe-nologin-role-converges", func(t *testing.T) {
		suffix := strings.ReplaceAll(newID(t)[:8], "-", "")
		relay, writer := "aud_t_relay_"+suffix, "aud_t_writer_"+suffix
		sql := strings.NewReplacer("fddp_audit_relay", relay, "fddp_audit_writer", writer).Replace(m0016)
		t.Cleanup(func() {
			_ = execFile(t, db, `DROP TABLE IF EXISTS audit_outbox`)
			_, _ = admin.Exec(ctx, `DROP ROLE IF EXISTS `+relay)
			_, _ = admin.Exec(ctx, `DROP ROLE IF EXISTS `+writer)
		})
		if err := execFile(t, db, `CREATE ROLE `+writer+` NOLOGIN`); err != nil {
			t.Fatal(err)
		}
		if err := execFile(t, db, sql); err != nil {
			t.Fatalf("safe role rejected: %v", err)
		}
		if s := snapshot(t, db, writer); s.attrs != "f/f/t/f/f/f" || s.members != "0" || s.outbox != "true" {
			t.Fatalf("converged state: %+v", s)
		}
	})
}

// AUD-11: migrate.sh applies 0016–0018 once on an empty database, skips them
// on re-run, and applies only them on a database already at the baseline
// (0001–0015) state.
func TestIntegration_MigrationRunner(t *testing.T) {
	if _, err := exec.LookPath("psql"); err != nil {
		t.Skip("skipping: psql not available")
	}
	run := func(db, script string) string {
		cmd := exec.Command("bash", script)
		cmd.Env = append(os.Environ(),
			"POSTGRES_HOST="+env("POSTGRES_HOST", "localhost"), "POSTGRES_PORT="+env("POSTGRES_PORT", "5432"),
			"POSTGRES_USER="+env("POSTGRES_ADMIN_USER", "fddp_dev"), "POSTGRES_PASSWORD="+env("POSTGRES_ADMIN_PASSWORD", "fddp_dev_local_only"),
			"POSTGRES_DB="+db)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", script, err, out)
		}
		return string(out)
	}
	script := filepath.Join(repoRoot(t), "packages", "db-schema", "migrate.sh")

	db, _ := scratchDB(t)
	first, second := run(db, script), run(db, script)
	for _, f := range []string{"0016_create_audit_outbox.sql", "0017_harden_audit_log_pointers.sql", "0018_audit_quarantine.sql"} {
		if !strings.Contains(first, "[APPLY] "+f) || !strings.Contains(second, "[SKIP]  "+f) {
			t.Fatalf("runner output for %s:\n%s\n%s", f, first, second)
		}
	}

	// Baseline-state database: a copy of the runner with only 0001–0015.
	baseDB, _ := scratchDB(t)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "migrations"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "migrate.sh"), []byte(readFile(t, script)), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range migrationFiles(t) {
		b := filepath.Base(f)
		if b >= "0016" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, "migrations", b), []byte(readFile(t, f)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run(baseDB, filepath.Join(dir, "migrate.sh"))
	upgrade := run(baseDB, script)
	post := 0
	for _, f := range migrationFiles(t) {
		if filepath.Base(f) >= "0016" {
			post++
		}
	}
	if strings.Count(upgrade, "[APPLY]") != post || strings.Count(upgrade, "[SKIP]") != 15 {
		t.Fatalf("upgrade from baseline:\n%s", upgrade)
	}
}

// Remediation D (0018): the sink quarantine is append-only evidence that no
// runtime role can read in full, change or delete; the relay may set only
// the outbox delivery columns, including quarantined_at.
func TestIntegration_QuarantinePrivileges(t *testing.T) {
	db, _ := scratchDB(t)
	applyAllMigrations(t, nil, db)
	owner := connectAs(t, env("POSTGRES_ADMIN_USER", "fddp_dev"), env("POSTGRES_ADMIN_PASSWORD", "fddp_dev_local_only"), db)
	app := connectAs(t, env("POSTGRES_USER", "fddp_app"), os.Getenv("POSTGRES_PASSWORD"), db)
	writer := connectAs(t, "fddp_audit_writer", env("AUDIT_TEST_WRITER_PASSWORD", "fddp_audit_writer_local_only"), db)
	relay := connectAs(t, "fddp_audit_relay", env("AUDIT_TEST_RELAY_PASSWORD", "fddp_audit_relay_local_only"), db)
	ctx := context.Background()
	ins := `INSERT INTO audit_sink_quarantine (topic, kafka_partition, kafka_offset, reason, record_value, record_sha256)
		VALUES ('audit.events', 0, 7, 'undecodable protobuf', '\x01'::bytea, repeat('a', 64))
		ON CONFLICT (topic, kafka_partition, kafka_offset, record_sha256) DO NOTHING`
	// Task 30 (0031): the writer inserts only through its definer function.
	add := `SELECT audit_sink_quarantine_add('audit.events', 0, 7, 'undecodable protobuf', '\x01'::bytea, repeat('a', 64), NULL, NULL)`
	for i := 0; i < 2; i++ {
		if _, err := writer.Exec(ctx, add); err != nil {
			t.Fatalf("writer insert %d: %v", i, err)
		}
	}
	var n int
	_ = owner.QueryRow(ctx, `SELECT count(*) FROM audit_sink_quarantine`).Scan(&n)
	if n != 1 {
		t.Fatalf("rows = %d, want 1 (redelivery is idempotent)", n)
	}
	for name, c := range map[string]struct {
		pool *pgxpool.Pool
		sql  string
	}{
		"writer reads reason":  {writer, `SELECT reason FROM audit_sink_quarantine`},
		"writer reads value":   {writer, `SELECT record_value FROM audit_sink_quarantine`},
		"writer updates":       {writer, `UPDATE audit_sink_quarantine SET reason = 'x'`},
		"writer deletes":       {writer, `DELETE FROM audit_sink_quarantine`},
		"writer inserts":       {writer, ins},
		"app adds":             {app, add},
		"app inserts":          {app, ins},
		"app reads":            {app, `SELECT count(*) FROM audit_sink_quarantine`},
		"relay reads":          {relay, `SELECT count(*) FROM audit_sink_quarantine`},
		"relay edits payload":  {relay, `UPDATE audit_outbox SET payload = '\x00'::bytea`},
		"app sets quarantined": {app, `UPDATE audit_outbox SET quarantined_at = now()`},
	} {
		if _, err := c.pool.Exec(ctx, c.sql); pgCode(err) != "42501" {
			t.Fatalf("%s: err = %v, want 42501", name, err)
		}
	}
	if _, err := relay.Exec(ctx, `UPDATE audit_outbox SET quarantined_at = now() WHERE false`); err != nil {
		t.Fatalf("relay cannot set quarantined_at: %v", err)
	}
	for name, sql := range map[string]string{
		"update":   `UPDATE audit_sink_quarantine SET reason = 'x'`,
		"delete":   `DELETE FROM audit_sink_quarantine`,
		"truncate": `TRUNCATE audit_sink_quarantine`,
	} {
		if _, err := owner.Exec(ctx, sql); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Fatalf("owner %s: err = %v, want trigger exception", name, err)
		}
	}
}
