package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// r8: raw-archive retention (FR-14, tenants.retention_policy, migration
// 0022). Once per ARCHIVE_RETENTION_INTERVAL the worker reads every
// tenant's explicit policy {"version":1,"raw_archive_days":N} through the
// narrow function list_retention_policies() (role fddp_archive_retention)
// and deletes that tenant's archive objects in date folders older than N
// days. A tenant whose policy is {} keeps its data forever.
//
// Tenant isolation is enforced at every step, independently:
//  1. the tenant id must be a canonical lower-case UUID;
//  2. listing is limited to the prefix "tenant_id=<tenant>/";
//  3. every listed key must parse as exactly
//     tenant_id=<tenant>/date=<YYYY-MM-DD>/<name>.parquet for THAT tenant,
//     otherwise it is never deleted;
//  4. the delete itself re-checks ownership (deleteOwned).
// Keys the worker does not recognise are left alone.

const (
	defaultRetentionInterval = 24 * time.Hour
	minRetentionInterval     = time.Minute
	maxRetentionInterval     = 7 * 24 * time.Hour
	maxRetentionDays         = 36500
)

var canonicalUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// retentionPolicy is one tenant's explicit policy.
type retentionPolicy struct {
	TenantID       string
	RawArchiveDays int
}

// policySource lists explicit retention policies.
type policySource interface {
	Policies(ctx context.Context) ([]retentionPolicy, error)
}

// archiveBrowser is what the purge needs from object storage.
type archiveBrowser interface {
	// ListKeys returns every key that starts with prefix.
	ListKeys(ctx context.Context, prefix string) ([]string, error)
	// Delete removes exactly one key.
	Delete(ctx context.Context, key string) error
}

// purgeResult summarises one purge run (counts only; no keys or tenant
// data are logged beyond tenant ids).
type purgeResult struct {
	Tenants int
	Deleted int
	Kept    int
	Ignored int // keys under the tenant prefix that do not match the layout
	Errors  int
}

// archiveRoot is the object key root of this worker's source: "" for
// predictions, GroundTruthRoot for labels (Task 27). It is set once at
// start-up (main) before any goroutine runs, and scopes both archiving and
// the retention purge, so a predictions worker never lists or deletes label
// objects and vice versa.
var archiveRoot = ""

func tenantPrefix(tenant string) string { return archiveRoot + "tenant_id=" + tenant + "/" }

// archiveKeyDate parses key as <root>tenant_id=<tenant>/date=<YYYY-MM-DD>/<name>.parquet
// and returns the date only when the key belongs to tenant exactly.
func archiveKeyDate(key, tenant string) (time.Time, bool) {
	if !canonicalUUID.MatchString(tenant) {
		return time.Time{}, false
	}
	if !strings.HasPrefix(key, archiveRoot) {
		return time.Time{}, false
	}
	parts := strings.Split(strings.TrimPrefix(key, archiveRoot), "/")
	if len(parts) != 3 || parts[0] != "tenant_id="+tenant {
		return time.Time{}, false
	}
	if !strings.HasPrefix(parts[1], "date=") || parts[2] == "" || !strings.HasSuffix(parts[2], ".parquet") {
		return time.Time{}, false
	}
	d, err := time.Parse("2006-01-02", strings.TrimPrefix(parts[1], "date="))
	if err != nil || d.Format("2006-01-02") != strings.TrimPrefix(parts[1], "date=") {
		return time.Time{}, false
	}
	return d, true
}

// retentionCutoff is the oldest date folder kept: today (UTC) minus days.
// Folders with an earlier date are deleted.
func retentionCutoff(now time.Time, days int) time.Time {
	y, m, d := now.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -days)
}

// errNotOwned guards deletes: it is returned, and nothing is deleted, if a
// key is not a recognised archive object of the tenant being purged.
var errNotOwned = errors.New("tenant isolation: key does not belong to the tenant being purged")

func deleteOwned(ctx context.Context, store archiveBrowser, key, tenant string) error {
	if _, ok := archiveKeyDate(key, tenant); !ok {
		return errNotOwned
	}
	return store.Delete(ctx, key)
}

// purgeTenant applies one policy.
func purgeTenant(ctx context.Context, store archiveBrowser, p retentionPolicy, now time.Time, res *purgeResult) error {
	if !canonicalUUID.MatchString(p.TenantID) {
		return fmt.Errorf("policy has a non-canonical tenant id")
	}
	if p.RawArchiveDays < 1 || p.RawArchiveDays > maxRetentionDays {
		return fmt.Errorf("tenant %s: raw_archive_days %d out of range [1, %d]", p.TenantID, p.RawArchiveDays, maxRetentionDays)
	}
	prefix := tenantPrefix(p.TenantID)
	keys, err := store.ListKeys(ctx, prefix)
	if err != nil {
		return fmt.Errorf("tenant %s: list: %w", p.TenantID, err)
	}
	cutoff := retentionCutoff(now, p.RawArchiveDays)
	for _, key := range keys {
		d, ok := archiveKeyDate(key, p.TenantID)
		if !ok {
			res.Ignored++
			continue
		}
		if !d.Before(cutoff) {
			res.Kept++
			continue
		}
		if err := deleteOwned(ctx, store, key, p.TenantID); err != nil {
			res.Errors++
			log.Printf("archival-worker: retention: tenant %s: delete failed: %v", p.TenantID, err)
			continue
		}
		res.Deleted++
	}
	return nil
}

// runPurge applies every policy once. One tenant's failure does not stop
// the others.
func runPurge(ctx context.Context, src policySource, store archiveBrowser, now time.Time) (purgeResult, error) {
	var res purgeResult
	policies, err := src.Policies(ctx)
	if err != nil {
		return res, fmt.Errorf("read retention policies: %w", err)
	}
	for _, p := range policies {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		res.Tenants++
		if err := purgeTenant(ctx, store, p, now, &res); err != nil {
			res.Errors++
			log.Printf("archival-worker: retention: %v", err)
		}
	}
	return res, nil
}

// retentionLoop purges at start-up and then every interval until ctx ends.
func retentionLoop(ctx context.Context, src policySource, store archiveBrowser, interval time.Duration, now func() time.Time) {
	for {
		res, err := runPurge(ctx, src, store, now())
		if err != nil && ctx.Err() == nil {
			log.Printf("archival-worker: retention: %v (next attempt in %s)", err, interval)
		} else if err == nil {
			log.Printf("archival-worker: retention: tenants=%d deleted=%d kept=%d ignored=%d errors=%d",
				res.Tenants, res.Deleted, res.Kept, res.Ignored, res.Errors)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// ---- policy source: PostgreSQL ----

// retentionDB is the connection for list_retention_policies(), as the
// least-privileged role fddp_archive_retention (migration 0022).
type retentionDB struct {
	Host     string
	Port     string
	User     string
	Password string
	DBName   string
	Timeout  time.Duration
}

func (c retentionDB) dsn() string {
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(c.User, c.Password),
		Host:   net.JoinHostPort(c.Host, c.Port),
		Path:   "/" + c.DBName,
	}
	return u.String()
}

// pgPolicySource opens a short-lived connection per run: the purge runs
// once a day, so a pool would only hold idle connections.
type pgPolicySource struct{ db retentionDB }

func (s pgPolicySource) Policies(ctx context.Context) ([]retentionPolicy, error) {
	ctx, cancel := context.WithTimeout(ctx, s.db.Timeout)
	defer cancel()
	conn, err := pgx.Connect(ctx, s.db.dsn())
	if err != nil {
		// Never include the DSN: it holds the password.
		return nil, fmt.Errorf("connect to database (host=%s db=%s user=%s) failed", s.db.Host, s.db.DBName, s.db.User)
	}
	defer conn.Close(context.Background())
	rows, err := conn.Query(ctx, `SELECT tenant_id::text, raw_archive_days FROM list_retention_policies()`)
	if err != nil {
		return nil, fmt.Errorf("query list_retention_policies: %w", err)
	}
	defer rows.Close()
	var out []retentionPolicy
	for rows.Next() {
		var p retentionPolicy
		if err := rows.Scan(&p.TenantID, &p.RawArchiveDays); err != nil {
			return nil, fmt.Errorf("scan retention policy: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read retention policies: %w", err)
	}
	return out, nil
}
