package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/feature-drift-platform/packages/audit"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// uuidPattern matches the canonical 8-4-4-4-12 hex-digit UUID text
// form. It is deliberately restrictive (hex digits and hyphens only,
// exact grouping) — its sole purpose is to gate what may be
// interpolated into a SET LOCAL statement below, since PostgreSQL's
// SET family of commands does not accept bind parameters ($1-style
// placeholders only work for DML/queries, not SET). A tenantID that
// does not match this pattern is refused before it ever reaches SQL
// text, which is what makes the interpolation in setLocalTenantID
// safe: the only characters that can appear in the interpolated
// string are [0-9a-fA-F-], so no quote, semicolon, or SQL keyword can
// ever be smuggled through.
var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func isValidUUID(s string) bool {
	return uuidPattern.MatchString(s)
}

// pgxRepository is the real Repository (repository.go) implementation,
// backed by a PostgreSQL connection pool. Per this service's Task 11
// mandate, it connects as the fddp_registry role (never the migration-owning
// role) so that packages/db-schema/migrations/0013_enable_rls.sql's
// tenant_isolation policies actually apply to every query it issues —
// see packages/db-schema/migrations/0013_enable_rls.sql's assumption
// #3 for why RLS is a no-op for a table-owning connection.
//
// Every successful mutation also writes one audit_outbox row through
// packages/audit, inside the same transaction (ADR-0006): the audit record
// commits if and only if the mutation does, and a failed audit write
// rolls the mutation back and surfaces as a 500.
type pgxRepository struct {
	pool  *pgxpool.Pool
	audit audit.Writer
}

func newPgxRepository(pool *pgxpool.Pool) *pgxRepository {
	return &pgxRepository{pool: pool, audit: audit.NewRecorder()}
}

// errNoAuditPrincipal: a mutation reached the repository without an
// authenticated principal in its context. Every HTTP path sets one
// (authmiddleware.Middleware), so this is a programming error.
var errNoAuditPrincipal = errors.New("model-registry-service: no authenticated principal for the audit record")

// recordAudit writes the audit event for a mutation inside tx. The actor
// and tenant come only from the authenticated principal that
// authmiddleware stored in ctx; packages/audit additionally verifies that
// its tenant equals this transaction's app.tenant_id.
func (r *pgxRepository) recordAudit(ctx context.Context, tx pgx.Tx, e audit.Event) error {
	p, ok := authmiddleware.FromContext(ctx)
	if !ok || p == nil {
		return errNoAuditPrincipal
	}
	if _, err := r.audit.Record(ctx, tx, audit.Principal{TenantID: p.TenantID, Subject: p.Subject, AuthMethod: p.AuthMethod}, e); err != nil {
		return fmt.Errorf("model-registry-service: audit: %w", err)
	}
	return nil
}

// Audit DTOs (AUD-02): the only shapes this service writes into audit
// payloads. Each mirrors the API response field for field, so a field added
// to Model or ModelVersion later never reaches an audit record unless it is
// added here and to packages/audit's allowlist.
type modelAudit struct {
	ID          string `json:"id"`
	TenantID    string `json:"tenant_id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	OwnerTeam   string `json:"owner_team,omitempty"`
}

func newModelAudit(m Model) modelAudit {
	return modelAudit{ID: m.ID, TenantID: m.TenantID, Name: m.Name, Description: m.Description, OwnerTeam: m.OwnerTeam}
}

type modelVersionAudit struct {
	ID               string          `json:"id"`
	ModelID          string          `json:"model_id"`
	VersionLabel     string          `json:"version_label"`
	FeatureSchema    json.RawMessage `json:"feature_schema"`
	PredictionSchema json.RawMessage `json:"prediction_schema,omitempty"`
	Status           string          `json:"status"`
	PerformanceSpec  json.RawMessage `json:"performance_spec,omitempty"`
}

func newModelVersionAudit(v ModelVersion) modelVersionAudit {
	return modelVersionAudit{ID: v.ID, ModelID: v.ModelID, VersionLabel: v.VersionLabel,
		FeatureSchema: v.FeatureSchema, PredictionSchema: v.PredictionSchema, Status: v.Status, PerformanceSpec: v.PerformanceSpec}
}

// modelVersionSpecAudit is the before/after of a performance_spec change
// (Task 27); a null spec means none.
type modelVersionSpecAudit struct {
	PerformanceSpec json.RawMessage `json:"performance_spec"`
}

func specOrNull(raw []byte) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage("null")
	}
	return raw
}

// modelVersionStatusAudit is the before/after of a status change.
type modelVersionStatusAudit struct {
	Status string `json:"status"`
}

// marshalAudit encodes an audit DTO.
func marshalAudit(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("model-registry-service: audit payload: %w", err)
	}
	return b, nil
}

// withTenantTx opens a transaction, sets app.tenant_id LOCAL to that
// transaction via SET LOCAL (so the setting is automatically discarded
// at COMMIT or ROLLBACK and can never leak into a later transaction
// on a pooled connection — the literal Task 11 requirement, and the
// reason a plain SET or SET SESSION is never used anywhere in this
// file), runs fn against the transaction, and commits on success. Any
// error from fn (or from setting app.tenant_id itself) rolls the
// transaction back and is returned unchanged, so callers' typed
// sentinel errors (ErrNotFound, ErrConflict, ErrParentNotFound)
// survive this wrapper.
func withTenantTx(ctx context.Context, pool *pgxpool.Pool, tenantID string, fn func(ctx context.Context, tx pgx.Tx) error) error {
	if !isValidUUID(tenantID) {
		// Every real caller populates tenantID from
		// authmiddleware.Principal.TenantID, which OIDCAuthenticator
		// already guarantees is a non-empty claim value — but it does
		// NOT guarantee UUID shape (that claim's format is an
		// IdP-side contract this package cannot see). This check is
		// the last line of defense against ever building a SET LOCAL
		// statement from anything that is not already known to be a
		// safe, quote-free UUID string.
		return fmt.Errorf("model-registry-service: invalid tenant id: %w", errInvalidTenantID)
	}

	// Task 25 (ADR-0015): with the gateway's assertion for this login, the
	// database verifies it and binds the tenant first (authmiddleware.BeginTx).
	tx, err := authmiddleware.BeginTx(ctx, pool, tenantID, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("model-registry-service: begin transaction: %w", err)
	}
	// Rollback is a no-op if Commit already succeeded (pgx documents
	// this explicitly); this defer is the safety net for every early
	// return below, including fn's own errors.
	defer func() { _ = tx.Rollback(ctx) }()

	// SET LOCAL app.tenant_id = '<uuid>' — scoped to this transaction
	// only. isValidUUID above is what makes this string interpolation
	// safe; see uuidPattern's doc comment.
	setLocalStmt := fmt.Sprintf("SET LOCAL app.tenant_id = '%s'", tenantID)
	if _, err := tx.Exec(ctx, setLocalStmt); err != nil {
		return fmt.Errorf("model-registry-service: set app.tenant_id: %w", err)
	}

	if err := fn(ctx, tx); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("model-registry-service: commit transaction: %w", err)
	}
	return nil
}

var errInvalidTenantID = errors.New("tenant id is not a well-formed UUID")

// isUniqueViolation reports whether err is a PostgreSQL unique
// constraint violation (SQLSTATE 23505) — covers both
// models(tenant_id, name) and model_versions(model_id, version_label).
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func (r *pgxRepository) CreateModel(ctx context.Context, tenantID, name, description, ownerTeam string) (*Model, error) {
	var m Model
	err := withTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		row := tx.QueryRow(ctx,
			`INSERT INTO models (tenant_id, name, description, owner_team)
			 VALUES ($1::uuid, $2, NULLIF($3, ''), NULLIF($4, ''))
			 RETURNING id::text, tenant_id::text, name, COALESCE(description, ''), COALESCE(owner_team, '')`,
			tenantID, name, description, ownerTeam,
		)
		if err := row.Scan(&m.ID, &m.TenantID, &m.Name, &m.Description, &m.OwnerTeam); err != nil {
			return err
		}
		after, err := marshalAudit(newModelAudit(m))
		if err != nil {
			return err
		}
		return r.recordAudit(ctx, tx, audit.Event{Action: "model.created", ResourceType: "model", ResourceID: m.ID,
			Summary: "Model created", After: after})
	})
	if err != nil {
		if isUniqueViolation(err) {
			return nil, ErrConflict
		}
		return nil, err
	}
	return &m, nil
}

func (r *pgxRepository) ListModels(ctx context.Context, tenantID string) ([]Model, error) {
	models := make([]Model, 0)
	err := withTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			`SELECT id::text, tenant_id::text, name, COALESCE(description, ''), COALESCE(owner_team, '')
			 FROM models
			 ORDER BY name`,
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m Model
			if err := rows.Scan(&m.ID, &m.TenantID, &m.Name, &m.Description, &m.OwnerTeam); err != nil {
				return err
			}
			models = append(models, m)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return models, nil
}

func (r *pgxRepository) GetModel(ctx context.Context, tenantID, id string) (*Model, error) {
	var m Model
	err := withTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		row := tx.QueryRow(ctx,
			`SELECT id::text, tenant_id::text, name, COALESCE(description, ''), COALESCE(owner_team, '')
			 FROM models
			 WHERE id = $1::uuid`,
			id,
		)
		return row.Scan(&m.ID, &m.TenantID, &m.Name, &m.Description, &m.OwnerTeam)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &m, nil
}

func (r *pgxRepository) CreateModelVersion(ctx context.Context, tenantID, modelID, versionLabel string, featureSchema, predictionSchema, performanceSpec json.RawMessage) (*ModelVersion, error) {
	var v ModelVersion
	err := withTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		// The parent model must exist AND be visible under this
		// tenant's RLS-scoped connection before we attempt the
		// insert — without this check, a model_versions FK violation
		// on a cross-tenant model_id would surface as a generic
		// database error rather than the clean 404 the handler needs
		// to return (models(id) is not itself RLS-invisible to the FK
		// checker, since FK checks run with the referencing table's
		// privileges, not the inserting session's RLS — this check
		// closes that gap explicitly rather than relying on FK
		// failure semantics).
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM models WHERE id = $1::uuid)`, modelID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrParentNotFound
		}

		if featureSchema == nil {
			featureSchema = json.RawMessage(`{}`)
		}

		row := tx.QueryRow(ctx,
			`INSERT INTO model_versions (model_id, tenant_id, version_label, feature_schema, prediction_schema, status, performance_spec)
			 VALUES ($1::uuid, $2::uuid, $3, $4::jsonb, $5, $6, $7)
			 RETURNING id::text, model_id::text, version_label, feature_schema, prediction_schema, status, performance_spec`,
			modelID, tenantID, versionLabel, []byte(featureSchema), nullableJSONB(predictionSchema), StatusActive, nullableJSONB(performanceSpec),
		)
		var predictionSchemaOut, specOut []byte
		if err := row.Scan(&v.ID, &v.ModelID, &v.VersionLabel, &v.FeatureSchema, &predictionSchemaOut, &v.Status, &specOut); err != nil {
			return err
		}
		if predictionSchemaOut != nil {
			v.PredictionSchema = predictionSchemaOut
		}
		if specOut != nil {
			v.PerformanceSpec = specOut
		}
		after, err := marshalAudit(newModelVersionAudit(v))
		if err != nil {
			return err
		}
		return r.recordAudit(ctx, tx, audit.Event{Action: "model_version.created", ResourceType: "model_version", ResourceID: v.ID,
			Summary: "Model version created", After: after})
	})
	if err != nil {
		if errors.Is(err, ErrParentNotFound) {
			return nil, ErrParentNotFound
		}
		if isUniqueViolation(err) {
			return nil, ErrConflict
		}
		return nil, err
	}
	return &v, nil
}

// ListModelVersions (Task 39E) lists a model's versions by label. The model
// itself is read first, under the same RLS, so a missing model and another
// tenant's are the same ErrParentNotFound and never an empty list.
func (r *pgxRepository) ListModelVersions(ctx context.Context, tenantID, modelID string) ([]ModelVersion, error) {
	versions := make([]ModelVersion, 0)
	err := withTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM models WHERE id = $1::uuid)`, modelID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrParentNotFound
		}
		rows, err := tx.Query(ctx,
			`SELECT id::text, model_id::text, version_label, feature_schema, prediction_schema, status, performance_spec
			 FROM model_versions
			 WHERE model_id = $1::uuid
			 ORDER BY version_label`,
			modelID,
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var v ModelVersion
			var predictionSchema, spec []byte
			if err := rows.Scan(&v.ID, &v.ModelID, &v.VersionLabel, &v.FeatureSchema, &predictionSchema, &v.Status, &spec); err != nil {
				return err
			}
			v.PredictionSchema, v.PerformanceSpec = predictionSchema, spec
			versions = append(versions, v)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return versions, nil
}

// nullableJSONB converts an empty/nil json.RawMessage into a real SQL
// NULL parameter (pgx encodes a Go nil []byte-backed value as NULL),
// rather than writing the JSON literal "null" into a NULLABLE jsonb
// column — prediction_schema has no NOT NULL constraint (see
// packages/db-schema/migrations/0005_create_model_versions.sql) and
// "absent" should mean SQL NULL, not the JSON scalar null.
func nullableJSONB(raw json.RawMessage) interface{} {
	if len(raw) == 0 {
		return nil
	}
	return []byte(raw)
}

func (r *pgxRepository) UpdateModelVersionStatus(ctx context.Context, tenantID, modelID, versionID, status string) (*ModelVersion, error) {
	var v ModelVersion
	err := withTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		// The previous status, for the audit record's "before". The row
		// lock keeps it accurate until the UPDATE below; a missing row is
		// the same ErrNotFound the UPDATE would have produced.
		var oldStatus string
		if err := tx.QueryRow(ctx,
			`SELECT status FROM model_versions WHERE id = $1::uuid AND model_id = $2::uuid FOR UPDATE`,
			versionID, modelID,
		).Scan(&oldStatus); err != nil {
			return err
		}
		row := tx.QueryRow(ctx,
			`UPDATE model_versions
			 SET status = $1
			 WHERE id = $2::uuid AND model_id = $3::uuid
			 RETURNING id::text, model_id::text, version_label, feature_schema, prediction_schema, status, performance_spec`,
			status, versionID, modelID,
		)
		var predictionSchemaOut, specOut []byte
		if err := row.Scan(&v.ID, &v.ModelID, &v.VersionLabel, &v.FeatureSchema, &predictionSchemaOut, &v.Status, &specOut); err != nil {
			return err
		}
		if predictionSchemaOut != nil {
			v.PredictionSchema = predictionSchemaOut
		}
		if specOut != nil {
			v.PerformanceSpec = specOut
		}
		before, err := marshalAudit(modelVersionStatusAudit{Status: oldStatus})
		if err != nil {
			return err
		}
		after, err := marshalAudit(modelVersionStatusAudit{Status: v.Status})
		if err != nil {
			return err
		}
		return r.recordAudit(ctx, tx, audit.Event{Action: "model_version.status_updated", ResourceType: "model_version", ResourceID: v.ID,
			Summary: "Model version status updated", Before: before, After: after})
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &v, nil
}

// SetModelVersionPerformanceSpec (Task 27, ADR-0017) validates spec against
// the row's prediction_schema under the row lock, stores it normalized (or
// removes it for the JSON literal null) and records
// model_version.performance_spec_updated, all in one transaction.
func (r *pgxRepository) SetModelVersionPerformanceSpec(ctx context.Context, tenantID, modelID, versionID string, spec json.RawMessage) (*ModelVersion, error) {
	var v ModelVersion
	err := withTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		var predictionSchema, oldSpec []byte
		if err := tx.QueryRow(ctx,
			`SELECT prediction_schema, performance_spec FROM model_versions WHERE id = $1::uuid AND model_id = $2::uuid FOR UPDATE`,
			versionID, modelID,
		).Scan(&predictionSchema, &oldSpec); err != nil {
			return err
		}
		var newSpec json.RawMessage
		if !isJSONNull(spec) {
			norm, errs := normalizePerformanceSpec(spec, predictionSchema, "performance_spec")
			if len(errs) > 0 {
				return &specInvalidError{errs: errs}
			}
			newSpec = norm
		}
		row := tx.QueryRow(ctx,
			`UPDATE model_versions
			 SET performance_spec = $1
			 WHERE id = $2::uuid AND model_id = $3::uuid
			 RETURNING id::text, model_id::text, version_label, feature_schema, prediction_schema, status, performance_spec`,
			nullableJSONB(newSpec), versionID, modelID,
		)
		var predictionSchemaOut, specOut []byte
		if err := row.Scan(&v.ID, &v.ModelID, &v.VersionLabel, &v.FeatureSchema, &predictionSchemaOut, &v.Status, &specOut); err != nil {
			return err
		}
		if predictionSchemaOut != nil {
			v.PredictionSchema = predictionSchemaOut
		}
		if specOut != nil {
			v.PerformanceSpec = specOut
		}
		before, err := marshalAudit(modelVersionSpecAudit{PerformanceSpec: specOrNull(oldSpec)})
		if err != nil {
			return err
		}
		after, err := marshalAudit(modelVersionSpecAudit{PerformanceSpec: specOrNull(specOut)})
		if err != nil {
			return err
		}
		return r.recordAudit(ctx, tx, audit.Event{Action: "model_version.performance_spec_updated", ResourceType: "model_version", ResourceID: v.ID,
			Summary: "Model version performance spec updated", Before: before, After: after})
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &v, nil
}
