package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func statsWith(age int) *string {
	s := `{"format_version":1,"features":{"age":{"feature_type":"numeric","bin_edges":[0,10],"counts":[0,` +
		itoa(age) + `,0]}}}`
	return &s
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestBaselineStore_Selection(t *testing.T) {
	pool := oltpPool(t)
	store := &baselineStore{pool: serviceOLTPPool(t), timeout: 10 * time.Second}
	ctx := context.Background()
	base := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)

	t.Run("newest with stats wins; NULL stats ignored", func(t *testing.T) {
		s := seedVersion(t, pool)
		old, newest := newUUID(t), newUUID(t)
		insertBaseline(t, pool, s, old, statsWith(1), base)
		insertBaseline(t, pool, s, newest, statsWith(2), base.Add(time.Hour))
		insertBaseline(t, pool, s, newUUID(t), nil, base.Add(2*time.Hour)) // newer, but no stats
		b, err := store.Latest(ctx, s.tenant, s.version)
		if err != nil {
			t.Fatal(err)
		}
		if b.ID != newest {
			t.Fatalf("selected %s, want %s", b.ID, newest)
		}
		var parsed map[string]any
		if err := json.Unmarshal(b.Stats, &parsed); err != nil || parsed["format_version"].(float64) != 1 {
			t.Fatalf("stats = %s", b.Stats)
		}
	})

	t.Run("equal created_at: highest id wins", func(t *testing.T) {
		s := seedVersion(t, pool)
		lo := "00000000-0000-4000-8000-" + s.tenant[24:]
		hi := "ffffffff-ffff-4fff-bfff-" + s.tenant[24:]
		insertBaseline(t, pool, s, hi, statsWith(2), base)
		insertBaseline(t, pool, s, lo, statsWith(1), base)
		b, err := store.Latest(ctx, s.tenant, s.version)
		if err != nil || b.ID != hi {
			t.Fatalf("got %+v, %v; want %s", b, err, hi)
		}
	})

	t.Run("only NULL stats → unavailable", func(t *testing.T) {
		s := seedVersion(t, pool)
		insertBaseline(t, pool, s, newUUID(t), nil, base)
		if _, err := store.Latest(ctx, s.tenant, s.version); !errors.Is(err, errBaselineUnavailable) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("no baseline → unavailable", func(t *testing.T) {
		s := seedVersion(t, pool)
		if _, err := store.Latest(ctx, s.tenant, s.version); !errors.Is(err, errBaselineUnavailable) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("another tenant's baseline is invisible", func(t *testing.T) {
		owner := seedVersion(t, pool)
		insertBaseline(t, pool, owner, newUUID(t), statsWith(1), base)
		other := seedVersion(t, pool)
		// The other tenant asking for the owner's version sees nothing.
		if _, err := store.Latest(ctx, other.tenant, owner.version); !errors.Is(err, errBaselineUnavailable) {
			t.Fatalf("cross-tenant read: err = %v", err)
		}
		if _, err := store.Latest(ctx, owner.tenant, owner.version); err != nil {
			t.Fatalf("owner read: %v", err)
		}
	})

	t.Run("no tenant context sees nothing", func(t *testing.T) {
		s := seedVersion(t, pool)
		insertBaseline(t, pool, s, newUUID(t), statsWith(1), base)
		var n int
		// Outside SET LOCAL the RLS policy compares against NULL: no rows.
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM baselines WHERE model_version_id = $1::uuid`, s.version).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("visible without tenant context: %d", n)
		}
		// SET LOCAL does not leak onto the pooled connection afterwards.
		if _, err := store.Latest(ctx, s.tenant, s.version); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM baselines WHERE model_version_id = $1::uuid`, s.version).Scan(&n); err != nil || n != 0 {
			t.Fatalf("tenant context leaked: n=%d err=%v", n, err)
		}
	})

	t.Run("no cache: a new baseline is seen immediately", func(t *testing.T) {
		s := seedVersion(t, pool)
		first := newUUID(t)
		insertBaseline(t, pool, s, first, statsWith(1), base)
		if b, _ := store.Latest(ctx, s.tenant, s.version); b == nil || b.ID != first {
			t.Fatal("first")
		}
		second := newUUID(t)
		insertBaseline(t, pool, s, second, statsWith(2), base.Add(time.Minute))
		if b, _ := store.Latest(ctx, s.tenant, s.version); b == nil || b.ID != second {
			t.Fatal("cached result returned")
		}
	})

	t.Run("invalid ids rejected before SQL", func(t *testing.T) {
		if _, err := store.Latest(ctx, "x'; SET ROLE postgres; --", newUUID(t)); !errors.Is(err, errInvalidTenant) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestBaselineStore_DatabaseFailureIsTransient(t *testing.T) {
	pool := oltpPool(t)
	s := seedVersion(t, pool)
	insertBaseline(t, pool, s, newUUID(t), statsWith(1), time.Now())

	// A canceled/expired operation is a transient error, not "unavailable".
	store := &baselineStore{pool: serviceOLTPPool(t), timeout: time.Nanosecond}
	_, err := store.Latest(context.Background(), s.tenant, s.version)
	if err == nil || errors.Is(err, errBaselineUnavailable) {
		t.Fatalf("err = %v, want transient", err)
	}
	// Retrying with a working timeout succeeds.
	store.timeout = 10 * time.Second
	if _, err := store.Latest(context.Background(), s.tenant, s.version); err != nil {
		t.Fatalf("retry: %v", err)
	}
	// A closed pool is transient too.
	d := testDBConfig("POSTGRES", "5432", "fddp_app", "fddp")
	d.Port = 1
	dead := &baselineStore{pool: mustPool(t, d), timeout: time.Second}
	if _, err := dead.Latest(context.Background(), s.tenant, s.version); err == nil || errors.Is(err, errBaselineUnavailable) {
		t.Fatalf("unreachable database: err = %v", err)
	}
}

// mustPool creates a pool without connecting (pgxpool connects lazily).
func mustPool(t *testing.T, d dbConfig) *pgxpool.Pool {
	t.Helper()
	p, err := pgxpool.New(context.Background(), d.connString())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}
