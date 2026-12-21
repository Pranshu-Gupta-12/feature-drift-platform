package authmiddleware

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DefaultTenantStatusCacheTTL bounds how long a tenant's status is cached
// in process: a tenant suspended in PostgreSQL is refused by every
// instance within this time.
const DefaultTenantStatusCacheTTL = 30 * time.Second

// maxTenantStatusCacheEntries bounds the in-process cache; when it is full
// the cache is cleared (simple and safe: entries are only an optimisation).
const maxTenantStatusCacheEntries = 10000

var tenantUUIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// tenantStatusChecker reports whether a tenant may use the platform.
type tenantStatusChecker interface {
	IsActive(ctx context.Context, tenantID string) (bool, error)
}

// pgxTenantStatus reads tenants.status (Task 6, migration 0014) as the
// application role. RLS on tenants shows a session only its own tenant
// row, so the read sets app.tenant_id transaction-locally first.
type pgxTenantStatus struct {
	pool *pgxpool.Pool
}

func (c *pgxTenantStatus) IsActive(ctx context.Context, tenantID string) (bool, error) {
	// BeginTx: with the gateway's assertion for this login, the database
	// binds the verified tenant first (Task 25, ADR-0015).
	tx, err := BeginTx(ctx, c.pool, tenantID, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantID); err != nil {
		return false, err
	}
	var status string
	err = tx.QueryRow(ctx, `SELECT status FROM tenants WHERE id = $1::uuid`, tenantID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // unknown tenant: never active
	}
	if err != nil {
		return false, err
	}
	return status == "active", tx.Commit(ctx)
}

type tenantStatusEntry struct {
	active  bool
	expires time.Time
}

// activeTenantAuthenticator wraps another Authenticator and refuses a
// principal whose tenant is missing or not 'active' (EDD §27 tenant
// lifecycle; Task 6 added the status column, r7 enforces it). It fails
// closed: a malformed tenant id or a status lookup error is an
// authentication failure, never a pass.
type activeTenantAuthenticator struct {
	inner   Authenticator
	checker tenantStatusChecker
	ttl     time.Duration
	now     func() time.Time

	mu    sync.Mutex
	cache map[string]tenantStatusEntry
}

// RequireActiveTenant returns an Authenticator that first runs inner and
// then accepts the principal only if its tenant exists and has status
// 'active' in PostgreSQL (read through pool as the application role).
// Results are cached in process for DefaultTenantStatusCacheTTL.
func RequireActiveTenant(inner Authenticator, pool *pgxpool.Pool) Authenticator {
	return newActiveTenantAuthenticator(inner, &pgxTenantStatus{pool: pool}, DefaultTenantStatusCacheTTL)
}

func newActiveTenantAuthenticator(inner Authenticator, checker tenantStatusChecker, ttl time.Duration) *activeTenantAuthenticator {
	if ttl <= 0 {
		ttl = DefaultTenantStatusCacheTTL
	}
	return &activeTenantAuthenticator{
		inner: inner, checker: checker, ttl: ttl, now: time.Now,
		cache: map[string]tenantStatusEntry{},
	}
}

func (a *activeTenantAuthenticator) Authenticate(r *http.Request) (*Principal, error) {
	p, err := a.inner.Authenticate(r)
	if err != nil {
		return nil, err
	}
	if p == nil || !tenantUUIDPattern.MatchString(p.TenantID) {
		return nil, ErrAuthenticationFailed
	}
	active, err := a.isActive(r.Context(), p.TenantID)
	if err != nil || !active {
		return nil, ErrAuthenticationFailed
	}
	return p, nil
}

func (a *activeTenantAuthenticator) isActive(ctx context.Context, tenantID string) (bool, error) {
	now := a.now()
	a.mu.Lock()
	e, ok := a.cache[tenantID]
	a.mu.Unlock()
	if ok && now.Before(e.expires) {
		return e.active, nil
	}
	active, err := a.checker.IsActive(ctx, tenantID)
	if err != nil {
		return false, err // errors are not cached
	}
	a.mu.Lock()
	if len(a.cache) >= maxTenantStatusCacheEntries {
		a.cache = map[string]tenantStatusEntry{}
	}
	a.cache[tenantID] = tenantStatusEntry{active: active, expires: now.Add(a.ttl)}
	a.mu.Unlock()
	return active, nil
}
