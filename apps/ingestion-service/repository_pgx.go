package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// uuidPattern matches the canonical 8-4-4-4-12 hex UUID text form.
// Identical to apps/model-registry-service/repository_pgx.go: it gates
// what may be interpolated into SET LOCAL (PostgreSQL's SET does not
// accept bind parameters), so only [0-9a-fA-F-] can ever reach SQL text.
var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func isValidUUID(s string) bool {
	return uuidPattern.MatchString(s)
}

var errInvalidTenantID = errors.New("tenant id is not a well-formed UUID")

// pgxRepository is the PostgreSQL Repository. It must connect as the
// fddp_ingestion role so migration 0013's tenant_isolation policies apply.
type pgxRepository struct {
	pool *pgxpool.Pool
}

func newPgxRepository(pool *pgxpool.Pool) *pgxRepository {
	return &pgxRepository{pool: pool}
}

// withTenantTx is Task 11's exact RLS pattern
// (apps/model-registry-service/repository_pgx.go): open a transaction,
// SET LOCAL app.tenant_id inside it (so the setting is bound to this
// transaction on this pooled connection and discarded at COMMIT or
// ROLLBACK), run fn on the same tx, commit. The transaction is
// read-only; only registering a batch upload (Task 38) writes.
func withTenantTx(ctx context.Context, pool *pgxpool.Pool, tenantID string, fn func(ctx context.Context, tx pgx.Tx) error) error {
	return withTenantTxMode(ctx, pool, tenantID, pgx.ReadOnly, fn)
}

func withTenantTxMode(ctx context.Context, pool *pgxpool.Pool, tenantID string, mode pgx.TxAccessMode, fn func(ctx context.Context, tx pgx.Tx) error) error {
	if !isValidUUID(tenantID) {
		return fmt.Errorf("ingestion-service: invalid tenant id: %w", errInvalidTenantID)
	}

	// Task 25 (ADR-0015): with the gateway's assertion for this login, the
	// database verifies it and binds the tenant first (authmiddleware.BeginTx).
	tx, err := authmiddleware.BeginTx(ctx, pool, tenantID, pgx.TxOptions{AccessMode: mode})
	if err != nil {
		return fmt.Errorf("ingestion-service: begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	setLocalStmt := fmt.Sprintf("SET LOCAL app.tenant_id = '%s'", tenantID)
	if _, err := tx.Exec(ctx, setLocalStmt); err != nil {
		return fmt.Errorf("ingestion-service: set app.tenant_id: %w", err)
	}

	if err := fn(ctx, tx); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("ingestion-service: commit transaction: %w", err)
	}
	return nil
}

// GetModelVersionSchema looks the version up by id only — like Task 11's
// queries, tenant scoping is enforced by RLS, not a WHERE clause, so a
// row owned by another tenant is simply invisible (ErrNotFound).
func (r *pgxRepository) GetModelVersionSchema(ctx context.Context, tenantID, modelVersionID string) (*ModelVersionSchema, error) {
	if !isValidUUID(modelVersionID) {
		return nil, ErrNotFound
	}
	var out ModelVersionSchema
	err := withTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT id::text, model_id::text, feature_schema, prediction_schema, status
			 FROM model_versions
			 WHERE id = $1::uuid`, modelVersionID,
		).Scan(&out.ModelVersionID, &out.ModelID, &out.FeatureSchema, &out.PredictionSchema, &out.Status)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}
