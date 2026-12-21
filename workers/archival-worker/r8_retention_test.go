package main

import (
	"context"
	"errors"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// r8 retention: the purge deletes only the policy tenant's date folders
// older than N days, and never another tenant's objects.

var purgeNow = time.Date(2026, 12, 9, 15, 4, 5, 0, time.UTC)

// tenantHex has letters, so upper-casing it really changes it (tenantA is
// all digits).
const tenantHex = "abcdef01-2345-4678-89ab-cdef01234567"

func archKey(tenant, date, name string) string {
	return "tenant_id=" + tenant + "/date=" + date + "/" + name
}

// memArchive is an in-memory archiveBrowser. With leaky set, ListKeys
// ignores the prefix and returns EVERY key, simulating a buggy or hostile
// listing: the purge must still never delete another tenant's object.
type memArchive struct {
	mu      sync.Mutex
	keys    map[string]bool
	leaky   bool
	listErr map[string]error
	deleted []string
}

func newMemArchive(keys ...string) *memArchive {
	m := &memArchive{keys: map[string]bool{}, listErr: map[string]error{}}
	for _, k := range keys {
		m.keys[k] = true
	}
	return m
}

func (m *memArchive) ListKeys(_ context.Context, prefix string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.listErr[prefix]; err != nil {
		return nil, err
	}
	var out []string
	for k := range m.keys {
		if m.leaky || strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (m *memArchive) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.keys, key)
	m.deleted = append(m.deleted, key)
	return nil
}

func (m *memArchive) remaining() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k := range m.keys {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

type staticPolicies []retentionPolicy

func (s staticPolicies) Policies(context.Context) ([]retentionPolicy, error) { return s, nil }

func TestRetention_KeyDateParsing(t *testing.T) {
	good := archKey(tenantA, "2026-12-01", "predictions.raw-p00000-00000000000000000000-00000000000000000009.parquet")
	if d, ok := archiveKeyDate(good, tenantA); !ok || !d.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("good key: %v %v", d, ok)
	}
	bad := map[string]string{
		"other tenant":       archKey(tenantB, "2026-12-01", "a.parquet"),
		"upper-case tenant":  archKey(strings.ToUpper(tenantHex), "2026-12-01", "a.parquet"),
		"nested deeper":      "tenant_id=" + tenantA + "/date=2026-12-01/x/a.parquet",
		"no date folder":     "tenant_id=" + tenantA + "/a.parquet",
		"bad date":           archKey(tenantA, "2026-13-01", "a.parquet"),
		"short date":         archKey(tenantA, "2026-1-01", "a.parquet"),
		"not parquet":        archKey(tenantA, "2026-12-01", "a.json"),
		"empty name":         archKey(tenantA, "2026-12-01", ""),
		"traversal":          "tenant_id=" + tenantA + "/../tenant_id=" + tenantB + "/a.parquet",
		"prefix-only match":  "tenant_id=" + tenantA + "x/date=2026-12-01/a.parquet",
		"different leading":  "x/tenant_id=" + tenantA + "/date=2026-12-01/a.parquet",
		"date prefix spoof":  "tenant_id=" + tenantA + "/dated=2026-12-01/a.parquet",
		"trailing slash dir": archKey(tenantA, "2026-12-01", "") + "/",
	}
	for name, k := range bad {
		tenant := tenantA
		if name == "upper-case tenant" {
			tenant = tenantHex
		}
		if _, ok := archiveKeyDate(k, tenant); ok {
			t.Errorf("%s: %q accepted", name, k)
		}
	}
	hexKey := archKey(tenantHex, "2026-12-01", "a.parquet")
	if _, ok := archiveKeyDate(hexKey, tenantHex); !ok {
		t.Error("canonical hex tenant rejected")
	}
	if _, ok := archiveKeyDate(hexKey, strings.ToUpper(tenantHex)); ok {
		t.Error("non-canonical tenant id accepted")
	}
}

func TestRetention_Cutoff(t *testing.T) {
	got := retentionCutoff(purgeNow, 7)
	if want := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("cutoff = %v, want %v", got, want)
	}
	// Time of day and zone do not matter: the cutoff is a UTC date.
	ist := time.FixedZone("IST", 5*3600+1800)
	if got := retentionCutoff(time.Date(2026, 12, 10, 1, 0, 0, 0, ist), 7); !got.Equal(time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("cutoff in IST = %v", got)
	}
}

func TestRetention_DeletesOnlyOldFoldersOfThePolicyTenant(t *testing.T) {
	m := newMemArchive(
		archKey(tenantA, "2026-11-30", "a.parquet"), // older than 7 days → deleted
		archKey(tenantA, "2026-12-01", "a.parquet"), // older than 7 days → deleted
		archKey(tenantA, "2026-12-01", "b.parquet"), // older than 7 days → deleted
		archKey(tenantA, "2026-12-02", "a.parquet"), // exactly 7 days → kept
		archKey(tenantA, "2026-12-09", "a.parquet"), // today → kept
		archKey(tenantB, "2026-11-30", "a.parquet"), // tenant B has no policy → kept
		archKey(tenantB, "2026-12-01", "a.parquet"),
		// unknown layout → kept
		"tenant_id="+tenantA+"/notes.txt",
	)
	res, err := runPurge(context.Background(), staticPolicies{{TenantID: tenantA, RawArchiveDays: 7}}, m, purgeNow)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		archKey(tenantA, "2026-12-02", "a.parquet"),
		archKey(tenantA, "2026-12-09", "a.parquet"),
		"tenant_id=" + tenantA + "/notes.txt",
		archKey(tenantB, "2026-11-30", "a.parquet"),
		archKey(tenantB, "2026-12-01", "a.parquet"),
	}
	sort.Strings(want)
	if got := m.remaining(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("remaining:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if res.Tenants != 1 || res.Deleted != 3 || res.Kept != 2 || res.Ignored != 1 || res.Errors != 0 {
		t.Fatalf("result = %+v", res)
	}
}

// The core isolation property: even when the storage listing returns other
// tenants' keys (a bug or a hostile store), none of them is deleted.
func TestRetention_NeverDeletesAnotherTenantsObjects_EvenIfListingLeaks(t *testing.T) {
	var keys []string
	for _, tn := range []string{tenantA, tenantB} {
		for _, d := range []string{"2020-01-01", "2026-11-01", "2026-12-09"} {
			keys = append(keys, archKey(tn, d, "a.parquet"))
		}
	}
	m := newMemArchive(keys...)
	m.leaky = true
	if _, err := runPurge(context.Background(), staticPolicies{{TenantID: tenantA, RawArchiveDays: 1}}, m, purgeNow); err != nil {
		t.Fatal(err)
	}
	for _, k := range m.deleted {
		if !strings.HasPrefix(k, "tenant_id="+tenantA+"/") {
			t.Fatalf("deleted another tenant's object: %s", k)
		}
	}
	for _, d := range []string{"2020-01-01", "2026-11-01", "2026-12-09"} {
		if !m.keys[archKey(tenantB, d, "a.parquet")] {
			t.Fatalf("tenant B object for %s was deleted", d)
		}
	}
	if len(m.deleted) != 2 {
		t.Fatalf("deleted = %v, want tenant A's two old objects", m.deleted)
	}
}

func TestRetention_DeleteOwnedRefusesForeignKeys(t *testing.T) {
	m := newMemArchive(archKey(tenantB, "2020-01-01", "a.parquet"))
	err := deleteOwned(context.Background(), m, archKey(tenantB, "2020-01-01", "a.parquet"), tenantA)
	if !errors.Is(err, errNotOwned) || len(m.deleted) != 0 {
		t.Fatalf("err=%v deleted=%v", err, m.deleted)
	}
}

func TestRetention_InvalidPoliciesDeleteNothing(t *testing.T) {
	keys := []string{archKey(tenantA, "2020-01-01", "a.parquet"), archKey(tenantB, "2020-01-01", "a.parquet"),
		archKey(tenantHex, "2020-01-01", "a.parquet")}
	for name, p := range map[string]retentionPolicy{
		"upper-case tenant": {TenantID: strings.ToUpper(tenantHex), RawArchiveDays: 1},
		"not a uuid":        {TenantID: "../", RawArchiveDays: 1},
		"empty tenant":      {TenantID: "", RawArchiveDays: 1},
		"zero days":         {TenantID: tenantA, RawArchiveDays: 0},
		"negative days":     {TenantID: tenantA, RawArchiveDays: -5},
		"too many days":     {TenantID: tenantA, RawArchiveDays: maxRetentionDays + 1},
	} {
		m := newMemArchive(keys...)
		res, err := runPurge(context.Background(), staticPolicies{p}, m, purgeNow)
		if err != nil || res.Errors != 1 || len(m.deleted) != 0 {
			t.Errorf("%s: err=%v res=%+v deleted=%v", name, err, res, m.deleted)
		}
	}
}

func TestRetention_OneTenantsFailureDoesNotStopOthers(t *testing.T) {
	m := newMemArchive(archKey(tenantA, "2020-01-01", "a.parquet"), archKey(tenantB, "2020-01-01", "a.parquet"))
	m.listErr[tenantPrefix(tenantA)] = errors.New("boom")
	res, err := runPurge(context.Background(), staticPolicies{
		{TenantID: tenantA, RawArchiveDays: 1}, {TenantID: tenantB, RawArchiveDays: 1},
	}, m, purgeNow)
	if err != nil || res.Errors != 1 || res.Deleted != 1 || !m.keys[archKey(tenantA, "2020-01-01", "a.parquet")] {
		t.Fatalf("err=%v res=%+v remaining=%v", err, res, m.remaining())
	}
}

type failingPolicies struct{}

func (failingPolicies) Policies(context.Context) ([]retentionPolicy, error) {
	return nil, errors.New("db down")
}

func TestRetention_PolicyReadFailureDeletesNothing(t *testing.T) {
	m := newMemArchive(archKey(tenantA, "2020-01-01", "a.parquet"))
	if _, err := runPurge(context.Background(), failingPolicies{}, m, purgeNow); err == nil || len(m.deleted) != 0 {
		t.Fatalf("err=%v deleted=%v", err, m.deleted)
	}
}

func TestRetention_LoopRunsAtStartAndStops(t *testing.T) {
	m := newMemArchive(archKey(tenantA, "2020-01-01", "a.parquet"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		retentionLoop(ctx, staticPolicies{{TenantID: tenantA, RawArchiveDays: 1}}, m, time.Hour, func() time.Time { return purgeNow })
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if len(m.remaining()) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("purge did not run at start-up")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("loop did not stop")
	}
}

// ---- s3Store.ListKeys / Delete against the S3 fake ----

func TestRetention_S3StoreListsAllPagesAndDeletes(t *testing.T) {
	f := newFakeS3(t)
	store := newS3Store(fakeS3Config(f), nil, 1)
	ctx := context.Background()
	if _, err := store.EnsureBucket(ctx); err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, d := range []string{"2026-11-01", "2026-11-02", "2026-11-03"} {
		for _, n := range []string{"a.parquet", "b.parquet"} {
			k := archKey(tenantA, d, n)
			want = append(want, k)
			if err := store.Put(ctx, k, []byte("x")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := store.Put(ctx, archKey(tenantB, "2026-11-01", "a.parquet"), []byte("x")); err != nil {
		t.Fatal(err)
	}
	got, err := store.ListKeys(ctx, tenantPrefix(tenantA))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("ListKeys = %v", got)
	}
	f.mu.Lock()
	pages := f.listCalls
	f.mu.Unlock()
	if pages != 3 {
		t.Fatalf("pages = %d, want 3 (pagination followed)", pages)
	}
	if _, err := store.ListKeys(ctx, ""); err == nil {
		t.Fatal("empty prefix was listed")
	}

	res, err := runPurge(ctx, staticPolicies{{TenantID: tenantA, RawArchiveDays: 37}}, store, purgeNow)
	if err != nil {
		t.Fatal(err)
	}
	// cutoff 2026-11-02: only the 2026-11-01 folder of tenant A goes.
	objs := f.objects("fddp-raw-predictions")
	if res.Deleted != 2 || objs[archKey(tenantA, "2026-11-01", "a.parquet")] != nil ||
		objs[archKey(tenantA, "2026-11-02", "a.parquet")] == nil || objs[archKey(tenantB, "2026-11-01", "a.parquet")] == nil {
		t.Fatalf("res=%+v objects=%d", res, len(objs))
	}
}

// ---- configuration ----

func TestRetention_Config(t *testing.T) {
	c, err := loadConfig(envOf(baseEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if !c.RetentionEnabled || c.RetentionInterval != 24*time.Hour || c.RetentionDB.User != "fddp_archive_retention" ||
		c.RetentionDB.DBName != "fddp" || c.RetentionDB.Port != "5432" {
		t.Fatalf("retention defaults = %+v", c)
	}
	env := baseEnv()
	delete(env, "POSTGRES_PASSWORD")
	if _, err := loadConfig(envOf(env)); err == nil || !strings.Contains(err.Error(), "POSTGRES_PASSWORD") {
		t.Fatalf("missing password: err = %v", err)
	}
	env["ARCHIVE_RETENTION_ENABLED"] = "false"
	if c, err := loadConfig(envOf(env)); err != nil || c.RetentionEnabled {
		t.Fatalf("disabled: %v %+v", err, c)
	}
	for k, v := range map[string]string{
		"ARCHIVE_RETENTION_ENABLED":  "sometimes",
		"ARCHIVE_RETENTION_INTERVAL": "30s",
		"POSTGRES_PORT":              "99999",
	} {
		env := baseEnv()
		env[k] = v
		if _, err := loadConfig(envOf(env)); err == nil || !strings.Contains(err.Error(), k) {
			t.Errorf("%s=%s: err = %v", k, v, err)
		}
	}
	env = baseEnv()
	env["POSTGRES_PORT"] = "bad"
	_, err = loadConfig(envOf(env))
	c, _ = loadConfig(envOf(baseEnv()))
	for _, s := range []string{err.Error(), c.summary(), c.RetentionDB.Host} {
		if strings.Contains(s, testDBPassword) {
			t.Fatalf("database password leaked: %s", s)
		}
	}
	if !strings.Contains(c.summary(), "retention=on") {
		t.Fatalf("summary = %s", c.summary())
	}
}

func TestRetention_DSNEscapesPassword(t *testing.T) {
	d := retentionDB{Host: "db", Port: "5432", User: "fddp_archive_retention", Password: "p@ss:/w#?%", DBName: "fddp"}
	cfg, err := pgx.ParseConfig(d.dsn())
	if err != nil || cfg.Password != d.Password || cfg.Host != "db" || cfg.Database != "fddp" {
		t.Fatalf("dsn round trip: %v %+v", err, cfg)
	}
}

// ---- real PostgreSQL (skipped unless the harness provides it) ----

// TestRetention_PolicySourceAgainstPostgres needs TEST_POSTGRES_OWNER_DSN
// (to create tenants) and TEST_ARCHIVE_RETENTION_PASSWORD (the password the
// harness set for fddp_archive_retention).
func TestRetention_PolicySourceAgainstPostgres(t *testing.T) {
	ownerDSN, pw := os.Getenv("TEST_POSTGRES_OWNER_DSN"), os.Getenv("TEST_ARCHIVE_RETENTION_PASSWORD")
	if ownerDSN == "" || pw == "" {
		t.Skip("TEST_POSTGRES_OWNER_DSN / TEST_ARCHIVE_RETENTION_PASSWORD not set")
	}
	ctx := context.Background()
	owner, err := pgx.Connect(ctx, ownerDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close(ctx)
	oc := owner.Config()
	var a, b string
	if err := owner.QueryRow(ctx, `INSERT INTO tenants (name, tier, region, retention_policy)
		VALUES ('ret-a', 'free', 'eu', '{"version": 1, "raw_archive_days": 30}') RETURNING id::text`).Scan(&a); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `INSERT INTO tenants (name, tier, region) VALUES ('ret-b', 'free', 'eu') RETURNING id::text`).Scan(&b); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = owner.Exec(context.Background(), `DELETE FROM tenants WHERE id IN ($1, $2)`, a, b) })

	src := pgPolicySource{db: retentionDB{Host: oc.Host, Port: strconv.Itoa(int(oc.Port)), User: "fddp_archive_retention",
		Password: pw, DBName: oc.Database, Timeout: 10 * time.Second}}
	ps, err := src.Policies(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var sawA, sawB bool
	for _, p := range ps {
		sawA = sawA || (p.TenantID == a && p.RawArchiveDays == 30)
		sawB = sawB || p.TenantID == b
	}
	if !sawA || sawB {
		t.Fatalf("policies = %+v (want tenant A with 30 days, not tenant B with {})", ps)
	}

	// The role can do nothing else.
	rc, err := pgx.Connect(ctx, src.db.dsn())
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close(ctx)
	for _, q := range []string{`SELECT count(*) FROM tenants`, `SELECT count(*) FROM baselines`,
		`SELECT count(*) FROM list_baselines_pending_stats(1)`} {
		var n int
		if err := rc.QueryRow(ctx, q).Scan(&n); err == nil {
			t.Errorf("fddp_archive_retention could run %q", q)
		}
	}

	// The policy format is enforced by the database.
	for _, bad := range []string{`{"raw_archive_days": 30}`, `{"version": 1, "raw_archive_days": 0}`,
		`{"version": 1, "raw_archive_days": "30"}`, `{"version": 2, "raw_archive_days": 30}`,
		`{"version": 1, "raw_archive_days": 30, "extra": true}`, `{"version": 1, "raw_archive_days": 30.5}`,
		`{"version": 1, "raw_archive_days": 36501}`, `[]`} {
		if _, err := owner.Exec(ctx, `UPDATE tenants SET retention_policy = $1::jsonb WHERE id = $2`, bad, a); err == nil {
			t.Errorf("policy %s accepted", bad)
		}
	}
}
