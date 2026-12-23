package main

// Task 28 (ADR-0018): reprocess jobs on PostgreSQL (migration 0029). Every
// statement runs in withTenantTx (tenant assertion + app.tenant_id), and
// create and cancel write their audit event in the same transaction.

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/feature-drift-platform/packages/audit"
)

const reprocessJobColumns = `id::text, model_version_id::text, baseline_id::text, from_day::text, to_day::text,
	COALESCE(detector_version, ''), status, cancel_requested, days_total, days_done, created_at, started_at,
	finished_at, expires_at, COALESCE(error_code, ''), COALESCE(error_day::text, '')`

func scanReprocessJob(row pgx.Row) (*ReprocessJob, error) {
	var j ReprocessJob
	var errCode, errDay string
	if err := row.Scan(&j.ID, &j.ModelVersionID, &j.BaselineID, &j.From, &j.To, &j.DetectorVersion, &j.Status,
		&j.CancelRequested, &j.DaysTotal, &j.DaysDone, &j.CreatedAt, &j.StartedAt, &j.FinishedAt, &j.ExpiresAt,
		&errCode, &errDay); err != nil {
		return nil, err
	}
	j.CreatedAt = j.CreatedAt.UTC()
	for _, p := range []**time.Time{&j.StartedAt, &j.FinishedAt, &j.ExpiresAt} {
		if *p != nil {
			u := (*p).UTC()
			*p = &u
		}
	}
	if errCode != "" {
		j.Error = &jobError{Code: errCode, Day: errDay}
	}
	return &j, nil
}

// reprocessJobAudit is the audit DTO of reprocess_job.created (AUD-02).
type reprocessJobAudit struct {
	ID              string  `json:"id"`
	ModelVersionID  string  `json:"model_version_id"`
	BaselineID      string  `json:"baseline_id"`
	From            string  `json:"from"`
	To              string  `json:"to"`
	DetectorVersion *string `json:"detector_version"`
	Status          string  `json:"status"`
}

type reprocessJobStatusAudit struct {
	Status string `json:"status"`
}

func (r *pgxRepository) CreateReprocessJob(ctx context.Context, tenantID, modelID, versionID string, in reprocessInput) (*ReprocessJob, error) {
	var job *ReprocessJob
	err := withTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		// Serializes this tenant's creations, so the waiting cap holds.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('fddp_reprocess_waiting:' || $1))`, tenantID); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM model_versions WHERE id = $1::uuid AND model_id = $2::uuid)`,
			versionID, modelID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
		var statsStatus, baselineType string
		err := tx.QueryRow(ctx, `SELECT stats_status, type FROM baselines WHERE id = $1::uuid AND model_version_id = $2::uuid`,
			in.BaselineID, versionID).Scan(&statsStatus, &baselineType)
		if errors.Is(err, pgx.ErrNoRows) {
			return errBaselineNotFound
		}
		if err != nil {
			return err
		}
		// Task 39B: a rolling baseline changes every night, so a job's days
		// would not share one reference.
		if baselineType != "static" {
			return errBaselineRolling
		}
		if statsStatus != "ready" {
			return errBaselineNotReady
		}
		// The tenant's raw-archive retention (0022 format): days older than
		// it are gone from the archive.
		var tooOld bool
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE($1::date < (now() AT TIME ZONE 'UTC')::date - (retention_policy ->> 'raw_archive_days')::integer, false)
			  FROM tenants
			 WHERE id = $2::uuid AND jsonb_typeof(retention_policy -> 'raw_archive_days') = 'number'`,
			in.From, tenantID).Scan(&tooOld); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if tooOld {
			return errArchiveDeleted
		}
		var waiting int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM reprocess_jobs WHERE status = 'pending'`).Scan(&waiting); err != nil {
			return err
		}
		if waiting >= in.MaxWaiting {
			return errTooManyWaiting
		}
		var detector *string
		if in.DetectorVersion != "" {
			d := in.DetectorVersion
			detector = &d
		}
		j, err := scanReprocessJob(tx.QueryRow(ctx, `
			INSERT INTO reprocess_jobs (tenant_id, model_id, model_version_id, baseline_id, from_day, to_day,
			                            detector_version, days_total)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::date, $6::date, $7, $8)
			RETURNING `+reprocessJobColumns,
			tenantID, modelID, versionID, in.BaselineID, in.From, in.To, detector, in.Days))
		if err != nil {
			return err
		}
		after, err := marshalAudit(reprocessJobAudit{ID: j.ID, ModelVersionID: j.ModelVersionID, BaselineID: j.BaselineID,
			From: j.From, To: j.To, DetectorVersion: detector, Status: j.Status})
		if err != nil {
			return err
		}
		if err := r.recordAudit(ctx, tx, audit.Event{Action: "reprocess_job.created", ResourceType: "reprocess_job",
			ResourceID: j.ID, Summary: "Reprocess job created", After: after}); err != nil {
			return err
		}
		job = j
		return nil
	})
	if err != nil {
		return nil, err
	}
	return job, nil
}

func (r *pgxRepository) ListReprocessJobs(ctx context.Context, tenantID, modelID, versionID string, limit int, after *jobCursor) ([]ReprocessJob, *jobCursor, error) {
	jobs := make([]ReprocessJob, 0, limit)
	var next *jobCursor
	err := withTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM model_versions WHERE id = $1::uuid AND model_id = $2::uuid)`,
			versionID, modelID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
		var rows pgx.Rows
		var err error
		if after == nil {
			rows, err = tx.Query(ctx, `SELECT `+reprocessJobColumns+` FROM reprocess_jobs
				WHERE model_version_id = $1::uuid ORDER BY created_at DESC, id DESC LIMIT $2`, versionID, limit+1)
		} else {
			rows, err = tx.Query(ctx, `SELECT `+reprocessJobColumns+` FROM reprocess_jobs
				WHERE model_version_id = $1::uuid AND (created_at, id) < ($2::timestamptz, $3::uuid)
				ORDER BY created_at DESC, id DESC LIMIT $4`, versionID, after.CreatedAt, after.ID, limit+1)
		}
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			j, err := scanReprocessJob(rows)
			if err != nil {
				return err
			}
			jobs = append(jobs, *j)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, nil, err
	}
	if len(jobs) > limit {
		jobs = jobs[:limit]
		last := jobs[limit-1]
		next = &jobCursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	return jobs, next, nil
}

func (r *pgxRepository) GetReprocessJob(ctx context.Context, tenantID, jobID string) (*ReprocessJob, error) {
	var job *ReprocessJob
	err := withTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		j, err := scanReprocessJob(tx.QueryRow(ctx, `SELECT `+reprocessJobColumns+` FROM reprocess_jobs WHERE id = $1::uuid`, jobID))
		job = j
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return job, nil
}

// CancelReprocessJob cancels a pending job at once; for a running job it
// sets cancel_requested, and the worker stops after the current day.
func (r *pgxRepository) CancelReprocessJob(ctx context.Context, tenantID, jobID string) (*ReprocessJob, error) {
	var job *ReprocessJob
	err := withTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		var status string
		var requested bool
		if err := tx.QueryRow(ctx, `SELECT status, cancel_requested FROM reprocess_jobs WHERE id = $1::uuid FOR UPDATE`,
			jobID).Scan(&status, &requested); err != nil {
			return err
		}
		var after, summary string
		var stmt string
		switch {
		case status == jobPending:
			stmt = `UPDATE reprocess_jobs SET status = 'cancelled', cancel_requested = true, finished_at = now(), expires_at = now()
				WHERE id = $1::uuid RETURNING ` + reprocessJobColumns
			after, summary = jobCancelled, "Reprocess job cancelled"
		case status == jobRunning && !requested:
			stmt = `UPDATE reprocess_jobs SET cancel_requested = true WHERE id = $1::uuid RETURNING ` + reprocessJobColumns
			after, summary = "cancelling", "Reprocess job cancellation requested"
		case status == jobRunning:
			j, err := scanReprocessJob(tx.QueryRow(ctx, `SELECT `+reprocessJobColumns+` FROM reprocess_jobs WHERE id = $1::uuid`, jobID))
			job = j
			return err // already requested: nothing changes, nothing to audit
		default:
			return errJobFinished
		}
		j, err := scanReprocessJob(tx.QueryRow(ctx, stmt, jobID))
		if err != nil {
			return err
		}
		before, err := marshalAudit(reprocessJobStatusAudit{Status: status})
		if err != nil {
			return err
		}
		afterJSON, err := marshalAudit(reprocessJobStatusAudit{Status: after})
		if err != nil {
			return err
		}
		if err := r.recordAudit(ctx, tx, audit.Event{Action: "reprocess_job.cancelled", ResourceType: "reprocess_job",
			ResourceID: j.ID, Summary: summary, Before: before, After: afterJSON}); err != nil {
			return err
		}
		job = j
		return nil
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return job, nil
}
