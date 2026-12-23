package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/feature-drift-platform/packages/audit"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// dbOperationTimeout bounds every repository call (one transaction).
const dbOperationTimeout = 10 * time.Second

var errInvalidTenantID = errors.New("tenant id is not a well-formed UUID")

// pgxRepository is the PostgreSQL Repository. It must connect as
// fddp_baseline so migration 0013's tenant_isolation policies apply.
//
// A successful create also writes one audit_outbox row through
// packages/audit in the same transaction (ADR-0006): the audit record
// commits if and only if the baseline does, and a failed audit write
// rolls the insert back and surfaces as a 500.
type pgxRepository struct {
	pool  *pgxpool.Pool
	audit audit.Writer
}

func newPgxRepository(pool *pgxpool.Pool) *pgxRepository {
	return &pgxRepository{pool: pool, audit: audit.NewRecorder()}
}

// baselineAudit (AUD-02) is the only shape this service writes into audit
// payloads: the API response's fields except computed_stats, which is always
// NULL on creation (Task 14 never computes statistics) and, being free-form
// JSON, is not on packages/audit's allowlist. A field added to Baseline
// later never reaches an audit record unless it is added here and there.
// r8: stats_status, stats_error and stats_skipped are such fields and are
// deliberately left out: the stats worker sets them later, not this create.
type baselineAudit struct {
	ID               string  `json:"id"`
	ModelVersionID   string  `json:"model_version_id"`
	Type             string  `json:"type"`
	ReferencePointer *string `json:"reference_pointer,omitempty"`
	RollingDays      *int    `json:"rolling_days,omitempty"` // Task 39B
}

func newBaselineAudit(b *Baseline) baselineAudit {
	a := baselineAudit{ID: b.ID, ModelVersionID: b.ModelVersionID, Type: b.Type, ReferencePointer: b.ReferencePointer}
	if b.RollingWindowConfig != nil {
		a.RollingDays = &b.RollingWindowConfig.Days
	}
	return a
}

// errNoAuditPrincipal: a mutation reached the repository without an
// authenticated principal in its context — a programming error, since
// authmiddleware.Middleware sets one on every request.
var errNoAuditPrincipal = errors.New("baseline-service: no authenticated principal for the audit record")

// recordAudit writes the audit event inside tx. Actor and tenant come only
// from the authenticated principal in ctx; packages/audit also verifies
// the tenant equals this transaction's app.tenant_id.
func (r *pgxRepository) recordAudit(ctx context.Context, tx pgx.Tx, e audit.Event) error {
	p, ok := authmiddleware.FromContext(ctx)
	if !ok || p == nil {
		return errNoAuditPrincipal
	}
	if _, err := r.audit.Record(ctx, tx, audit.Principal{TenantID: p.TenantID, Subject: p.Subject, AuthMethod: p.AuthMethod}, e); err != nil {
		return fmt.Errorf("baseline-service: audit: %w", err)
	}
	return nil
}

// withTenantTx is Task 11's exact RLS pattern
// (apps/model-registry-service/repository_pgx.go): begin, SET LOCAL
// app.tenant_id inside the transaction (bound to this transaction on
// this pooled connection and discarded at COMMIT/ROLLBACK), run fn on
// the same tx, commit. PostgreSQL's SET does not accept bind parameters,
// so the value is interpolated — but only after isValidUUID has proven
// it contains nothing but hex digits and hyphens. All other values are
// bind parameters.
func withTenantTx(ctx context.Context, pool *pgxpool.Pool, tenantID string, readOnly bool, fn func(ctx context.Context, tx pgx.Tx) error) error {
	if !isValidUUID(tenantID) {
		return fmt.Errorf("baseline-service: invalid tenant id: %w", errInvalidTenantID)
	}
	ctx, cancel := context.WithTimeout(ctx, dbOperationTimeout)
	defer cancel()

	opts := pgx.TxOptions{}
	if readOnly {
		opts.AccessMode = pgx.ReadOnly
	}
	// Task 25 (ADR-0015): with the gateway's assertion for this login, the
	// database verifies it and binds the tenant first (authmiddleware.BeginTx).
	tx, err := authmiddleware.BeginTx(ctx, pool, tenantID, opts)
	if err != nil {
		return fmt.Errorf("baseline-service: begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL app.tenant_id = '%s'", tenantID)); err != nil {
		return fmt.Errorf("baseline-service: set app.tenant_id: %w", err)
	}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("baseline-service: commit transaction: %w", err)
	}
	return nil
}

// CreateStaticBaseline runs the parent check and the insert in ONE
// transaction under one tenant context:
//
//  1. The model version is read under RLS — another tenant's version is
//     invisible, exactly like a nonexistent one (→ ErrNotFound).
//  2. Its model_id must equal the {id} from the URL (→ ErrNotFound).
//  3. The row is inserted with tenant_id = the Principal's tenant (the
//     same value as app.tenant_id, so the RLS WITH CHECK clause is
//     satisfied), type 'static', computed_stats NULL. Because the parent
//     version was visible under the same tenant context, the
//     denormalized baselines.tenant_id matches its parent chain — the
//     consistency migration 0013 leaves to this service.
func (r *pgxRepository) CreateStaticBaseline(ctx context.Context, tenantID, modelID, versionID, referencePointer string) (*Baseline, error) {
	return r.createBaseline(ctx, tenantID, modelID, versionID, "static", &referencePointer, nil, "Static baseline created")
}

// CreateRollingBaseline (Task 39B) stores the window's length; the
// baseline-stats worker computes the first window right away and a new one
// after every nightly batch (migration 0040).
func (r *pgxRepository) CreateRollingBaseline(ctx context.Context, tenantID, modelID, versionID string, days int) (*Baseline, error) {
	return r.createBaseline(ctx, tenantID, modelID, versionID, "rolling", nil, &days, "Rolling baseline created")
}

func (r *pgxRepository) createBaseline(ctx context.Context, tenantID, modelID, versionID, typ string, pointer *string, days *int, summary string) (*Baseline, error) {
	var out *Baseline
	err := withTenantTx(ctx, r.pool, tenantID, false, func(ctx context.Context, tx pgx.Tx) error {
		var parentModelID string
		err := tx.QueryRow(ctx,
			`SELECT model_id::text FROM model_versions WHERE id = $1::uuid FOR KEY SHARE`, versionID,
		).Scan(&parentModelID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("baseline-service: read model version: %w", err)
		}
		// r7: UUIDs compare case-insensitively; PostgreSQL returns lower
		// case and the URL may carry upper case (isValidUUID allows both).
		if !strings.EqualFold(parentModelID, modelID) {
			return ErrNotFound
		}

		b, err := scanBaseline(tx.QueryRow(ctx,
			`INSERT INTO baselines (model_version_id, tenant_id, type, reference_pointer, rolling_days, computed_stats)
			 VALUES ($1::uuid, $2::uuid, $3, $4, $5, NULL)
			 RETURNING id::text, model_version_id::text, type, reference_pointer, computed_stats,
			           stats_status, stats_error, stats_skipped, rolling_days, window_from::text, window_to::text,
			           window_data_days, refreshed_at, refresh_error`,
			versionID, tenantID, typ, pointer, days))
		if err != nil {
			return fmt.Errorf("baseline-service: insert baseline: %w", err)
		}
		after, err := json.Marshal(newBaselineAudit(b))
		if err != nil {
			return fmt.Errorf("baseline-service: audit payload: %w", err)
		}
		if err := r.recordAudit(ctx, tx, audit.Event{Action: "baseline.created", ResourceType: "baseline", ResourceID: b.ID,
			Summary: summary, After: after}); err != nil {
			return err
		}
		out = b
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetBaseline enforces the full URL hierarchy in SQL: the baseline must
// belong to versionID and that version to modelID. Both tables are
// RLS-filtered, so a row of any other tenant can never match.
func (r *pgxRepository) GetBaseline(ctx context.Context, tenantID, modelID, versionID, baselineID string) (*Baseline, error) {
	var out *Baseline
	err := withTenantTx(ctx, r.pool, tenantID, true, func(ctx context.Context, tx pgx.Tx) error {
		b, err := scanBaseline(tx.QueryRow(ctx,
			`SELECT b.id::text, b.model_version_id::text, b.type, b.reference_pointer, b.computed_stats,
			        b.stats_status, b.stats_error, b.stats_skipped, b.rolling_days, b.window_from::text, b.window_to::text,
			        b.window_data_days, b.refreshed_at, b.refresh_error
			 FROM baselines b
			 JOIN model_versions mv ON mv.id = b.model_version_id
			 WHERE b.id = $1::uuid AND b.model_version_id = $2::uuid AND mv.model_id = $3::uuid`,
			baselineID, versionID, modelID))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("baseline-service: read baseline: %w", err)
		}
		out = b
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListBaselines (Task 32) reads, in one read-only tenant transaction, that
// the version is visible and belongs to modelID, then one page of its
// baselines newest first (keyset on created_at, id).
func (r *pgxRepository) ListBaselines(ctx context.Context, tenantID, modelID, versionID string, limit int, after *baselineCursor) ([]BaselineSummary, *baselineCursor, error) {
	items := make([]BaselineSummary, 0, limit)
	err := withTenantTx(ctx, r.pool, tenantID, true, func(ctx context.Context, tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM model_versions WHERE id = $1::uuid AND model_id = $2::uuid)`,
			versionID, modelID).Scan(&exists); err != nil {
			return fmt.Errorf("baseline-service: read model version: %w", err)
		}
		if !exists {
			return ErrNotFound
		}
		const cols = `id::text, model_version_id::text, type, stats_status, stats_error, created_at, rolling_days`
		var rows pgx.Rows
		var err error
		if after == nil {
			rows, err = tx.Query(ctx, `SELECT `+cols+` FROM baselines WHERE model_version_id = $1::uuid
				ORDER BY created_at DESC, id DESC LIMIT $2`, versionID, limit+1)
		} else {
			rows, err = tx.Query(ctx, `SELECT `+cols+` FROM baselines WHERE model_version_id = $1::uuid
				AND (created_at, id) < ($2::timestamptz, $3::uuid)
				ORDER BY created_at DESC, id DESC LIMIT $4`, versionID, after.CreatedAt, after.ID, limit+1)
		}
		if err != nil {
			return fmt.Errorf("baseline-service: list baselines: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var s BaselineSummary
			var days *int
			if err := rows.Scan(&s.ID, &s.ModelVersionID, &s.Type, &s.StatsStatus, &s.StatsError, &s.CreatedAt, &days); err != nil {
				return fmt.Errorf("baseline-service: scan baseline: %w", err)
			}
			if days != nil {
				s.RollingWindowConfig = &RollingWindowConfig{Days: *days}
			}
			s.CreatedAt = s.CreatedAt.UTC()
			items = append(items, s)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, nil, err
	}
	var next *baselineCursor
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		next = &baselineCursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	return items, next, nil
}

func scanBaseline(row pgx.Row) (*Baseline, error) {
	var b Baseline
	var pointer *string
	var stats, skipped []byte
	var days, dataDays *int
	var from, to *string
	if err := row.Scan(&b.ID, &b.ModelVersionID, &b.Type, &pointer, &stats, &b.StatsStatus, &b.StatsError, &skipped,
		&days, &from, &to, &dataDays, &b.RefreshedAt, &b.RefreshError); err != nil {
		return nil, err
	}
	if days != nil {
		b.RollingWindowConfig = &RollingWindowConfig{Days: *days}
	}
	if from != nil && to != nil && dataDays != nil {
		b.Window = &BaselineWindow{From: *from, To: *to, DaysWithData: *dataDays}
	}
	if b.RefreshedAt != nil {
		u := b.RefreshedAt.UTC()
		b.RefreshedAt = &u
	}
	if len(skipped) > 0 && string(skipped) != "null" {
		b.StatsSkipped = json.RawMessage(skipped)
	}
	b.ReferencePointer = pointer
	// SQL NULL (and a JSON null literal) → omitted from the response.
	if len(stats) > 0 && string(stats) != "null" {
		b.ComputedStats = json.RawMessage(stats)
	}
	return &b, nil
}
