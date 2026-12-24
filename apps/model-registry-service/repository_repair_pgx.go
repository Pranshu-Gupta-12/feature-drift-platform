package main

// Task 43 (ADR-0035): model repairs on PostgreSQL (migration 0042). Every
// statement runs in withTenantTx, and each change writes its audit event in
// the same transaction.

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/feature-drift-platform/packages/audit"
)

const repairColumns = `id::text, model_id::text, model_version_id::text, from_day::text, to_day::text, target, costs, status,
	COALESCE(error_code, ''), COALESCE(result ->> 'best', ''), COALESCE(decision, ''), COALESCE(chosen, ''),
	COALESCE(created_version_id::text, ''), created_at, started_at, finished_at, decided_at, file_expires_at`

func scanRepair(row pgx.Row, extra ...any) (*Repair, error) {
	var j Repair
	dst := []any{&j.ID, &j.ModelID, &j.ModelVersionID, &j.From, &j.To, &j.Target, &j.Costs, &j.Status, &j.ErrorCode, &j.Best,
		&j.Decision, &j.Chosen, &j.CreatedVersionID, &j.CreatedAt, &j.StartedAt, &j.FinishedAt, &j.DecidedAt, &j.FileExpiresAt}
	if err := row.Scan(append(dst, extra...)...); err != nil {
		return nil, err
	}
	j.CreatedAt = j.CreatedAt.UTC()
	for _, p := range []**time.Time{&j.StartedAt, &j.FinishedAt, &j.DecidedAt, &j.FileExpiresAt} {
		if *p != nil {
			u := (*p).UTC()
			*p = &u
		}
	}
	return &j, nil
}

type repairAudit struct {
	ID             string `json:"id"`
	ModelVersionID string `json:"model_version_id"`
	From           string `json:"from"`
	To             string `json:"to"`
	Target         string `json:"target"`
	Status         string `json:"status"`
}

type repairDecisionAudit struct {
	Decision         *string `json:"decision"`
	Chosen           *string `json:"chosen"`
	CreatedVersionID *string `json:"created_version_id"`
}

type trainingSettingAudit struct {
	Enabled bool `json:"enabled"`
}

func trainingEnabled(ctx context.Context, tx pgx.Tx) (bool, error) {
	var on bool
	err := tx.QueryRow(ctx, `SELECT COALESCE(bool_or(enabled), false) FROM training_settings`).Scan(&on)
	return on, err
}

func (r *pgxRepository) CreateRepair(ctx context.Context, tenantID, modelID, versionID string, in repairInput) (*Repair, error) {
	var job *Repair
	err := withTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		// Serializes this tenant's creations, so the waiting cap holds.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('fddp_repair_waiting:' || $1))`, tenantID); err != nil {
			return err
		}
		var spec []byte
		if err := tx.QueryRow(ctx, `SELECT performance_spec FROM model_versions WHERE id = $1::uuid AND model_id = $2::uuid`,
			versionID, modelID).Scan(&spec); err != nil {
			return err
		}
		on, err := trainingEnabled(ctx, tx)
		if err != nil {
			return err
		}
		if !on {
			return errTrainingOff
		}
		target, invalid, err := resolveRepair(spec, in)
		if err != nil {
			return err
		}
		if len(invalid) > 0 {
			return &specInvalidError{errs: invalid}
		}
		var waiting int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM repair_jobs WHERE status = 'pending'`).Scan(&waiting); err != nil {
			return err
		}
		if waiting >= in.MaxWaiting {
			return errTooManyRepairs
		}
		var costs json.RawMessage
		if in.Costs != nil {
			if costs, err = json.Marshal(in.Costs); err != nil {
				return err
			}
		}
		if job, err = scanRepair(tx.QueryRow(ctx, `
			INSERT INTO repair_jobs (tenant_id, model_id, model_version_id, from_day, to_day, target, costs)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::date, $5::date, $6, $7)
			RETURNING `+repairColumns, tenantID, modelID, versionID, in.From, in.To, target.Label, nullableJSONB(costs))); err != nil {
			return err
		}
		after, err := marshalAudit(repairAudit{ID: job.ID, ModelVersionID: job.ModelVersionID, From: job.From, To: job.To,
			Target: job.Target, Status: job.Status})
		if err != nil {
			return err
		}
		return r.recordAudit(ctx, tx, audit.Event{Action: "repair.created", ResourceType: "repair", ResourceID: job.ID,
			Summary: "Model repair requested", After: after})
	})
	return job, notFoundIfNoRows(err)
}

func notFoundIfNoRows(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func (r *pgxRepository) ListRepairs(ctx context.Context, tenantID, modelID, versionID string, limit int, after *jobCursor) ([]Repair, *jobCursor, error) {
	var out []Repair
	err := withTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		var one int
		if err := tx.QueryRow(ctx, `SELECT 1 FROM model_versions WHERE id = $1::uuid AND model_id = $2::uuid`,
			versionID, modelID).Scan(&one); err != nil {
			return err
		}
		sql, args := `SELECT `+repairColumns+` FROM repair_jobs WHERE model_version_id = $1::uuid`, []any{versionID, limit + 1}
		if after != nil {
			sql += ` AND (created_at, id) < ($3::timestamptz, $4::uuid)`
			args = append(args, after.CreatedAt, after.ID)
		}
		rows, err := tx.Query(ctx, sql+` ORDER BY created_at DESC, id DESC LIMIT $2`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			j, err := scanRepair(rows)
			if err != nil {
				return err
			}
			out = append(out, *j)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, nil, notFoundIfNoRows(err)
	}
	if len(out) > limit {
		last := out[limit-1]
		return out[:limit], &jobCursor{CreatedAt: last.CreatedAt, ID: last.ID}, nil
	}
	return out, nil, nil
}

func (r *pgxRepository) GetRepair(ctx context.Context, tenantID, id string) (*Repair, error) {
	var job *Repair
	err := withTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) (err error) {
		var result []byte
		if job, err = scanRepair(tx.QueryRow(ctx, `SELECT `+repairColumns+`, result FROM repair_jobs WHERE id = $1::uuid`, id), &result); err != nil {
			return err
		}
		job.Result = result
		return nil
	})
	return job, notFoundIfNoRows(err)
}

// decide locks an undecided, completed repair, runs create (which returns the
// version an approval adds) and stores the decision with its audit event.
func (r *pgxRepository) decide(ctx context.Context, tenantID, id, decision, chosen string,
	create func(ctx context.Context, tx pgx.Tx, job *Repair) (string, error)) (*Repair, error) {
	var job *Repair
	err := withTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		var result []byte
		old, err := scanRepair(tx.QueryRow(ctx, `SELECT `+repairColumns+`, result FROM repair_jobs WHERE id = $1::uuid FOR UPDATE`, id), &result)
		if err != nil {
			return err
		}
		if old.Status != jobCompleted {
			return errRepairNotFinished
		}
		if old.Decision != "" {
			return errRepairDecided
		}
		old.Result = result
		after := repairDecisionAudit{Decision: &decision}
		var versionID any
		if create != nil {
			created, err := create(ctx, tx, old)
			if err != nil {
				return err
			}
			versionID, after.Chosen, after.CreatedVersionID = created, &chosen, &created
		}
		var chosenArg any
		if chosen != "" {
			chosenArg = chosen
		}
		if job, err = scanRepair(tx.QueryRow(ctx, `
			UPDATE repair_jobs SET decision = $2, chosen = $3, created_version_id = $4::uuid, decided_at = now()
			 WHERE id = $1::uuid RETURNING `+repairColumns, id, decision, chosenArg, versionID)); err != nil {
			return err
		}
		job.Result = result
		before, err := marshalAudit(repairDecisionAudit{})
		if err != nil {
			return err
		}
		afterJSON, err := marshalAudit(after)
		if err != nil {
			return err
		}
		return r.recordAudit(ctx, tx, audit.Event{Action: "repair." + decision, ResourceType: "repair", ResourceID: job.ID,
			Summary: "Model repair " + decision, Before: before, After: afterJSON})
	})
	if isUniqueViolation(err) {
		return nil, ErrConflict
	}
	return job, notFoundIfNoRows(err)
}

func (r *pgxRepository) ApproveRepair(ctx context.Context, tenantID, id, candidate, versionLabel string) (*Repair, error) {
	return r.decide(ctx, tenantID, id, decisionApproved, candidate, func(ctx context.Context, tx pgx.Tx, job *Repair) (string, error) {
		var spec []byte
		if err := tx.QueryRow(ctx, `SELECT performance_spec FROM model_versions WHERE id = $1::uuid`, job.ModelVersionID).Scan(&spec); err != nil {
			return "", err
		}
		if len(spec) == 0 {
			return "", errNoPerformanceSpec // removed since the repair was requested
		}
		next, err := approvedSpec(job.Result, spec, job.Target, candidate)
		if err != nil {
			return "", err
		}
		var v ModelVersion
		var prediction, specOut []byte
		if err := tx.QueryRow(ctx, `
			INSERT INTO model_versions (model_id, tenant_id, version_label, feature_schema, prediction_schema, status, performance_spec)
			SELECT model_id, tenant_id, $2, feature_schema, prediction_schema, $3, $4::jsonb FROM model_versions WHERE id = $1::uuid
			RETURNING id::text, model_id::text, version_label, feature_schema, prediction_schema, status, performance_spec`,
			job.ModelVersionID, versionLabel, StatusActive, []byte(next)).Scan(&v.ID, &v.ModelID, &v.VersionLabel, &v.FeatureSchema,
			&prediction, &v.Status, &specOut); err != nil {
			return "", err
		}
		v.PredictionSchema, v.PerformanceSpec = prediction, specOut
		after, err := marshalAudit(newModelVersionAudit(v))
		if err != nil {
			return "", err
		}
		return v.ID, r.recordAudit(ctx, tx, audit.Event{Action: "model_version.created", ResourceType: "model_version", ResourceID: v.ID,
			Summary: "Model version created", After: after})
	})
}

func (r *pgxRepository) RejectRepair(ctx context.Context, tenantID, id string) (*Repair, error) {
	return r.decide(ctx, tenantID, id, decisionRejected, "", nil)
}

func (r *pgxRepository) RepairModelFile(ctx context.Context, tenantID, id string) ([]byte, error) {
	var content []byte
	err := withTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		var approved, expired bool
		if err := tx.QueryRow(ctx, `
			SELECT chosen IS NOT DISTINCT FROM 'new_model', COALESCE(file_expires_at <= now(), true)
			  FROM repair_jobs WHERE id = $1::uuid`, id).Scan(&approved, &expired); err != nil {
			return err
		}
		if !approved {
			return errRepairNoFile
		}
		if expired {
			return errRepairFileExpired
		}
		err := tx.QueryRow(ctx, `SELECT content FROM repair_model_files WHERE job_id = $1::uuid`, id).Scan(&content)
		if errors.Is(err, pgx.ErrNoRows) {
			return errRepairFileExpired
		}
		return err
	})
	return content, notFoundIfNoRows(err)
}

func (r *pgxRepository) GetTrainingSetting(ctx context.Context, tenantID string) (*TrainingSetting, error) {
	var s TrainingSetting
	err := withTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) (err error) {
		s.Enabled, err = trainingEnabled(ctx, tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// SetTrainingSetting writes an audit event only for a change.
func (r *pgxRepository) SetTrainingSetting(ctx context.Context, tenantID string, enabled bool) (*TrainingSetting, error) {
	err := withTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('fddp_training_setting:' || $1))`, tenantID); err != nil {
			return err
		}
		old, err := trainingEnabled(ctx, tx)
		if err != nil || old == enabled {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO training_settings (tenant_id, enabled) VALUES ($1::uuid, $2)
			ON CONFLICT (tenant_id) DO UPDATE SET enabled = EXCLUDED.enabled, updated_at = now()`, tenantID, enabled); err != nil {
			return err
		}
		before, err := marshalAudit(trainingSettingAudit{Enabled: old})
		if err != nil {
			return err
		}
		after, err := marshalAudit(trainingSettingAudit{Enabled: enabled})
		if err != nil {
			return err
		}
		return r.recordAudit(ctx, tx, audit.Event{Action: "training_setting.updated", ResourceType: "training_setting",
			ResourceID: tenantID, Summary: "Training on stored data changed", Before: before, After: after})
	})
	if err != nil {
		return nil, err
	}
	return &TrainingSetting{Enabled: enabled}, nil
}
