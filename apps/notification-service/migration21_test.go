package main

// Migration 0023 tests (Task 21, SP-29–SP-33). Every test runs in a
// DISPOSABLE scratch database created and dropped by the test itself
// (scratchDB). 0023 is NOT approved for deployment.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

const mig0023 = "0023_notification_slack_pagerduty.sql"

// scratchNameRE is the only database-name pattern the Task 21 migration
// tests touch (SP-33).
var scratchNameRE = regexp.MustCompile(`^nt_test_[0-9a-f]{8}$`)

// guardScratch refuses any database that is not a scratch database this
// test created (SP-33).
func guardScratch(t *testing.T, db string, created map[string]bool) {
	t.Helper()
	if err := scratchGuard(db, created); err != nil {
		t.Fatal(err)
	}
}

func scratchGuard(db string, created map[string]bool) error {
	if db == "fddp" || !scratchNameRE.MatchString(db) || !created[db] {
		return fmt.Errorf("refusing to touch database %q: not a scratch database created by this test", db)
	}
	return nil
}

func applyFile(t *testing.T, db, name string) {
	t.Helper()
	if err := applyFileErr(db, name); err != nil {
		t.Fatalf("%s: %s", name, errorClass(err))
	}
}

func applyFileErr(db, name string) error {
	b, err := os.ReadFile(filepath.Join(repoRootDir(), "packages", "db-schema", "migrations", name))
	if err != nil {
		return err
	}
	return execAdmin(context.Background(), db, string(b))
}

func reverse0023(db string) error {
	b, err := os.ReadFile(filepath.Join("testdata", "0023_reverse.sql"))
	if err != nil {
		return err
	}
	return execAdmin(context.Background(), db, string(b))
}

func diffCatalog(a, b map[string]bool) (removed, added []string) {
	for s := range a {
		if !b[s] {
			removed = append(removed, s)
		}
	}
	for s := range b {
		if !a[s] {
			added = append(added, s)
		}
	}
	sort.Strings(removed)
	sort.Strings(added)
	return
}

// tableChecksums: per public table, row count and an order-independent
// checksum of every row's text.
func tableChecksums(t *testing.T, db string) map[string]string {
	t.Helper()
	p := dbPool(t, db)
	rows, err := p.Query(context.Background(), `SELECT tablename FROM pg_tables WHERE schemaname = 'public' ORDER BY 1`)
	if err != nil {
		t.Fatal(errorClass(err))
	}
	var tables []string
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		tables = append(tables, s)
	}
	rows.Close()
	out := map[string]string{}
	for _, tb := range tables {
		var sum string
		if err := p.QueryRow(context.Background(), `SELECT count(*)::text || ':' || coalesce(md5(string_agg(md5(x::text), '' ORDER BY md5(x::text))), '') FROM `+tb+` x`).Scan(&sum); err != nil {
			t.Fatalf("checksum %s: %s", tb, errorClass(err))
		}
		out[tb] = sum
	}
	return out
}

func only0023Constraints(entries []string) bool {
	for _, s := range entries {
		if !strings.Contains(s, ":notification_dispatches_channel_type_check:") && !strings.Contains(s, ":notification_channels_provider_secret_check:") {
			return false
		}
	}
	return true
}

// SP-29: 0001–0023 apply on a fresh scratch database through migrate.sh;
// a re-run applies nothing.
func TestSP29_0023FreshAndRerun(t *testing.T) {
	needDB(t)
	db, _ := scratchDB(t)
	guardScratch(t, db, map[string]bool{db: true})
	out, err := runMigrate(t, db)
	if err != nil || !strings.Contains(out, "[APPLY] "+mig0023) {
		t.Fatalf("first run: %v\n%s", err, out)
	}
	out, err = runMigrate(t, db)
	if err != nil || strings.Contains(out, "[APPLY]") || !strings.Contains(out, "[SKIP]  "+mig0023) {
		t.Fatalf("re-run is not a no-op: %v\n%s", err, out)
	}
	// Re-applying the raw text fails closed (entry checks) and changes nothing.
	before := catalog(t, db)
	if applyFileErr(db, mig0023) == nil {
		t.Fatal("re-applying 0023 succeeded")
	}
	if r, a := diffCatalog(before, catalog(t, db)); len(r)+len(a) != 0 {
		t.Fatalf("a failed re-apply changed the catalog: -%v +%v", r, a)
	}
}

// SP-30: upgrading a populated 0020 scratch database preserves row counts
// and per-table checksums; the catalog diff shows only the two constraints.
func TestSP30_0023UpgradePreservesData(t *testing.T) {
	needDB(t)
	db, _ := scratchDB(t)
	guardScratch(t, db, map[string]bool{db: true})
	applyUpTo(t, db, "0023")
	owner := dbPool(t, db)
	f := newFixture(t, owner)
	keys, _ := testKeyring(t)
	email, _ := f.channel(keys, typeEmail, "sp30@example.com", true, false)
	hook, _ := f.channel(keys, typeWebhook, "https://hooks.example.com/sp30", true, false)
	al := f.alert()
	for _, ch := range []struct{ id, typ string }{{email, typeEmail}, {hook, typeWebhook}} {
		nid := uuid4()
		mustExec(t, owner, `INSERT INTO notification_dispatches (id, tenant_id, alert_id, alert_event_id, notification_channel_id, channel_type, alert_snapshot)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6, '{"severity":"warning"}'::jsonb)`, nid, f.tenant, al, uuid4(), ch.id, ch.typ)
		mustExec(t, owner, `INSERT INTO notification_outbox (event_id, tenant_id, notification_id, attempt_number, payload) VALUES ($1::uuid, $2::uuid, $3::uuid, 1, '\x01'::bytea)`,
			uuid4(), f.tenant, nid)
	}
	cat0, data0 := catalog(t, db), tableChecksums(t, db)
	applyFile(t, db, mig0023)
	cat1, data1 := catalog(t, db), tableChecksums(t, db)
	for tb, s := range data0 {
		if data1[tb] != s {
			t.Fatalf("table %s changed: %s -> %s", tb, s, data1[tb])
		}
	}
	removed, added := diffCatalog(cat0, cat1)
	if len(removed) != 1 || len(added) != 2 || !only0023Constraints(removed) || !only0023Constraints(added) {
		t.Fatalf("catalog diff is not exactly the two constraints:\n-%s\n+%s", strings.Join(removed, "\n-"), strings.Join(added, "\n+"))
	}
}

// SP-31: constraint behaviour.
func TestSP31_0023ConstraintBehaviour(t *testing.T) {
	needDB(t)
	db, _ := scratchDB(t)
	guardScratch(t, db, map[string]bool{db: true})
	applyUpTo(t, db, "0023")
	owner := dbPool(t, db)
	f := newFixture(t, owner)
	keys, _ := testKeyring(t)
	al := f.alert()
	old := uuid4() // a pre-0023 slack row without a credential
	mustExec(t, owner, `INSERT INTO notification_channels (id, tenant_id, type, config, verified) VALUES ($1::uuid, $2::uuid, 'slack', '{}'::jsonb, true)`, old, f.tenant)
	slackCh := f.providerChannel(keys, typeSlack, synthSlackURL, true, false)
	insertDispatch := func() error {
		_, err := owner.Exec(context.Background(), `INSERT INTO notification_dispatches (id, tenant_id, alert_id, alert_event_id, notification_channel_id, channel_type, alert_snapshot)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, 'slack', '{}'::jsonb)`, uuid4(), f.tenant, al, uuid4(), slackCh)
		return err
	}
	if pgCode(insertDispatch()) != "23514" {
		t.Fatal("a slack dispatch was accepted before 0023")
	}
	applyFile(t, db, mig0023)
	if err := insertDispatch(); err != nil {
		t.Fatalf("a slack dispatch was rejected after 0023: %s", errorClass(err))
	}
	for _, typ := range []string{"slack", "pagerduty"} {
		_, err := owner.Exec(context.Background(), `INSERT INTO notification_channels (tenant_id, type, config, verified) VALUES ($1::uuid, $2, '{}'::jsonb, false)`, f.tenant, typ)
		if pgCode(err) != "23514" {
			t.Fatalf("a new credential-less %s channel was accepted: %s", typ, errorClass(err))
		}
	}
	if count(t, owner, `SELECT count(*) FROM notification_channels WHERE id = $1::uuid`, old) != 1 {
		t.Fatal("the pre-existing credential-less row did not survive")
	}
	// An unexpected definition of the constraint being replaced aborts
	// 0023 with no change.
	db2, _ := scratchDB(t)
	guardScratch(t, db2, map[string]bool{db2: true})
	applyUpTo(t, db2, "0023")
	o2 := dbPool(t, db2)
	mustExec(t, o2, `ALTER TABLE notification_dispatches DROP CONSTRAINT notification_dispatches_channel_type_check`)
	mustExec(t, o2, `ALTER TABLE notification_dispatches ADD CONSTRAINT notification_dispatches_channel_type_check CHECK (channel_type IN ('email', 'webhook', 'sms'))`)
	before := catalog(t, db2)
	if applyFileErr(db2, mig0023) == nil {
		t.Fatal("0023 accepted an unexpected constraint definition")
	}
	if r, a := diffCatalog(before, catalog(t, db2)); len(r)+len(a) != 0 {
		t.Fatalf("the aborted 0023 changed the catalog: -%v +%v", r, a)
	}
}

// SP-32: the reverse script restores the exact pre-0023 catalog; refuses
// (no change) while slack or pagerduty dispatches exist; re-applying
// afterwards succeeds.
func TestSP32_0023Reverse(t *testing.T) {
	needDB(t)
	db, _ := scratchDB(t)
	guardScratch(t, db, map[string]bool{db: true})
	applyUpTo(t, db, "0023")
	pre := catalog(t, db)
	applyFile(t, db, mig0023)
	owner := dbPool(t, db)
	f := newFixture(t, owner)
	keys, _ := testKeyring(t)
	pd := f.providerChannel(keys, typePagerDuty, synthRoutingKey, true, false)
	nid := uuid4()
	mustExec(t, owner, `INSERT INTO notification_dispatches (id, tenant_id, alert_id, alert_event_id, notification_channel_id, channel_type, alert_snapshot)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, 'pagerduty', '{}'::jsonb)`, nid, f.tenant, f.alert(), uuid4(), pd)
	post := catalog(t, db)
	if reverse0023(db) == nil {
		t.Fatal("the reverse script ran with a pagerduty dispatch present")
	}
	if r, a := diffCatalog(post, catalog(t, db)); len(r)+len(a) != 0 {
		t.Fatalf("the refused reverse changed the catalog: -%v +%v", r, a)
	}
	mustExec(t, owner, `DELETE FROM notification_dispatches WHERE id = $1::uuid`, nid)
	if err := reverse0023(db); err != nil {
		t.Fatalf("reverse: %s", errorClass(err))
	}
	if r, a := diffCatalog(pre, catalog(t, db)); len(r)+len(a) != 0 {
		t.Fatalf("reverse did not restore the pre-0023 catalog:\n-%s\n+%s", strings.Join(r, "\n-"), strings.Join(a, "\n+"))
	}
	applyFile(t, db, mig0023)
	if r, a := diffCatalog(post, catalog(t, db)); len(r)+len(a) != 0 {
		t.Fatalf("re-apply after reverse differs: -%v +%v", r, a)
	}
	// The reverse script is never under migrations/.
	files, _ := migrationPaths()
	for _, fp := range files {
		if strings.Contains(strings.ToLower(filepath.Base(fp)), "reverse") {
			t.Fatalf("a reverse script is under migrations: %s", filepath.Base(fp))
		}
	}
}

// SP-33: the harness only touches scratch databases it created; the guard
// refuses fddp and any pre-existing database, and the package database
// itself is a scratch name.
func TestSP33_ScratchOnlyGuard(t *testing.T) {
	needDB(t)
	if !regexp.MustCompile(`^nt_pkg_[0-9a-f]{8}$`).MatchString(pkg.db) {
		t.Fatalf("package database %q is not a scratch name", pkg.db)
	}
	db, _ := scratchDB(t)
	created := map[string]bool{db: true}
	for _, bad := range []string{"fddp", "postgres", "template1", "nt_test_00000000"} {
		if scratchGuard(bad, created) == nil {
			t.Errorf("guard accepted %q", bad)
		}
	}
	guardScratch(t, db, created)
}
