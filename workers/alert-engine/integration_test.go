package main

// Integration tests on a real PostgreSQL. This file holds the migration
// 0019 tests (AE-20, AE-26, AE-28, AE-39, AE-44, AE-45, AE-46, AE-62,
// AE-80) on scratch databases; repository and consumer tests follow.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"

	"github.com/feature-drift-platform/packages/audit"

	eventsv1 "github.com/feature-drift-platform/workers/alert-engine/gen/eventsv1"
)

// AE-44: migrate.sh applies 0019 once on an empty database and skips it on
// re-run.
func TestMigration0019_FreshDatabaseAndRerun(t *testing.T) {
	db, _ := scratchDB(t)
	script := filepath.Join(repoRoot(t), "packages", "db-schema", "migrate.sh")
	first, err := runMigrate(t, script, db)
	if err != nil {
		t.Fatalf("first run: %v\n%s", err, first)
	}
	second, err := runMigrate(t, script, db)
	if err != nil {
		t.Fatalf("second run: %v\n%s", err, second)
	}
	if !strings.Contains(first, "[APPLY] 0019_alert_engine_state.sql") || !strings.Contains(second, "[SKIP]  0019_alert_engine_state.sql") ||
		strings.Contains(second, "[APPLY]") {
		t.Fatalf("runner output:\n%s\n%s", first, second)
	}
	owner := ownerPool(t, db)
	for _, rel := range []string{"alert_rule_evaluations", "alert_event_outbox", "alert_engine_quarantine", "uq_alerts_one_open_per_rule"} {
		var ok bool
		if err := owner.QueryRow(context.Background(), `SELECT to_regclass($1) IS NOT NULL`, rel).Scan(&ok); err != nil || !ok {
			t.Fatalf("%s missing after migration: %v", rel, err)
		}
	}
}

// AE-44: on a database already at the Task 18 checkpoint state (0001–0018,
// with rules and alerts), migrate.sh applies only 0019 and existing data is
// intact; new columns are NULL or defaulted.
func TestMigration0019_UpgradeFromTask18Database(t *testing.T) {
	db, _ := scratchDB(t)
	script := filepath.Join(repoRoot(t), "packages", "db-schema", "migrate.sh")
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "migrations"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "migrate.sh"), []byte(readFile(t, script)), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range migrationFiles(t) {
		if b := filepath.Base(f); b < "0019" {
			if err := os.WriteFile(filepath.Join(dir, "migrations", b), []byte(readFile(t, f)), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if out, err := runMigrate(t, filepath.Join(dir, "migrate.sh"), db); err != nil {
		t.Fatalf("task 18 state: %v\n%s", err, out)
	}
	owner := ownerPool(t, db)
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	ctx := context.Background()
	if _, err := owner.Exec(ctx, `INSERT INTO alerts (alert_rule_id, tenant_id, severity, status) VALUES ($1::uuid, $2::uuid, 'warning', 'new'),
		($1::uuid, $2::uuid, 'critical', 'resolved'), ($1::uuid, $2::uuid, 'warning', 'resolved')`, rule, f.tenant); err != nil {
		t.Fatal(err)
	}
	out, err := runMigrate(t, script, db)
	if err != nil {
		t.Fatalf("upgrade: %v\n%s", err, out)
	}
	// 0001–0018 are skipped and 0019 is applied by this upgrade; any later
	// migration in the directory (Task 20: 0020) must be applied too, after
	// 0019, and nothing else may run.
	var later []string
	for _, f := range migrationFiles(t) {
		if b := filepath.Base(f); b > "0019_alert_engine_state.sql" {
			later = append(later, b)
		}
	}
	if strings.Count(out, "[APPLY]") != 1+len(later) || !strings.Contains(out, "[APPLY] 0019_alert_engine_state.sql") || strings.Count(out, "[SKIP]") != 18 {
		t.Fatalf("upgrade output:\n%s", out)
	}
	for _, b := range later {
		if i := strings.Index(out, "[APPLY] "+b); i < 0 || i < strings.Index(out, "[APPLY] 0019_alert_engine_state.sql") {
			t.Fatalf("later migration %s not applied after 0019:\n%s", b, out)
		}
	}
	var n, defaults int
	if err := owner.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE breach_count = 1 AND last_seen_at IS NULL AND suppressed_until IS NULL
		AND threshold_at_trigger IS NULL AND comparison_at_trigger IS NULL AND first_window_start IS NULL)
		FROM alerts WHERE alert_rule_id = $1::uuid`, rule).Scan(&n, &defaults); err != nil || n != 3 || defaults != 3 {
		t.Fatalf("existing alerts after upgrade: n=%d defaults=%d err=%v", n, defaults, err)
	}
}

// AE-45: 0019 refuses to run when a rule already has two open alerts and
// changes nothing.
func TestMigration0019_FailsClosedOnDuplicateOpenAlerts(t *testing.T) {
	db, _ := scratchDB(t)
	applyMigrations(t, db, "0019")
	owner := ownerPool(t, db)
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	ctx := context.Background()
	if _, err := owner.Exec(ctx, `INSERT INTO alerts (alert_rule_id, tenant_id, severity, status) VALUES
		($1::uuid, $2::uuid, 'warning', 'new'), ($1::uuid, $2::uuid, 'warning', 'acknowledged')`, rule, f.tenant); err != nil {
		t.Fatal(err)
	}
	for run := 1; run <= 2; run++ {
		err := execSQL(t, db, migration0019(t))
		if err == nil || !strings.Contains(err.Error(), "more than one open alert") {
			t.Fatalf("run %d: err = %v, want fail-closed", run, err)
		}
		var cols, tables int
		_ = owner.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'alerts' AND column_name = 'suppressed_until'`).Scan(&cols)
		_ = owner.QueryRow(ctx, `SELECT count(*) FROM pg_class WHERE relname IN ('alert_rule_evaluations','alert_event_outbox','alert_engine_quarantine')`).Scan(&tables)
		if cols != 0 || tables != 0 {
			t.Fatalf("run %d: failed migration left changes (cols=%d tables=%d)", run, cols, tables)
		}
	}
}

// AE-46: an unsafe pre-existing relay role makes 0019 fail before any
// change. The migration text runs with a renamed role so the cluster-wide
// real role is never altered.
func TestMigration0019_RelayRoleFailsClosed(t *testing.T) {
	db, admin := scratchDB(t)
	applyMigrations(t, db, "0019")
	ctx := context.Background()
	cases := map[string]string{
		"superuser":   `CREATE ROLE %s NOLOGIN SUPERUSER`,
		"bypassrls":   `CREATE ROLE %s NOLOGIN BYPASSRLS`,
		"createrole":  `CREATE ROLE %s NOLOGIN CREATEROLE`,
		"createdb":    `CREATE ROLE %s NOLOGIN CREATEDB`,
		"replication": `CREATE ROLE %s NOLOGIN REPLICATION`,
		"membership":  `CREATE ROLE %s NOLOGIN; GRANT fddp_app TO %s`,
		"owner":       `CREATE ROLE %s NOLOGIN; ALTER TABLE alerts OWNER TO %s`,
	}
	adminName, _ := adminUser()
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			role := "ae_t_relay_" + strings.ReplaceAll(uuid4(t)[:8], "-", "")
			sql := strings.ReplaceAll(migration0019(t), relayRole, role)
			t.Cleanup(func() {
				_ = execSQL(t, db, `ALTER TABLE alerts OWNER TO `+adminName)
				_ = execSQL(t, db, `DROP OWNED BY `+role)
				if _, err := admin.Exec(ctx, `DROP ROLE IF EXISTS `+role); err != nil {
					t.Errorf("drop role: %v", err)
				}
			})
			if err := execSQL(t, db, strings.ReplaceAll(setup, "%s", role)); err != nil {
				t.Fatal(err)
			}
			for run := 1; run <= 2; run++ {
				err := execSQL(t, db, sql)
				if err == nil || !strings.Contains(err.Error(), "refusing to use it as the alert relay role") {
					t.Fatalf("run %d: err = %v, want fail-closed", run, err)
				}
				var tables int
				_ = admin.QueryRow(ctx, `SELECT 0`).Scan(&tables)
				owner := ownerPool(t, db)
				_ = owner.QueryRow(ctx, `SELECT count(*) FROM pg_class WHERE relname IN ('alert_rule_evaluations','alert_event_outbox','alert_engine_quarantine')`).Scan(&tables)
				if tables != 0 {
					t.Fatalf("run %d: failed migration created tables", run)
				}
			}
		})
	}
	t.Run("safe-nologin-role-converges", func(t *testing.T) {
		role := "ae_t_relay_" + strings.ReplaceAll(uuid4(t)[:8], "-", "")
		sql := strings.ReplaceAll(migration0019(t), relayRole, role)
		t.Cleanup(func() {
			// The converged role holds grants in the scratch database:
			// revoke them there before dropping the cluster-wide role.
			if err := execSQL(t, db, `DROP OWNED BY `+role); err != nil {
				t.Errorf("drop owned: %v", err)
			}
			if _, err := admin.Exec(ctx, `DROP ROLE IF EXISTS `+role); err != nil {
				t.Errorf("drop role: %v", err)
			}
		})
		if err := execSQL(t, db, `CREATE ROLE `+role+` NOLOGIN`); err != nil {
			t.Fatal(err)
		}
		if err := execSQL(t, db, sql); err != nil {
			t.Fatalf("safe role rejected: %v", err)
		}
		var attrs string
		_ = admin.QueryRow(ctx, `SELECT format('%s/%s/%s/%s/%s/%s', rolsuper, rolbypassrls, rolcanlogin, rolcreaterole, rolcreatedb, rolreplication)
			FROM pg_roles WHERE rolname = $1`, role).Scan(&attrs)
		if attrs != "f/f/t/f/f/f" {
			t.Fatalf("converged role attributes: %s", attrs)
		}
	})
}

// AE-20: the partial unique index allows one open alert per rule, under
// concurrency, while resolved alerts accumulate.
func TestMigration0019_OneOpenAlertPerRule(t *testing.T) {
	db, _ := scratchDB(t)
	// Task 31: 0032 takes the engine login's table grants away; this test
	// checks the 0019/0024 design, so it stops before 0032.
	applyMigrations(t, db, "0032")
	owner := ownerPool(t, db)
	app := appPool(t, db)
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	ctx := context.Background()
	ins := `INSERT INTO alerts (alert_rule_id, tenant_id, severity, status) VALUES ($1::uuid, $2::uuid, 'warning', 'new')`
	const workers = 8
	var wg sync.WaitGroup
	errs := make([]error, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			tx, err := app.Begin(ctx)
			if err != nil {
				errs[i] = err
				return
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err = tx.Exec(ctx, "SET LOCAL app.tenant_id = '"+f.tenant+"'"); err == nil {
				if _, err = tx.Exec(ctx, ins, rule, f.tenant); err == nil {
					err = tx.Commit(ctx)
				}
			}
			errs[i] = err
		}(i)
	}
	close(start)
	wg.Wait()
	ok, dup := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case pgCode(err) == "23505":
			dup++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != 1 || dup != workers-1 {
		t.Fatalf("concurrent open inserts: ok=%d dup=%d", ok, dup)
	}
	for _, st := range []string{"escalated", "acknowledged"} {
		if _, err := owner.Exec(ctx, `INSERT INTO alerts (alert_rule_id, tenant_id, severity, status) VALUES ($1::uuid, $2::uuid, 'warning', $3)`,
			rule, f.tenant, st); pgCode(err) != "23505" {
			t.Fatalf("second open alert (%s): err = %v, want 23505", st, err)
		}
	}
	if _, err := owner.Exec(ctx, `UPDATE alerts SET status = 'resolved', resolved_at = now() WHERE alert_rule_id = $1::uuid`, rule); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, ins+`, ($1::uuid, $2::uuid, 'warning', 'resolved')`, rule, f.tenant); err != nil {
		t.Fatalf("open after resolve: %v", err)
	}
}

// tenantExec runs one statement as pool's role inside a transaction with
// SET LOCAL app.tenant_id (tenant "" leaves it unset).
func tenantExec(ctx context.Context, p *pgxpool.Pool, tenant, sql string, args ...any) error {
	tx, err := p.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if tenant != "" {
		if _, err := tx.Exec(ctx, "SET LOCAL app.tenant_id = '"+tenant+"'"); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, sql, args...); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func tenantCount(ctx context.Context, p *pgxpool.Pool, tenant, sql string, args ...any) (int, error) {
	tx, err := p.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if tenant != "" {
		if _, err := tx.Exec(ctx, "SET LOCAL app.tenant_id = '"+tenant+"'"); err != nil {
			return 0, err
		}
	}
	var n int
	err = tx.QueryRow(ctx, sql, args...).Scan(&n)
	return n, err
}

// AE-26, AE-28, AE-62, AE-80: RLS on the new tenant tables, least-privilege
// grants for fddp_app and fddp_alert_relay, and the append-only quarantine.
func TestMigration0019_RLSGrantsAndQuarantine(t *testing.T) {
	db, _ := scratchDB(t)
	// Task 31: 0032 takes the engine login's table grants away; this test
	// checks the 0019/0024 design, so it stops before 0032.
	applyMigrations(t, db, "0032")
	owner := ownerPool(t, db)
	app := appPool(t, db)
	relay := relayPool(t, db)
	a, b := newFixture(t, owner), newFixture(t, owner)
	ruleA, ruleB := a.addRule(ruleSpec{threshold: 0.2, enabled: true}), b.addRule(ruleSpec{threshold: 0.2, enabled: true})
	ctx := context.Background()

	// alert_rule_evaluations: tenant-isolated in both directions.
	state := `INSERT INTO alert_rule_evaluations (alert_rule_id, tenant_id, last_window_start, last_value, last_breached)
		VALUES ($1::uuid, $2::uuid, now(), 0.1, false)`
	if err := tenantExec(ctx, app, a.tenant, state, ruleA, a.tenant); err != nil {
		t.Fatalf("own-tenant state insert: %v", err)
	}
	if err := tenantExec(ctx, app, a.tenant, state, ruleB, b.tenant); pgCode(err) != "42501" {
		t.Fatalf("cross-tenant state insert: err = %v, want 42501", err)
	}
	if n, err := tenantCount(ctx, app, b.tenant, `SELECT count(*) FROM alert_rule_evaluations`); err != nil || n != 0 {
		t.Fatalf("tenant B sees %d state rows (err %v)", n, err)
	}
	if n, err := tenantCount(ctx, app, "", `SELECT count(*) FROM alert_rule_evaluations`); err != nil || n != 0 {
		t.Fatalf("no tenant context sees %d state rows (err %v)", n, err)
	}
	if err := tenantExec(ctx, app, a.tenant, `DELETE FROM alert_rule_evaluations`); pgCode(err) != "42501" {
		t.Fatalf("app delete state: err = %v, want 42501", err)
	}

	// alert_event_outbox: producer inserts own tenant only, never reads.
	var alertA string
	if err := owner.QueryRow(ctx, `INSERT INTO alerts (alert_rule_id, tenant_id, severity, status) VALUES ($1::uuid, $2::uuid, 'warning', 'new') RETURNING id::text`,
		ruleA, a.tenant).Scan(&alertA); err != nil {
		t.Fatal(err)
	}
	outbox := `INSERT INTO alert_event_outbox (event_id, tenant_id, alert_id, kind, payload) VALUES ($1::uuid, $2::uuid, $3::uuid, 'new', '\x0a'::bytea)`
	if err := tenantExec(ctx, app, a.tenant, outbox, uuid4(t), a.tenant, alertA); err != nil {
		t.Fatalf("own-tenant outbox insert: %v", err)
	}
	if err := tenantExec(ctx, app, b.tenant, outbox, uuid4(t), a.tenant, alertA); pgCode(err) != "42501" {
		t.Fatalf("cross-tenant outbox insert: err = %v, want 42501", err)
	}
	for name, sql := range map[string]string{
		"app reads outbox":   `SELECT count(*) FROM alert_event_outbox`,
		"app updates outbox": `UPDATE alert_event_outbox SET published_at = now()`,
		"app deletes outbox": `DELETE FROM alert_event_outbox`,
	} {
		if err := tenantExec(ctx, app, a.tenant, sql); pgCode(err) != "42501" {
			t.Fatalf("%s: err = %v, want 42501", name, err)
		}
	}

	// Relay: every tenant's outbox rows, delivery columns only, nothing else.
	if n, err := tenantCount(ctx, relay, "", `SELECT count(*) FROM alert_event_outbox`); err != nil || n != 1 {
		t.Fatalf("relay sees %d outbox rows (err %v)", n, err)
	}
	if err := tenantExec(ctx, relay, "", `UPDATE alert_event_outbox SET published_at = now(), attempts = attempts + 1, last_error = 'x', quarantined_at = NULL`); err != nil {
		t.Fatalf("relay delivery-column update: %v", err)
	}
	for name, sql := range map[string]string{
		"relay edits payload":    `UPDATE alert_event_outbox SET payload = '\x00'::bytea`,
		"relay edits tenant":     `UPDATE alert_event_outbox SET tenant_id = gen_random_uuid()`,
		"relay deletes":          `DELETE FROM alert_event_outbox`,
		"relay inserts":          `INSERT INTO alert_event_outbox (event_id, tenant_id, alert_id, kind, payload) SELECT gen_random_uuid(), tenant_id, alert_id, kind, payload FROM alert_event_outbox`,
		"relay reads alerts":     `SELECT count(*) FROM alerts`,
		"relay reads rules":      `SELECT count(*) FROM alert_rules`,
		"relay reads state":      `SELECT count(*) FROM alert_rule_evaluations`,
		"relay reads quarantine": `SELECT count(*) FROM alert_engine_quarantine`,
		"relay reads audit":      `SELECT count(*) FROM audit_outbox`,
		"relay reads tenants":    `SELECT count(*) FROM tenants`,
	} {
		if err := tenantExec(ctx, relay, "", sql); pgCode(err) != "42501" {
			t.Fatalf("%s: err = %v, want 42501", name, err)
		}
	}

	// Quarantine: fddp_app inserts idempotently, reads only the conflict
	// columns, and nobody (owner included) can change or delete a row.
	q := `INSERT INTO alert_engine_quarantine (topic, kafka_partition, kafka_offset, reason, record_value, record_sha256)
		VALUES ('drift.metrics.computed', 0, 7, 'undecodable protobuf', '\x01'::bytea, repeat('a', 64))
		ON CONFLICT (topic, kafka_partition, kafka_offset, record_sha256) DO NOTHING`
	for i := 0; i < 2; i++ {
		if err := tenantExec(ctx, app, "", q); err != nil {
			t.Fatalf("app quarantine insert %d: %v", i, err)
		}
	}
	var n int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM alert_engine_quarantine`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("quarantine rows = %d (err %v), want 1", n, err)
	}
	for name, sql := range map[string]string{
		"app reads reason": `SELECT reason FROM alert_engine_quarantine`,
		"app reads value":  `SELECT record_value FROM alert_engine_quarantine`,
		"app updates":      `UPDATE alert_engine_quarantine SET reason = 'x'`,
		"app deletes":      `DELETE FROM alert_engine_quarantine`,
		"app truncates":    `TRUNCATE alert_engine_quarantine`,
	} {
		if err := tenantExec(ctx, app, "", sql); pgCode(err) != "42501" {
			t.Fatalf("%s: err = %v, want 42501", name, err)
		}
	}
	for name, sql := range map[string]string{
		"owner updates":   `UPDATE alert_engine_quarantine SET reason = 'x'`,
		"owner deletes":   `DELETE FROM alert_engine_quarantine`,
		"owner truncates": `TRUNCATE alert_engine_quarantine`,
	} {
		if _, err := owner.Exec(ctx, sql); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Fatalf("%s: err = %v, want append-only", name, err)
		}
	}
}

// AE-39 (database level): a rule referenced only by evaluation state can be
// deleted (cascade), while a rule referenced by an alert still raises 23503,
// which the Alert Rule Service maps to 409. The statement is the Alert Rule
// Service's own DELETE, run as its login (fddp_alert_rules, Task 22) under
// the tenant context.
func TestMigration0019_RuleDeleteCascadeAndTask18Semantics(t *testing.T) {
	db, _ := scratchDB(t)
	// Task 31: 0032 takes the engine login's table grants away; this test
	// checks the 0019/0024 design, so it stops before 0032.
	applyMigrations(t, db, "0032")
	owner := ownerPool(t, db)
	app := appPool(t, db)
	f := newFixture(t, owner)
	ctx := context.Background()
	stateOnly := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	withAlert := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	state := `INSERT INTO alert_rule_evaluations (alert_rule_id, tenant_id, last_window_start, last_value, last_breached)
		VALUES ($1::uuid, $2::uuid, now(), 0.1, false)`
	for _, r := range []string{stateOnly, withAlert} {
		if err := tenantExec(ctx, app, f.tenant, state, r, f.tenant); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := owner.Exec(ctx, `INSERT INTO alerts (alert_rule_id, tenant_id, severity, status) VALUES ($1::uuid, $2::uuid, 'warning', 'new')`, withAlert, f.tenant); err != nil {
		t.Fatal(err)
	}
	del := `DELETE FROM alert_rules WHERE id = $1::uuid`
	rules := rulesPool(t, db)
	// Task 25: the Alert Rule Service's login presents an assertion (r25_assertion_test.go).
	if err := verifiedExec(ctx, owner, rules, f.tenant, del, stateOnly); err != nil {
		t.Fatalf("delete rule with state only: %v", err)
	}
	var n int
	_ = owner.QueryRow(ctx, `SELECT count(*) FROM alert_rule_evaluations WHERE alert_rule_id = $1::uuid`, stateOnly).Scan(&n)
	if n != 0 {
		t.Fatal("evaluation state not cascaded")
	}
	if err := verifiedExec(ctx, owner, rules, f.tenant, del, withAlert); pgCode(err) != "23503" {
		t.Fatalf("delete rule with alert: err = %v, want 23503 (Task 18 409)", err)
	}
}

// ---- repository (process) tests on the shared test database ----

func newStore(t *testing.T, w audit.Writer) *store {
	t.Helper()
	if w == nil {
		w = newEngineAudit()
	}
	return &store{pool: appPool(t, sharedDB()), audit: w, timeout: 10 * time.Second, defaultWindow: time.Hour}
}

type alertRow struct {
	ID, Status, Severity, Comparison   string
	First, Last, Seen, Until, Notified time.Time
	Value, Threshold                   float64
	Breaches                           int
}

func alertsOf(t *testing.T, owner *pgxpool.Pool, rule string) []alertRow {
	t.Helper()
	rows, err := owner.Query(context.Background(), `SELECT id::text, status, severity, coalesce(comparison_at_trigger, ''),
		coalesce(first_window_start, 'epoch'), coalesce(last_window_start, 'epoch'), coalesce(last_seen_at, 'epoch'),
		coalesce(suppressed_until, 'epoch'), coalesce(last_notified_at, 'epoch'),
		coalesce(last_observed_value, 0), coalesce(threshold_at_trigger, 0), breach_count
		FROM alerts WHERE alert_rule_id = $1::uuid ORDER BY triggered_at, id`, rule)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []alertRow
	for rows.Next() {
		var a alertRow
		if err := rows.Scan(&a.ID, &a.Status, &a.Severity, &a.Comparison, &a.First, &a.Last, &a.Seen, &a.Until, &a.Notified,
			&a.Value, &a.Threshold, &a.Breaches); err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
	return out
}

type stateRow struct {
	Last        time.Time
	Value       float64
	Breached    bool
	Consecutive int
}

func stateOf(t *testing.T, owner *pgxpool.Pool, rule string) *stateRow {
	t.Helper()
	var s stateRow
	err := owner.QueryRow(context.Background(), `SELECT last_window_start, last_value, last_breached, consecutive_breaches
		FROM alert_rule_evaluations WHERE alert_rule_id = $1::uuid`, rule).Scan(&s.Last, &s.Value, &s.Breached, &s.Consecutive)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return &s
}

type outboxRow struct {
	EventID, Kind string
	Event         *eventsv1.AlertTriggeredEvent
}

func outboxOf(t *testing.T, owner *pgxpool.Pool, tenant string) []outboxRow {
	t.Helper()
	rows, err := owner.Query(context.Background(), `SELECT event_id::text, kind, payload FROM alert_event_outbox WHERE tenant_id = $1::uuid ORDER BY seq`, tenant)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []outboxRow
	for rows.Next() {
		var o outboxRow
		var payload []byte
		if err := rows.Scan(&o.EventID, &o.Kind, &payload); err != nil {
			t.Fatal(err)
		}
		o.Event = &eventsv1.AlertTriggeredEvent{}
		if err := proto.Unmarshal(payload, o.Event); err != nil {
			t.Fatal(err)
		}
		out = append(out, o)
	}
	return out
}

type auditRow struct {
	Action, ResourceID, ActorSubject, ActorType, TraceID string
	Payload                                              map[string]any
}

func auditOf(t *testing.T, owner *pgxpool.Pool, tenant string) []auditRow {
	t.Helper()
	rows, err := owner.Query(context.Background(), `SELECT action, resource_id, actor_subject, actor_type, trace_id, payload
		FROM audit_outbox WHERE tenant_id = $1::uuid AND resource_type = 'alert' ORDER BY seq`, tenant)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []auditRow
	for rows.Next() {
		var a auditRow
		var payload []byte
		if err := rows.Scan(&a.Action, &a.ResourceID, &a.ActorSubject, &a.ActorType, &a.TraceID, &payload); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(payload, &a.Payload); err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
	return out
}

func (f *fixture) event(t *testing.T, start time.Time, ms ...m) *measurementEvent {
	t.Helper()
	return eventSpec{tenant: f.tenant, version: f.version, start: start, trace: "trace-" + f.tenant[:8], ms: ms}.decoded(t)
}

func mustProcess(t *testing.T, s *store, ev *measurementEvent) processResult {
	t.Helper()
	res, err := s.process(context.Background(), ev)
	if err != nil {
		t.Fatalf("process: %v", err)
	}
	return res
}

// AE-07, AE-32 (payload), AE-71: the first breach creates exactly one alert
// with evidence and trigger values, its evaluation state, one outbox row
// and one alert.created audit record, all for the event's tenant.
func TestRepo_FirstBreachCreatesAlertAuditAndOutbox(t *testing.T) {
	owner := ownerPool(t, sharedDB())
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{feature: "SECRETFEATURE_age", threshold: 0.2, window: strp("30m"), enabled: true})
	s := newStore(t, nil)
	res := mustProcess(t, s, f.event(t, t0, m{"SECRETFEATURE_age", "psi", 0.31}, m{"other", "psi", 0.9}))
	if res.Rules != 1 || res.NewAlerts != 1 {
		t.Fatalf("result %+v", res)
	}
	as := alertsOf(t, owner, rule)
	if len(as) != 1 {
		t.Fatalf("alerts = %d", len(as))
	}
	a := as[0]
	end := t0.Add(windowLen)
	if a.Status != "new" || a.Severity != "warning" || a.Comparison != "gt" || a.Threshold != 0.2 || a.Value != 0.31 || a.Breaches != 1 ||
		!a.First.Equal(t0) || !a.Last.Equal(t0) || !a.Seen.Equal(end) || !a.Until.Equal(end.Add(30*time.Minute)) || !a.Notified.Equal(end) {
		t.Fatalf("alert = %+v", a)
	}
	if st := stateOf(t, owner, rule); st == nil || !st.Last.Equal(t0) || !st.Breached || st.Consecutive != 1 || st.Value != 0.31 {
		t.Fatalf("state = %+v", st)
	}
	ob := outboxOf(t, owner, f.tenant)
	if len(ob) != 1 || ob[0].Kind != "new" || ob[0].EventID != alertEventID(a.ID, kindNew, t0) {
		t.Fatalf("outbox = %+v", ob)
	}
	e := ob[0].Event
	if e.GetMetadata().GetEventId() != ob[0].EventID || e.GetMetadata().GetTenantId() != f.tenant || e.GetMetadata().GetTraceId() != "trace-"+f.tenant[:8] ||
		!e.GetMetadata().GetOccurredAt().AsTime().Equal(end) || e.GetAlertId() != a.ID || e.GetAlertRuleId() != rule || e.GetModelId() != f.model ||
		e.GetModelVersionId() != f.version || e.GetFeatureName() != "SECRETFEATURE_age" || e.GetMetricType() != "psi" || e.GetThreshold() != 0.2 ||
		e.GetObservedValue() != 0.31 || e.GetConsecutiveBreachCount() != 1 || e.GetSeverity() != eventsv1.AlertSeverity_ALERT_SEVERITY_WARNING ||
		e.GetStatus() != eventsv1.AlertStatus_ALERT_STATUS_NEW {
		t.Fatalf("alert event = %+v", e)
	}
	au := auditOf(t, owner, f.tenant)
	if len(au) != 1 || au[0].Action != "alert.created" || au[0].ResourceID != a.ID || au[0].ActorSubject != "alert-engine" ||
		au[0].ActorType != "system" || au[0].TraceID != "trace-"+f.tenant[:8] {
		t.Fatalf("audit = %+v", au)
	}
	after, _ := au[0].Payload["after"].(map[string]any)
	if after["id"] != a.ID || after["alert_rule_id"] != rule || after["model_version_id"] != f.version || after["status"] != "new" ||
		after["severity"] != "warning" || after["comparison_at_trigger"] != "gt" || after["observed_value"] != 0.31 || after["threshold_at_trigger"] != 0.2 {
		t.Fatalf("audit after = %v", after)
	}
	raw, _ := json.Marshal(au[0].Payload)
	if strings.Contains(string(raw), "SECRETFEATURE") {
		t.Fatal("audit payload carries the tenant feature name")
	}
}

// AE-08: no breach → no alert, outbox or audit; only the watermark.
func TestRepo_NoBreachWritesOnlyState(t *testing.T) {
	owner := ownerPool(t, sharedDB())
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	res := mustProcess(t, newStore(t, nil), f.event(t, t0, m{"age", "psi", 0.2}))
	if res.NoBreach != 1 || len(alertsOf(t, owner, rule)) != 0 || len(outboxOf(t, owner, f.tenant)) != 0 || len(auditOf(t, owner, f.tenant)) != 0 {
		t.Fatalf("result %+v", res)
	}
	if st := stateOf(t, owner, rule); st == nil || st.Breached || st.Consecutive != 0 {
		t.Fatalf("state = %+v", st)
	}
}

// AE-01, AE-25, AE-41: only enabled rules of the event's tenant and version
// with the exact (feature, metric) are evaluated; deprecated versions are
// evaluated; another tenant's version is invisible.
func TestRepo_RuleSelection(t *testing.T) {
	owner := ownerPool(t, sharedDB())
	f := newFixture(t, owner)
	other := newFixture(t, owner)
	match := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	disabled := f.addRule(ruleSpec{threshold: 0.2, enabled: false})
	wrongMetric := f.addRule(ruleSpec{metric: "ks", threshold: 0.1, enabled: true})
	wrongCase := f.addRule(ruleSpec{feature: "Age", threshold: 0.2, enabled: true})
	deprecated := f.addVersion("v0", "deprecated")
	depRule := f.addRule(ruleSpec{version: deprecated, threshold: 0.2, enabled: true})
	otherRule := other.addRule(ruleSpec{threshold: 0.2, enabled: true})
	s := newStore(t, nil)

	res := mustProcess(t, s, f.event(t, t0, m{"age", "psi", 0.5}))
	if res.Rules != 1 || len(alertsOf(t, owner, match)) != 1 {
		t.Fatalf("result %+v", res)
	}
	for _, r := range []string{disabled, wrongMetric, wrongCase, depRule, otherRule} {
		if len(alertsOf(t, owner, r)) != 0 || stateOf(t, owner, r) != nil {
			t.Fatalf("rule %s evaluated", r)
		}
	}
	dep := eventSpec{tenant: f.tenant, version: deprecated, start: t0, ms: []m{{"age", "psi", 0.5}}}.decoded(t)
	if res := mustProcess(t, s, dep); res.NewAlerts != 1 || len(alertsOf(t, owner, depRule)) != 1 {
		t.Fatalf("deprecated version not evaluated: %+v", res)
	}
	// Tenant B's event naming tenant A's version: nothing matches, nothing
	// is written for A, and the attempt is a no-op for B.
	cross := eventSpec{tenant: other.tenant, version: f.version, start: t0.Add(time.Hour), ms: []m{{"age", "psi", 0.9}}}.decoded(t)
	if res := mustProcess(t, s, cross); res.Rules != 0 {
		t.Fatalf("cross-tenant event matched %d rules", res.Rules)
	}
	if len(alertsOf(t, owner, match)) != 1 || !stateOf(t, owner, match).Last.Equal(t0) || len(outboxOf(t, owner, other.tenant)) != 0 {
		t.Fatal("cross-tenant event changed tenant A's state")
	}
}

// AE-02, AE-40: a rule change applies to the next event; a disabled rule
// is not evaluated and its open alert stays open with its trigger values.
func TestRepo_RuleChangesAndDisable(t *testing.T) {
	owner := ownerPool(t, sharedDB())
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	s := newStore(t, nil)
	mustProcess(t, s, f.event(t, t0, m{"age", "psi", 0.31}))
	if _, err := owner.Exec(context.Background(), `UPDATE alert_rules SET threshold = 0.5 WHERE id = $1::uuid`, rule); err != nil {
		t.Fatal(err)
	}
	if res := mustProcess(t, s, f.event(t, t0.Add(windowLen), m{"age", "psi", 0.31})); res.NoBreach != 1 {
		t.Fatalf("new threshold not applied: %+v", res)
	}
	if _, err := owner.Exec(context.Background(), `UPDATE alert_rules SET enabled = false WHERE id = $1::uuid`, rule); err != nil {
		t.Fatal(err)
	}
	if res := mustProcess(t, s, f.event(t, t0.Add(2*windowLen), m{"age", "psi", 0.99})); res.Rules != 0 {
		t.Fatalf("disabled rule evaluated: %+v", res)
	}
	as := alertsOf(t, owner, rule)
	if len(as) != 1 || as[0].Status != "new" || as[0].Threshold != 0.2 || as[0].Breaches != 1 {
		t.Fatalf("alert after change/disable = %+v", as)
	}
	if st := stateOf(t, owner, rule); !st.Last.Equal(t0.Add(windowLen)) || st.Consecutive != 0 {
		t.Fatalf("state = %+v", st)
	}
}

// AE-09, AE-10, AE-12, AE-30, AE-60, AE-72: evidence inside the window,
// exactly one reminder at the inclusive boundary (default 1h for a NULL
// window) with the same alert id and a distinct deterministic event id,
// audit only for creation and reminders, and no reminder once acknowledged.
func TestRepo_SuppressionRemindersAndAcknowledged(t *testing.T) {
	owner := ownerPool(t, sharedDB())
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{threshold: 0.2, enabled: true}) // NULL window → default 1h
	s := newStore(t, nil)
	for i := 0; i < 12; i++ { // windows ending t0+5m .. t0+60m: inside [t0+5m, t0+65m)
		mustProcess(t, s, f.event(t, t0.Add(time.Duration(i)*windowLen), m{"age", "psi", 0.3 + float64(i)/100}))
	}
	a := alertsOf(t, owner, rule)[0]
	if a.Breaches != 12 || len(outboxOf(t, owner, f.tenant)) != 1 || len(auditOf(t, owner, f.tenant)) != 1 {
		t.Fatalf("inside the window: alert %+v, outbox %d, audit %d", a, len(outboxOf(t, owner, f.tenant)), len(auditOf(t, owner, f.tenant)))
	}
	if !a.Until.Equal(t0.Add(windowLen + time.Hour)) {
		t.Fatalf("suppressed_until = %v (NULL window must use the 1h default)", a.Until)
	}
	// Window ending exactly at suppressed_until → reminder.
	res := mustProcess(t, s, f.event(t, t0.Add(12*windowLen), m{"age", "psi", 0.4}))
	if res.Reminders != 1 {
		t.Fatalf("boundary result %+v", res)
	}
	a2 := alertsOf(t, owner, rule)
	if len(a2) != 1 || a2[0].ID != a.ID || a2[0].Breaches != 13 || !a2[0].Until.Equal(t0.Add(13*windowLen+time.Hour)) || !a2[0].Notified.Equal(t0.Add(13*windowLen)) {
		t.Fatalf("after reminder: %+v", a2)
	}
	ob := outboxOf(t, owner, f.tenant)
	if len(ob) != 2 || ob[1].Kind != "renotify" || ob[1].Event.GetAlertId() != a.ID || ob[1].EventID == ob[0].EventID ||
		ob[1].EventID != alertEventID(a.ID, kindRenotify, t0.Add(12*windowLen)) || ob[1].Event.GetStatus() != eventsv1.AlertStatus_ALERT_STATUS_NEW ||
		ob[1].Event.GetConsecutiveBreachCount() != 13 {
		t.Fatalf("reminder outbox = %+v", ob)
	}
	au := auditOf(t, owner, f.tenant)
	if len(au) != 2 || au[1].Action != "alert.reminder_issued" || au[1].ResourceID != a.ID {
		t.Fatalf("audit = %+v", au)
	}
	before, _ := au[1].Payload["before"].(map[string]any)
	after, _ := au[1].Payload["after"].(map[string]any)
	if before["suppressed_until"] != t0.Add(windowLen+time.Hour).Format(time.RFC3339Nano) ||
		after["suppressed_until"] != t0.Add(13*windowLen+time.Hour).Format(time.RFC3339Nano) ||
		after["last_notified_at"] != t0.Add(13*windowLen).Format(time.RFC3339Nano) {
		t.Fatalf("reminder audit before %v after %v", before, after)
	}
	// Acknowledge; keep breaching past the next expiry: evidence only.
	if _, err := owner.Exec(context.Background(), `UPDATE alerts SET status = 'acknowledged' WHERE id = $1::uuid`, a.ID); err != nil {
		t.Fatal(err)
	}
	for i := 13; i < 30; i++ {
		mustProcess(t, s, f.event(t, t0.Add(time.Duration(i)*windowLen), m{"age", "psi", 0.5}))
	}
	if a3 := alertsOf(t, owner, rule)[0]; a3.Breaches != 30 || a3.Status != "acknowledged" ||
		len(outboxOf(t, owner, f.tenant)) != 2 || len(auditOf(t, owner, f.tenant)) != 2 {
		t.Fatalf("acknowledged alert: %+v outbox %d audit %d", a3, len(outboxOf(t, owner, f.tenant)), len(auditOf(t, owner, f.tenant)))
	}
}

// AE-14, AE-15, AE-13: recovery never resolves; severity stays warning;
// after a resolution the next breach opens a new alert.
func TestRepo_RecoveryAndResolution(t *testing.T) {
	owner := ownerPool(t, sharedDB())
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{metric: "ks", threshold: 0.1, comparison: "gte", enabled: true})
	s := newStore(t, nil)
	mustProcess(t, s, f.event(t, t0, m{"age", "ks", 1})) // maximal magnitude
	mustProcess(t, s, f.event(t, t0.Add(windowLen), m{"age", "ks", 0.05}))
	as := alertsOf(t, owner, rule)
	if len(as) != 1 || as[0].Status != "new" || as[0].Severity != "warning" || stateOf(t, owner, rule).Consecutive != 0 {
		t.Fatalf("after recovery: %+v", as)
	}
	if _, err := owner.Exec(context.Background(), `UPDATE alerts SET status = 'resolved', resolved_at = now() WHERE id = $1::uuid`, as[0].ID); err != nil {
		t.Fatal(err)
	}
	mustProcess(t, s, f.event(t, t0.Add(2*windowLen), m{"age", "ks", 0.1}))
	as = alertsOf(t, owner, rule)
	if len(as) != 2 || as[0].Status != "resolved" || as[0].Breaches != 1 || as[1].Status != "new" || as[1].ID == as[0].ID {
		t.Fatalf("after resolution: %+v", as)
	}
	var escalated int
	_ = owner.QueryRow(context.Background(), `SELECT count(*) FROM alerts WHERE alert_rule_id = $1::uuid AND (status = 'escalated' OR severity = 'critical')`, rule).Scan(&escalated)
	if escalated != 0 {
		t.Fatal("the engine escalated an alert")
	}
}

// AE-16, AE-17: a duplicate event is a no-op; an older window is ignored.
func TestRepo_DuplicateAndOutOfOrder(t *testing.T) {
	owner := ownerPool(t, sharedDB())
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	s := newStore(t, nil)
	ev := f.event(t, t0.Add(windowLen), m{"age", "psi", 0.3})
	for i := 0; i < 3; i++ {
		res := mustProcess(t, s, ev)
		if (i == 0) != (res.NewAlerts == 1) || (i > 0) != (res.Stale == 1) {
			t.Fatalf("delivery %d: %+v", i, res)
		}
	}
	if res := mustProcess(t, s, f.event(t, t0, m{"age", "psi", 0.9})); res.Stale != 1 {
		t.Fatalf("older window: %+v", res)
	}
	as := alertsOf(t, owner, rule)
	if len(as) != 1 || as[0].Breaches != 1 || as[0].Value != 0.3 || len(outboxOf(t, owner, f.tenant)) != 1 || len(auditOf(t, owner, f.tenant)) != 1 {
		t.Fatalf("after duplicates: %+v", as)
	}
}

// AE-19: concurrent engines processing the same event produce one effect.
func TestRepo_ConcurrentEnginesOneEffect(t *testing.T) {
	owner := ownerPool(t, sharedDB())
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	ev := f.event(t, t0, m{"age", "psi", 0.3})
	const engines = 8
	var wg sync.WaitGroup
	errs := make([]error, engines)
	results := make([]processResult, engines)
	start := make(chan struct{})
	for i := 0; i < engines; i++ {
		s := newStore(t, nil)
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = s.process(context.Background(), ev)
		}(i)
	}
	close(start)
	wg.Wait()
	created, stale := 0, 0
	for i := range errs {
		if errs[i] != nil {
			t.Fatalf("engine %d: %v", i, errs[i])
		}
		created += results[i].NewAlerts
		stale += results[i].Stale
	}
	if created != 1 || stale != engines-1 || len(alertsOf(t, owner, rule)) != 1 || len(outboxOf(t, owner, f.tenant)) != 1 || len(auditOf(t, owner, f.tenant)) != 1 {
		t.Fatalf("created %d stale %d", created, stale)
	}
}

// AE-21, AE-73: a failure at any point inside the transaction commits
// nothing — no alert, state, audit or outbox row — and the retry succeeds
// exactly once. Covers the new-alert and the reminder path.
func TestRepo_AtomicityAtEveryStage(t *testing.T) {
	owner := ownerPool(t, sharedDB())
	crash := errors.New("simulated crash")
	for _, stage := range []string{"rules_locked", "alert_written", "audit_written", "outbox_written", "before_commit"} {
		t.Run("new/"+stage, func(t *testing.T) {
			f := newFixture(t, owner)
			rule := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
			s := newStore(t, nil)
			s.failAt = func(st string) error {
				if st == stage {
					return crash
				}
				return nil
			}
			ev := f.event(t, t0, m{"age", "psi", 0.3})
			if _, err := s.process(context.Background(), ev); !errors.Is(err, crash) {
				t.Fatalf("err = %v", err)
			}
			if len(alertsOf(t, owner, rule)) != 0 || stateOf(t, owner, rule) != nil || len(outboxOf(t, owner, f.tenant)) != 0 || len(auditOf(t, owner, f.tenant)) != 0 {
				t.Fatal("partial commit")
			}
			s.failAt = nil
			mustProcess(t, s, ev)
			mustProcess(t, s, ev)
			if len(alertsOf(t, owner, rule)) != 1 || len(outboxOf(t, owner, f.tenant)) != 1 || len(auditOf(t, owner, f.tenant)) != 1 {
				t.Fatal("retry did not apply exactly once")
			}
		})
	}
	for _, stage := range []string{"alert_written", "audit_written", "outbox_written", "before_commit"} {
		t.Run("reminder/"+stage, func(t *testing.T) {
			f := newFixture(t, owner)
			rule := f.addRule(ruleSpec{threshold: 0.2, window: strp("5m"), enabled: true})
			s := newStore(t, nil)
			mustProcess(t, s, f.event(t, t0, m{"age", "psi", 0.3}))
			before := alertsOf(t, owner, rule)[0]
			s.failAt = func(st string) error {
				if st == stage {
					return crash
				}
				return nil
			}
			ev := f.event(t, t0.Add(windowLen), m{"age", "psi", 0.4})
			if _, err := s.process(context.Background(), ev); !errors.Is(err, crash) {
				t.Fatalf("err = %v", err)
			}
			if a := alertsOf(t, owner, rule)[0]; a != before || !stateOf(t, owner, rule).Last.Equal(t0) ||
				len(outboxOf(t, owner, f.tenant)) != 1 || len(auditOf(t, owner, f.tenant)) != 1 {
				t.Fatal("partial reminder commit")
			}
			s.failAt = nil
			if res := mustProcess(t, s, ev); res.Reminders != 1 {
				t.Fatalf("retry: %+v", res)
			}
			if len(outboxOf(t, owner, f.tenant)) != 2 || len(auditOf(t, owner, f.tenant)) != 2 {
				t.Fatal("reminder retry did not apply exactly once")
			}
		})
	}
}

// failingWriter returns err for every Record call.
type failingWriter struct{ err error }

func (w failingWriter) Record(context.Context, pgx.Tx, audit.Principal, audit.Event) (string, error) {
	return "", w.err
}

// AE-73, AE-74: an audit database failure is retryable and commits
// nothing; an audit rejection is permanent ("audit_rejected") and commits
// nothing.
func TestRepo_AuditFailureClasses(t *testing.T) {
	owner := ownerPool(t, sharedDB())
	cases := map[string]struct {
		err       error
		retryable bool
	}{
		"write":           {fmt.Errorf("%w: connection reset", audit.ErrWrite), true},
		"invalid":         {fmt.Errorf("%w: payload field not allowlisted", audit.ErrInvalidEvent), false},
		"tenant mismatch": {audit.ErrTenantMismatch, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, owner)
			rule := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
			_, err := newStore(t, failingWriter{c.err}).process(context.Background(), f.event(t, t0, m{"age", "psi", 0.3}))
			if !errors.Is(err, c.err) && !errors.Is(err, audit.ErrTenantMismatch) {
				t.Fatalf("err = %v", err)
			}
			retry, reason := classify(err)
			if retry != c.retryable || (!retry && reason != "audit_rejected") {
				t.Fatalf("classify = %v %q", retry, reason)
			}
			if len(alertsOf(t, owner, rule)) != 0 || stateOf(t, owner, rule) != nil || len(outboxOf(t, owner, f.tenant)) != 0 {
				t.Fatal("an audit failure committed the alert")
			}
		})
	}
}

// AE-26, AE-64: errors produced by the real database are classified as the
// design requires.
func TestRepo_ClassificationOfRealDatabaseErrors(t *testing.T) {
	owner := ownerPool(t, sharedDB())
	app := appPool(t, sharedDB())
	a, b := newFixture(t, owner), newFixture(t, owner)
	rule := a.addRule(ruleSpec{threshold: 0.2, enabled: true})
	ctx := context.Background()
	// Task 31: the errors come from the engine's own functions (0032), as the
	// engine raises them; b's tenant does not matter to them (the tenant comes
	// from the rule or alert).
	_ = b
	ins := `SELECT alert_engine_alert_new($1::uuid, now(), now(), 0.3, now() + interval '1 hour')`
	var alertID string
	if err := app.QueryRow(ctx, ins, rule).Scan(&alertID); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		err       error
		code      string
		retryable bool
	}{
		"23505 open-alert race":        {tenantExec(ctx, app, "", ins, rule), "23505", true},
		"23503 rule deleted":           {tenantExec(ctx, app, "", ins, uuid4(t)), "23503", true},
		"42501 no table privilege":     {tenantExec(ctx, app, a.tenant, `INSERT INTO alerts (alert_rule_id, tenant_id, severity, status) VALUES ($1::uuid, $2::uuid, 'warning', 'new')`, rule, a.tenant), "42501", false},
		"42501 alert not open":         {tenantExec(ctx, app, "", `SELECT alert_engine_alert_evidence($1::uuid, now(), now(), 0.3, false)`, uuid4(t)), "42501", false},
		"22P02 invalid text":           {tenantExec(ctx, app, a.tenant, `SELECT 'x'::uuid`), "22P02", false},
		"23514 check violation":        {tenantExec(ctx, app, "", `SELECT alert_engine_outbox_add($1::uuid, $2::uuid, 'bogus', '\x0a'::bytea)`, uuid4(t), alertID), "23514", false},
		"40001 serialization (synth.)": {&pgconn.PgError{Code: "40001"}, "40001", true},
		"40P01 deadlock (synth.)":      {&pgconn.PgError{Code: "40P01"}, "40P01", true},
		"08006 connection (synth.)":    {&pgconn.PgError{Code: "08006"}, "08006", true},
		"context deadline":             {context.DeadlineExceeded, "", true},
	}
	for name, c := range cases {
		if pgCode(c.err) != c.code {
			t.Fatalf("%s: code %q (err %v)", name, pgCode(c.err), c.err)
		}
		if retry, _ := classify(fmt.Errorf("wrapped: %w", c.err)); retry != c.retryable {
			t.Fatalf("%s: retryable = %v", name, retry)
		}
	}
}

// AE-61: evaluation's rule-row lock and Task 18's PATCH/DELETE statements
// interleave without deadlocks or surfaced errors. Task 18's statements run
// as the Alert Rule Service's login (Task 22).
func TestRepo_RuleLockVersusTask18Writes(t *testing.T) {
	owner := ownerPool(t, sharedDB())
	app := rulesPool(t, sharedDB())
	f := newFixture(t, owner)
	rule := f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	spare := f.addRule(ruleSpec{feature: "city", metric: "js_divergence", threshold: 0.5, enabled: true})
	s := newStore(t, nil)
	ctx := context.Background()
	var wg sync.WaitGroup
	var evalErr, patchErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 40 && evalErr == nil; i++ {
			_, evalErr = s.process(ctx, f.event(t, t0.Add(time.Duration(i)*windowLen), m{"age", "psi", 0.1 + float64(i%5)/10}, m{"city", "js_divergence", 0.2}))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 40 && patchErr == nil; i++ {
			patchErr = verifiedExec(ctx, owner, app, f.tenant, `UPDATE alert_rules SET threshold = $2, enabled = true WHERE id = $1::uuid`, rule, 0.15+float64(i%3)/10)
		}
		if patchErr == nil {
			patchErr = verifiedExec(ctx, owner, app, f.tenant, `DELETE FROM alert_rules WHERE id = $1::uuid`, spare)
		}
	}()
	wg.Wait()
	if evalErr != nil || patchErr != nil {
		t.Fatalf("eval err %v, task 18 err %v", evalErr, patchErr)
	}
	// Task 25: Task 18's writes really happened (a login without a verified
	// tenant would have touched no row and still reported no error).
	var spareLeft int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM alert_rules WHERE id = $1::uuid`, spare).Scan(&spareLeft); err != nil || spareLeft != 0 {
		t.Fatalf("Task 18's DELETE did not take effect (%d left, %v)", spareLeft, err)
	}
}

// AE-78: alert audit records are append-only for every runtime role.
func TestRepo_AlertAuditRecordsImmutableForRuntimeRoles(t *testing.T) {
	owner := ownerPool(t, sharedDB())
	app := appPool(t, sharedDB())
	relay := relayPool(t, sharedDB())
	f := newFixture(t, owner)
	f.addRule(ruleSpec{threshold: 0.2, enabled: true})
	mustProcess(t, newStore(t, nil), f.event(t, t0, m{"age", "psi", 0.3}))
	if len(auditOf(t, owner, f.tenant)) != 1 {
		t.Fatal("no audit record")
	}
	ctx := context.Background()
	for name, c := range map[string]struct {
		p   *pgxpool.Pool
		sql string
	}{
		"app reads audit outbox":     {app, `SELECT count(*) FROM audit_outbox`},
		"app updates audit outbox":   {app, `UPDATE audit_outbox SET summary = 'x' WHERE resource_type = 'alert'`},
		"app deletes audit outbox":   {app, `DELETE FROM audit_outbox WHERE resource_type = 'alert'`},
		"app updates pointers":       {app, `UPDATE audit_log_pointers SET summary = 'x'`},
		"app deletes pointers":       {app, `DELETE FROM audit_log_pointers`},
		"alert relay reads audit":    {relay, `SELECT count(*) FROM audit_outbox`},
		"alert relay updates audit":  {relay, `UPDATE audit_outbox SET published_at = now()`},
		"alert relay reads pointers": {relay, `SELECT count(*) FROM audit_log_pointers`},
	} {
		if err := tenantExec(ctx, c.p, f.tenant, c.sql); pgCode(err) != "42501" {
			t.Fatalf("%s: err = %v, want 42501", name, err)
		}
	}
}

// AE-11: event-time determinism — the same event sequence replayed into a
// fresh database yields the same alerts, state, notifications and audit
// records (ids and wall-clock timestamps aside), and replaying it again
// over the same database changes nothing.
func TestRepo_ReplayIntoFreshDatabaseIsDeterministic(t *testing.T) {
	tenant, model, version, rule := uuid4(t), uuid4(t), uuid4(t), uuid4(t)
	values := []float64{0.3, 0.3, 0.1, 0.3, 0.3, 0.3, 0.1, 0.1, 0.3, 0.3, 0.3, 0.3, 0.3, 0.3}
	run := func() string {
		db, _ := scratchDB(t)
		applyMigrations(t, db, "")
		owner := ownerPool(t, db)
		ctx := context.Background()
		if _, err := owner.Exec(ctx, `INSERT INTO tenants (id, name, tier, region) VALUES ($1::uuid, 'det', 'standard', 'us-east-1')`, tenant); err != nil {
			t.Fatal(err)
		}
		f := &fixture{t: t, owner: owner, tenant: tenant, model: model, version: version}
		if _, err := owner.Exec(ctx, `INSERT INTO models (id, tenant_id, name) VALUES ($1::uuid, $2::uuid, 'det')`, model, tenant); err != nil {
			t.Fatal(err)
		}
		if _, err := owner.Exec(ctx, `INSERT INTO model_versions (id, model_id, tenant_id, version_label, feature_schema, status)
			VALUES ($1::uuid, $2::uuid, $3::uuid, 'v1', '{"age":"number"}', 'active')`, version, model, tenant); err != nil {
			t.Fatal(err)
		}
		if _, err := owner.Exec(ctx, `INSERT INTO alert_rules (id, model_version_id, tenant_id, feature_name, metric_type, threshold, comparison, suppression_window, enabled)
			VALUES ($1::uuid, $2::uuid, $3::uuid, 'age', 'psi', 0.2, 'gt', '15m', true)`, rule, version, tenant); err != nil {
			t.Fatal(err)
		}
		s := &store{pool: appPool(t, db), audit: newEngineAudit(), timeout: 10 * time.Second, defaultWindow: time.Hour}
		snapshot := func() string {
			var b strings.Builder
			for _, a := range alertsOf(t, owner, rule) {
				a.ID = ""
				fmt.Fprintf(&b, "alert %+v\n", a)
			}
			fmt.Fprintf(&b, "state %+v\n", *stateOf(t, owner, rule))
			for _, o := range outboxOf(t, owner, tenant) {
				e := o.Event
				fmt.Fprintf(&b, "outbox %s %s %s %v %v %d %s %s\n", o.Kind, e.GetMetadata().GetOccurredAt().AsTime(), e.GetFeatureName(),
					e.GetThreshold(), e.GetObservedValue(), e.GetConsecutiveBreachCount(), e.GetSeverity(), e.GetStatus())
			}
			for _, a := range auditOf(t, owner, tenant) {
				if after, ok := a.Payload["after"].(map[string]any); ok {
					delete(after, "id")
				}
				p, _ := json.Marshal(a.Payload)
				fmt.Fprintf(&b, "audit %s %s %s\n", a.Action, a.ActorSubject, p)
			}
			return b.String()
		}
		for i, v := range values {
			mustProcess(t, s, f.event(t, t0.Add(time.Duration(i)*windowLen), m{"age", "psi", v}))
		}
		first := snapshot()
		for i, v := range values { // full replay: every event is a no-op
			if res := mustProcess(t, s, f.event(t, t0.Add(time.Duration(i)*windowLen), m{"age", "psi", v})); res.Stale != 1 {
				t.Fatalf("replayed window %d: %+v", i, res)
			}
		}
		if again := snapshot(); again != first {
			t.Fatalf("replay changed the database:\n%s\nvs\n%s", first, again)
		}
		return first
	}
	a, b := run(), run()
	if a != b {
		t.Fatalf("fresh databases differ:\n%s\nvs\n%s", a, b)
	}
	if !strings.Contains(a, "outbox renotify") || strings.Count(a, "audit alert.") < 2 {
		t.Fatalf("sequence did not exercise a reminder:\n%s", a)
	}
}
