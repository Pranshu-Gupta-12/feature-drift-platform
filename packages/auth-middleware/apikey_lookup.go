package authmiddleware

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// apiKeyRecord is the minimum data needed to authenticate a request —
// exactly what packages/db-schema/migrations/0015's SECURITY DEFINER
// function returns, nothing more.
type apiKeyRecord struct {
	ID        string
	TenantID  string
	Scopes    []string
	HashedKey string
	RevokedAt *time.Time
}

// apiKeyLookup abstracts "find an api_keys row by hash" so
// APIKeyAuthenticator's logic can be unit-tested against a fake
// implementation without a real PostgreSQL connection, while the real
// implementation (pgxAPIKeyLookup) stays a thin, swappable adapter.
type apiKeyLookup interface {
	// LookupByHash returns the record for hashedKey, or (nil, nil) if
	// no key with that hash exists — "not found" is not an error.
	LookupByHash(ctx context.Context, hashedKey string) (*apiKeyRecord, error)
}

// pgxAPIKeyLookup is the real apiKeyLookup implementation. It calls
// PostgreSQL's lookup_api_key_by_hash(text) function
// (packages/db-schema/migrations/0015_add_api_key_lookup_function.sql)
// — it never queries api_keys directly, because a direct query would
// be blocked by Row-Level Security before tenant_id is known (see that
// migration's header comment for the full explanation of why).
type pgxAPIKeyLookup struct {
	pool *pgxpool.Pool
}

func newPgxAPIKeyLookup(pool *pgxpool.Pool) *pgxAPIKeyLookup {
	return &pgxAPIKeyLookup{pool: pool}
}

func (l *pgxAPIKeyLookup) LookupByHash(ctx context.Context, hashedKey string) (*apiKeyRecord, error) {
	row := l.pool.QueryRow(ctx,
		"SELECT id::text, tenant_id::text, scopes, hashed_key, revoked_at "+
			"FROM lookup_api_key_by_hash($1)",
		hashedKey,
	)

	var rec apiKeyRecord
	if err := row.Scan(&rec.ID, &rec.TenantID, &rec.Scopes, &rec.HashedKey, &rec.RevokedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil // not found — not an error
		}
		return nil, err
	}
	return &rec, nil
}
