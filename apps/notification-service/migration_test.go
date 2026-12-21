package main

// Migration 0020 tests (NS-37, NS-56, NS-57, NS-65–NS-67, NS-75) — all in
// DISPOSABLE scratch databases created and dropped by the tests. 0020 is
// NOT approved for deployment and depends on the unapproved 0018/0019.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func reverseScript(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "0020_reverse.sql"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// applyFrom applies migrations whose basename sorts at or after from.
func applyFrom(t *testing.T, db, from string) {
	t.Helper()
	files, err := migrationPaths()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if filepath.Base(f) < from {
			continue
		}
		b, _ := os.ReadFile(f)
		if err := execAdmin(context.Background(), db, string(b)); err != nil {
			t.Fatalf("%s: %s", filepath.Base(f), errorClass(err))
		}
	}
}

// applyUpTo applies migrations whose basename sorts before upTo.
func applyUpTo(t *testing.T, db, upTo string) {
	t.Helper()
	files, err := migrationPaths()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if filepath.Base(f) >= upTo {
			break
		}
		b, _ := os.ReadFile(f)
		if err := execAdmin(context.Background(), db, string(b)); err != nil {
			t.Fatalf("%s: %s", filepath.Base(f), errorClass(err))
		}
	}
}

func runMigrate(t *testing.T, db string) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("psql"); err != nil {
		t.Skip("skipping: psql not available")
	}
	u, p := adminUser()
	cmd := exec.Command("bash", filepath.Join(repoRootDir(), "packages", "db-schema", "migrate.sh"))
	cmd.Env = append(os.Environ(), "POSTGRES_HOST="+env("POSTGRES_HOST", "localhost"), "POSTGRES_PORT="+env("POSTGRES_PORT", "5432"),
		"POSTGRES_USER="+u, "POSTGRES_PASSWORD="+p, "POSTGRES_DB="+db)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func dbPool(t *testing.T, db string) *pgxpool.Pool {
	u, p := adminUser()
	return connectAs(t, u, p, db)
}

// catalog is a textual snapshot of the public schema.
func catalog(t *testing.T, db string) map[string]bool {
	t.Helper()
	p := dbPool(t, db)
	qs := []string{
		`SELECT 'col:' || table_name || '.' || column_name || ':' || data_type || ':' || is_nullable || ':' || coalesce(column_default, '')
		   FROM information_schema.columns WHERE table_schema = 'public'`,
		`SELECT 'con:' || conrelid::regclass::text || ':' || conname || ':' || pg_get_constraintdef(oid) FROM pg_constraint WHERE connamespace = 'public'::regnamespace`,
		`SELECT 'pol:' || tablename || ':' || policyname || ':' || cmd || ':' || roles::text || ':' || coalesce(qual, '') || ':' || coalesce(with_check, '')
		   FROM pg_policies WHERE schemaname = 'public'`,
		`SELECT 'grant:' || grantee || ':' || table_name || ':' || privilege_type FROM information_schema.role_table_grants WHERE table_schema = 'public'`,
		`SELECT 'colgrant:' || grantee || ':' || table_name || '.' || column_name || ':' || privilege_type FROM information_schema.column_privileges WHERE table_schema = 'public'`,
		`SELECT 'idx:' || indexname || ':' || indexdef FROM pg_indexes WHERE schemaname = 'public'`,
		`SELECT 'trg:' || tgrelid::regclass::text || ':' || tgname FROM pg_trigger WHERE NOT tgisinternal`,
		`SELECT 'rls:' || relname || ':' || relrowsecurity::text || ':' || relforcerowsecurity::text FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind = 'r'`,
		`SELECT 'fn:' || proname || ':' || md5(prosrc) FROM pg_proc WHERE pronamespace = 'public'::regnamespace`,
		`SELECT 'rel:' || relname || ':' || relkind::text || ':' || pg_get_userbyid(relowner) FROM pg_class WHERE relnamespace = 'public'::regnamespace`,
	}
	out := map[string]bool{}
	for _, q := range qs {
		rows, err := p.Query(context.Background(), q)
		if err != nil {
			t.Fatalf("catalog: %s", errorClass(err))
		}
		for rows.Next() {
			var s string
			_ = rows.Scan(&s)
			out[s] = true
		}
		rows.Close()
	}
	return out
}

var newColumns = []string{"created_at", "verified_at", "disabled_at", "secret_ciphertext", "secret_key_id", "verification_code_hash",
	"verification_expires_at", "verification_attempts", "last_code_sent_at"}

// allowedAddition reports whether a catalog entry is one of 0020's §10.1
// objects.
func allowedAddition(s, relay string) bool {
	for _, n := range []string{"notification_dispatches", "notification_outbox", "notification_quarantine", relay} {
		if strings.Contains(s, n) {
			return true
		}
	}
	for _, c := range newColumns {
		if strings.Contains(s, "notification_channels."+c+":") || strings.Contains(s, "notification_channels_"+c+"_check") {
			return true
		}
	}
	for _, c := range []string{"notification_channels_tenant_id_id_key", "notification_channels_webhook_secret_check", "alerts_tenant_id_id_key"} {
		if strings.Contains(s, ":"+c+":") || strings.HasPrefix(s, "idx:"+c+":") || strings.HasPrefix(s, "rel:"+c+":") {
			return true
		}
	}
	return false
}

// NS-65: 0020 applies on 0001–0019 in a scratch database through
// migrate.sh; re-running the runner is a no-op. NS-37 (real text): the
// real relay role has only outbox SELECT and delivery-column UPDATE.
func TestNS65_MigrationAppliesAndRerunIsNoOp(t *testing.T) {
	needDB(t)
	db, _ := scratchDB(t)
	out, err := runMigrate(t, db)
	if err != nil || !strings.Contains(out, "[APPLY] 0020_notification_delivery.sql") {
		t.Fatalf("first run failed: %v\n%s", err, out)
	}
	out, err = runMigrate(t, db)
	if err != nil || strings.Contains(out, "[APPLY]") || strings.Count(out, "[SKIP]") < 20 {
		t.Fatalf("re-run is not a no-op: %v\n%s", err, out)
	}
	p := dbPool(t, db)
	var attrs string
	_ = p.QueryRow(context.Background(), `SELECT format('%s/%s/%s/%s/%s/%s', rolsuper, rolbypassrls, rolcanlogin, rolcreaterole, rolcreatedb, rolreplication)
		FROM pg_roles WHERE rolname = 'fddp_notification_relay'`).Scan(&attrs)
	if attrs != "f/f/t/f/f/f" {
		t.Fatalf("relay role attributes %q", attrs)
	}
	checkRelayPrivileges(t, p, relayRole)
}

func checkRelayPrivileges(t *testing.T, p *pgxpool.Pool, role string) {
	t.Helper()
	ctx := context.Background()
	q := func(sql string, args ...any) bool {
		var b bool
		if err := p.QueryRow(ctx, sql, args...).Scan(&b); err != nil {
			t.Fatalf("privilege query: %s", errorClass(err))
		}
		return b
	}
	if !q(`SELECT has_table_privilege($1, 'notification_outbox', 'SELECT')`, role) {
		t.Fatal("relay lacks outbox SELECT")
	}
	for _, priv := range []string{"INSERT", "DELETE", "TRUNCATE", "REFERENCES", "TRIGGER"} {
		if q(`SELECT has_table_privilege($1, 'notification_outbox', $2)`, role, priv) {
			t.Fatalf("relay has outbox %s", priv)
		}
	}
	for _, col := range []string{"published_at", "attempts", "last_error", "quarantined_at"} {
		if !q(`SELECT has_column_privilege($1, 'notification_outbox', $2, 'UPDATE')`, role, col) {
			t.Fatalf("relay lacks UPDATE(%s)", col)
		}
	}
	for _, col := range []string{"payload", "tenant_id", "notification_id", "event_id", "attempt_number", "available_at", "seq", "created_at"} {
		if q(`SELECT has_column_privilege($1, 'notification_outbox', $2, 'UPDATE')`, role, col) {
			t.Fatalf("relay may UPDATE %s", col)
		}
	}
	for _, tbl := range []string{"notification_dispatches", "notification_channels", "notification_quarantine", "alerts", "tenants", "audit_outbox", "alert_event_outbox"} {
		for _, priv := range []string{"SELECT", "INSERT", "UPDATE", "DELETE"} {
			if q(`SELECT has_table_privilege($1, $2, $3)`, role, tbl, priv) {
				t.Fatalf("relay has %s on %s", priv, tbl)
			}
		}
	}
	if q(`SELECT EXISTS (SELECT 1 FROM pg_auth_members m JOIN pg_roles r ON r.oid = m.member WHERE r.rolname = $1)`, role) {
		t.Fatal("relay role is a member of another role")
	}
}

// NS-37: the relay role (as a live session) can only read the outbox and
// update the delivery columns.
func TestNS37_RelayRoleSession(t *testing.T) {
	relay := relayPoolT(t)
	checkRelayPrivileges(t, ownerPool(t), pkg.relayUser)
	ctx := context.Background()
	if _, err := relay.Exec(ctx, `SELECT count(*) FROM notification_outbox`); err != nil {
		t.Fatalf("outbox SELECT: %s", errorClass(err))
	}
	if _, err := relay.Exec(ctx, `UPDATE notification_outbox SET attempts = attempts WHERE false`); err != nil {
		t.Fatalf("delivery-column UPDATE: %s", errorClass(err))
	}
	for _, sql := range []string{
		`UPDATE notification_outbox SET payload = payload WHERE false`,
		`DELETE FROM notification_outbox WHERE false`,
		`INSERT INTO notification_outbox (event_id, tenant_id, notification_id, attempt_number, payload) VALUES (gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 1, '\x01')`,
		`SELECT count(*) FROM notification_dispatches`,
		`SELECT count(*) FROM notification_channels`,
		`SELECT count(*) FROM alerts`,
		`SELECT count(*) FROM notification_quarantine`,
	} {
		if _, err := relay.Exec(ctx, sql); pgCode(err) != "42501" {
			t.Fatalf("%q: want 42501, got %s", strings.Fields(sql)[0]+" "+strings.Fields(sql)[1], errorClass(err))
		}
	}
}

// NS-37: an unsafe pre-existing relay role makes 0020 fail before any
// change. The migration text runs with a renamed role so the cluster-wide
// real role is never altered.
func TestNS37_RelayRoleFailsClosed(t *testing.T) {
	needDB(t)
	db, admin := scratchDB(t)
	applyUpTo(t, db, "0020")
	ctx := context.Background()
	adminName, _ := adminUser()
	cases := map[string]string{
		"superuser":   `CREATE ROLE %s NOLOGIN SUPERUSER`,
		"bypassrls":   `CREATE ROLE %s NOLOGIN BYPASSRLS`,
		"createrole":  `CREATE ROLE %s NOLOGIN CREATEROLE`,
		"createdb":    `CREATE ROLE %s NOLOGIN CREATEDB`,
		"replication": `CREATE ROLE %s NOLOGIN REPLICATION`,
		"membership":  `CREATE ROLE %s NOLOGIN; GRANT fddp_app TO %s`,
		"owner":       `CREATE ROLE %s NOLOGIN; ALTER TABLE alerts OWNER TO %s`,
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			role := "nt_t_relay_" + randHex(4)
			sql := strings.ReplaceAll(migration0020Text(), relayRole, role)
			t.Cleanup(func() {
				_ = execAdmin(ctx, db, `ALTER TABLE alerts OWNER TO `+adminName)
				_ = execAdmin(ctx, db, `DROP OWNED BY `+role)
				if _, err := admin.Exec(ctx, `DROP ROLE IF EXISTS `+role); err != nil {
					t.Errorf("drop role: %s", errorClass(err))
				}
			})
			if err := execAdmin(ctx, db, strings.ReplaceAll(setup, "%s", role)); err != nil {
				t.Fatal(errorClass(err))
			}
			for run := 1; run <= 2; run++ {
				err := execAdmin(ctx, db, sql)
				if err == nil || !strings.Contains(err.Error(), "refusing to use it as the notification relay role") {
					t.Fatalf("run %d: want fail-closed, got %v", run, err)
				}
				p := dbPool(t, db)
				if n := count(t, p, `SELECT count(*) FROM pg_class WHERE relname IN ('notification_dispatches','notification_outbox','notification_quarantine')`); n != 0 {
					t.Fatalf("run %d: failed migration created tables", run)
				}
				if n := count(t, p, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'notification_channels' AND column_name = 'disabled_at'`); n != 0 {
					t.Fatalf("run %d: failed migration altered notification_channels", run)
				}
			}
		})
	}
	t.Run("safe-nologin-role-converges", func(t *testing.T) {
		role := "nt_t_relay_" + randHex(4)
		t.Cleanup(func() {
			_ = execAdmin(ctx, db, `DROP OWNED BY `+role)
			_, _ = admin.Exec(ctx, `DROP ROLE IF EXISTS `+role)
		})
		if err := execAdmin(ctx, db, `CREATE ROLE `+role+` NOLOGIN`); err != nil {
			t.Fatal(err)
		}
		if err := execAdmin(ctx, db, strings.ReplaceAll(migration0020Text(), relayRole, role)); err != nil {
			t.Fatalf("safe role rejected: %s", errorClass(err))
		}
		var attrs string
		_ = admin.QueryRow(ctx, `SELECT format('%s/%s/%s', rolsuper, rolbypassrls, rolcanlogin) FROM pg_roles WHERE rolname = $1`, role).Scan(&attrs)
		if attrs != "f/f/t" {
			t.Fatalf("converged role attributes: %s", attrs)
		}
	})
}

// NS-66: 0020 is additive: apart from the two §10.1 ALTERs, no 0001–0019
// object changes; existing grants and policies are unchanged.
// NS-67: the reverse script (test fixture) removes every 0020 object and
// restores the exact 0019 catalog; no reverse script exists under
// packages/db-schema/migrations/.
func TestNS66_NS67_AdditiveAndReverse(t *testing.T) {
	needDB(t)
	db, admin := scratchDB(t)
	applyUpTo(t, db, "0020")
	before := catalog(t, db)
	role := "nt_rev_relay_" + randHex(4)
	t.Cleanup(func() {
		_ = execAdmin(context.Background(), db, `DROP OWNED BY `+role)
		_, _ = admin.Exec(context.Background(), `DROP ROLE IF EXISTS `+role)
	})
	if err := execAdmin(context.Background(), db, strings.ReplaceAll(migration0020Text(), relayRole, role)); err != nil {
		t.Fatalf("0020: %s", errorClass(err))
	}
	after := catalog(t, db)
	var removed, unexpected []string
	for s := range before {
		if !after[s] {
			removed = append(removed, s)
		}
	}
	added := 0
	for s := range after {
		if !before[s] {
			added++
			if !allowedAddition(s, role) {
				unexpected = append(unexpected, s)
			}
		}
	}
	sort.Strings(removed)
	sort.Strings(unexpected)
	if len(removed) > 0 {
		t.Fatalf("0020 changed or removed existing objects:\n%s", strings.Join(removed, "\n"))
	}
	if len(unexpected) > 0 {
		t.Fatalf("0020 added objects outside §10.1:\n%s", strings.Join(unexpected, "\n"))
	}
	if added < 50 {
		t.Fatalf("suspiciously few additions (%d)", added)
	}
	// Reverse.
	if err := execAdmin(context.Background(), db, strings.ReplaceAll(reverseScript(t), relayRole, role)); err != nil {
		t.Fatalf("reverse script: %s", errorClass(err))
	}
	restored := catalog(t, db)
	var diff []string
	for s := range restored {
		if !before[s] {
			diff = append(diff, "+"+s)
		}
	}
	for s := range before {
		if !restored[s] {
			diff = append(diff, "-"+s)
		}
	}
	sort.Strings(diff)
	if len(diff) > 0 {
		t.Fatalf("reverse script did not restore the 0019 catalog:\n%s", strings.Join(diff, "\n"))
	}
	if n := count(t, dbPool(t, db), `SELECT count(*) FROM pg_roles WHERE rolname = $1`, role); n != 0 {
		t.Fatal("reverse script left the relay role")
	}
	// No reverse script in the migrations directory.
	files, _ := migrationPaths()
	for _, f := range files {
		b, _ := os.ReadFile(f)
		low := strings.ToLower(filepath.Base(f))
		if strings.Contains(low, "reverse") || strings.Contains(low, "down") || strings.Contains(low, "rollback") ||
			strings.Contains(string(b), "DROP TABLE IF EXISTS notification_dispatches") || strings.Contains(string(b), "DROP COLUMN IF EXISTS secret_ciphertext") {
			t.Fatalf("a reverse script exists under migrations: %s", filepath.Base(f))
		}
	}
}

// NS-56: RLS defense-in-depth check. (Verifies the policies only; the
// context is caller-settable, so this is not evidence of isolation against
// code that sets the wrong tenant — §8.1.)
func TestNS56_RLSPolicies(t *testing.T) {
	owner, app := ownerPool(t), appPool(t)
	keys, _ := testKeyring(t)
	a, b := newFixture(t, owner), newFixture(t, owner)
	for _, f := range []*fixture{a, b} {
		ch, _ := f.channel(keys, typeWebhook, "https://hooks.example.com/rls", true, false)
		al := f.alert()
		nid := uuid4()
		mustExec(t, owner, `INSERT INTO notification_dispatches (id, tenant_id, alert_id, alert_event_id, notification_channel_id, channel_type, alert_snapshot)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, 'webhook', '{}'::jsonb)`, nid, f.tenant, al, uuid4(), ch)
		mustExec(t, owner, `INSERT INTO notification_outbox (event_id, tenant_id, notification_id, attempt_number, payload) VALUES ($1::uuid, $2::uuid, $3::uuid, 1, '\x01')`,
			uuid4(), f.tenant, nid)
	}
	ctx := context.Background()
	// Task 25 (0026): the API's login needs a verified tenant; Task 30
	// (0031): the router's login has no table privilege. The
	// tenant_isolation policies are observed as fddp_app (the one login on
	// the old path), entered from the owner's session with SET LOCAL ROLE.
	visible := func(tenant, table string) int {
		var n int
		err := inTx(t, owner, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SET LOCAL ROLE fddp_app"); err != nil {
				return err
			}
			if tenant != "" {
				if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL app.tenant_id = '%s'", tenant)); err != nil {
					return err
				}
			}
			return tx.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE tenant_id = $1::uuid`, b.tenant).Scan(&n)
		})
		if err != nil {
			t.Fatalf("%s: %s", table, errorClass(err))
		}
		return n
	}
	for _, table := range []string{"notification_dispatches", "notification_channels"} {
		if visible(a.tenant, table) != 0 || visible("", table) != 0 {
			t.Fatalf("%s: tenant B rows visible under tenant A or no context", table)
		}
		if visible(b.tenant, table) == 0 {
			t.Fatalf("%s: tenant B rows invisible under tenant B", table)
		}
	}
	// fddp_app cannot read the outbox at all (insert only).
	if _, err := app.Exec(ctx, `SELECT count(*) FROM notification_outbox`); pgCode(err) != "42501" {
		t.Fatalf("fddp_app outbox SELECT: %s", errorClass(err))
	}
	// Insert policies: a row for another tenant is rejected.
	err := inTx(t, app, func(tx pgx.Tx) error {
		_, _ = tx.Exec(ctx, fmt.Sprintf("SET LOCAL app.tenant_id = '%s'", a.tenant))
		_, err := tx.Exec(ctx, `INSERT INTO notification_outbox (event_id, tenant_id, notification_id, attempt_number, payload) VALUES (gen_random_uuid(), $1::uuid, gen_random_uuid(), 1, '\x01')`, b.tenant)
		return err
	})
	if pgCode(err) != "42501" {
		t.Fatalf("cross-tenant outbox insert: %s", errorClass(err))
	}
}

// inTx runs fn in one transaction on a connection that is released
// afterwards.
func inTx(t *testing.T, p *pgxpool.Pool, fn func(pgx.Tx) error) error {
	t.Helper()
	c, err := p.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	return pgx.BeginFunc(context.Background(), c.Conn(), fn)
}

// NS-57: fddp_app has no DELETE on the new tables; quarantine is
// append-only (immutability trigger for every role, even the owner).
func TestNS57_NoDeleteAppendOnlyQuarantine(t *testing.T) {
	owner, app := ownerPool(t), appPool(t)
	ctx := context.Background()
	for _, tbl := range []string{"notification_dispatches", "notification_outbox", "notification_quarantine"} {
		if count(t, owner, `SELECT count(*) FROM information_schema.role_table_grants WHERE grantee = 'fddp_app' AND table_name = $1 AND privilege_type IN ('DELETE','TRUNCATE')`, tbl) != 0 {
			t.Fatalf("fddp_app has DELETE/TRUNCATE on %s", tbl)
		}
		if _, err := app.Exec(ctx, `DELETE FROM `+tbl+` WHERE false`); pgCode(err) != "42501" {
			t.Fatalf("fddp_app DELETE %s: %s", tbl, errorClass(err))
		}
	}
	if err := insertQuarantine(ctx, app, "worker", "notifications.dispatch", 0, 1<<40, "test_reason", []byte("x"), "", ""); err != nil {
		t.Fatalf("quarantine insert: %s", errorClass(err))
	}
	if _, err := app.Exec(ctx, `UPDATE notification_quarantine SET reason = 'x' WHERE false`); pgCode(err) != "42501" {
		t.Fatalf("fddp_app UPDATE quarantine: %s", errorClass(err))
	}
	for _, sql := range []string{`UPDATE notification_quarantine SET reason = 'changed'`, `DELETE FROM notification_quarantine`, `TRUNCATE notification_quarantine`} {
		if _, err := owner.Exec(ctx, sql); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Fatalf("owner %q not blocked: %v", sql, err)
		}
	}
	if _, err := app.Exec(ctx, `SELECT record_value FROM notification_quarantine`); pgCode(err) != "42501" {
		t.Fatal("fddp_app may read quarantined record values")
	}
}

// NS-75: composite FKs make cross-tenant references impossible.
func TestNS75_CompositeForeignKeys(t *testing.T) {
	owner := ownerPool(t)
	keys, _ := testKeyring(t)
	a, b := newFixture(t, owner), newFixture(t, owner)
	chA, _ := a.channel(keys, typeEmail, "a@example.com", true, false)
	chB, _ := b.channel(keys, typeEmail, "b@example.com", true, false)
	alA, alB := a.alert(), b.alert()
	ctx := context.Background()
	ins := func(tenant, alert, ch string) error {
		_, err := owner.Exec(ctx, `INSERT INTO notification_dispatches (id, tenant_id, alert_id, alert_event_id, notification_channel_id, channel_type, alert_snapshot)
			VALUES (gen_random_uuid(), $1::uuid, $2::uuid, gen_random_uuid(), $3::uuid, 'email', '{}'::jsonb)`, tenant, alert, ch)
		return err
	}
	if err := ins(a.tenant, alB, chA); pgCode(err) != "23503" {
		t.Fatalf("dispatch → other tenant's alert: %s", errorClass(err))
	}
	if err := ins(a.tenant, alA, chB); pgCode(err) != "23503" {
		t.Fatalf("dispatch → other tenant's channel: %s", errorClass(err))
	}
	nidB := uuid4()
	mustExec(t, owner, `INSERT INTO notification_dispatches (id, tenant_id, alert_id, alert_event_id, notification_channel_id, channel_type, alert_snapshot)
		VALUES ($1::uuid, $2::uuid, $3::uuid, gen_random_uuid(), $4::uuid, 'email', '{}'::jsonb)`, nidB, b.tenant, alB, chB)
	if _, err := owner.Exec(ctx, `INSERT INTO notification_outbox (event_id, tenant_id, notification_id, attempt_number, payload) VALUES (gen_random_uuid(), $1::uuid, $2::uuid, 1, '\x01')`,
		a.tenant, nidB); pgCode(err) != "23503" {
		t.Fatalf("outbox → other tenant's dispatch: %s", errorClass(err))
	}
	if err := ins(a.tenant, alA, chA); err != nil {
		t.Fatalf("same-tenant insert: %s", errorClass(err))
	}
	// The NOT VALID webhook-secret CHECK guards new rows.
	if _, err := owner.Exec(ctx, `INSERT INTO notification_channels (tenant_id, type, config) VALUES ($1::uuid, 'webhook', '{"url":"https://x.example"}'::jsonb)`, a.tenant); pgCode(err) != "23514" {
		t.Fatalf("webhook without secret: %s", errorClass(err))
	}
}

// NS-67: the reverse script in the Decision Addendum is byte-identical to
// the test fixture that NS-67 executes.
func TestNS67_AddendumReverseScriptMatchesFixture(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRootDir(), "docs", "architecture", "Task_20_Decision_Addendum.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	sec := strings.Index(doc, "## 3. Reverse script")
	if sec < 0 {
		t.Fatal("addendum has no reverse-script section")
	}
	start := strings.Index(doc[sec:], "```sql\n")
	end := strings.Index(doc[sec+start+7:], "\n```")
	if start < 0 || end < 0 {
		t.Fatal("addendum reverse script block not found")
	}
	got := doc[sec+start+7 : sec+start+7+end]
	if want := strings.TrimRight(reverseScript(t), "\n"); got != want {
		t.Fatal("the addendum reverse script differs from testdata/0020_reverse.sql")
	}
}
