package main

// Task 38 (ADR-0028): batch upload, the API half. A customer asks for an
// upload link, PUTs a CSV or Parquet file to the platform's own object
// store, registers the pointer, and reads the job's result. The tenant is
// always the caller's (an API key's or, Task 39E, a signed-in person's); a pointer is accepted only inside that tenant's own
// upload area, so nothing outside it is ever read.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

const (
	formatCSV     = "csv"
	formatParquet = "parquet"

	badPointerMessage = "pointer must be one returned by POST /v1/predictions/batch-upload/files"
	jobNotFound       = "batch job not found"
)

var errTooManyOpenJobs = errors.New("too many unfinished batch uploads")

// batchJobRow is a batch_upload_jobs row as the API shows it.
type batchJobRow struct {
	ID             string
	ModelID        string
	ModelVersionID string
	Status         string
	RowsAccepted   int64
	RowsRejected   int64
	Errors         json.RawMessage
	ErrorCode      *string
	CreatedAt      time.Time
	StartedAt      *time.Time
	FinishedAt     *time.Time
}

type newBatchJob struct {
	ModelID, ModelVersionID, ObjectKey, ETag string
	SizeBytes                                int64
}

// batchRepository is the API's view of batch_upload_jobs. Lookups return
// ErrNotFound for a missing and for another tenant's row alike.
type batchRepository interface {
	JobByKey(ctx context.Context, tenantID, objectKey string) (*batchJobRow, error)
	JobByID(ctx context.Context, tenantID, id string) (*batchJobRow, error)
	// CreateJob registers a file; ErrNotFound means another request
	// registered the same file meanwhile.
	CreateJob(ctx context.Context, tenantID string, j newBatchJob, maxOpen int) (string, error)
}

type batchAPI struct {
	repo  batchRepository
	store uploadStore
	cfg   batchConfig
}

type batchFileCreated struct {
	Pointer   string    `json:"pointer"`
	UploadURL string    `json:"upload_url"`
	ExpiresAt time.Time `json:"expires_at"`
}

type batchUploadAccepted struct {
	BatchJobID string `json:"batch_job_id"`
}

type batchJobBody struct {
	BatchJobID     string          `json:"batch_job_id"`
	ModelID        string          `json:"model_id"`
	ModelVersionID string          `json:"model_version_id"`
	Status         string          `json:"status"`
	RowsAccepted   int64           `json:"rows_accepted"`
	RowsRejected   int64           `json:"rows_rejected"`
	Errors         json.RawMessage `json:"errors"`
	ErrorCode      *string         `json:"error_code"`
	CreatedAt      time.Time       `json:"created_at"`
	StartedAt      *time.Time      `json:"started_at"`
	FinishedAt     *time.Time      `json:"finished_at"`
	ArchivePrefix  *string         `json:"archive_prefix"`
}

// begin applies the checks every batch operation shares and returns the
// caller's tenant ("" when it has already answered).
func (h *handlers) beginBatch(w http.ResponseWriter, r *http.Request) string {
	principal, ok := authmiddleware.FromContext(r.Context())
	if !ok || principal == nil || !isValidUUID(principal.TenantID) {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return ""
	}
	if !mayUpload(h.rbac, principal) {
		writeError(w, http.StatusForbidden, "forbidden")
		return ""
	}
	if h.batch == nil {
		writeError(w, http.StatusServiceUnavailable, "batch upload is not enabled")
		return ""
	}
	w.Header().Set("Cache-Control", "no-store")
	return strings.ToLower(principal.TenantID)
}

func batchUnavailable(w http.ResponseWriter, what, tenantID string, err error) {
	log.Printf("ingestion-service: batch upload: %s failed (tenant=%s): %v", what, tenantID, err)
	writeError(w, http.StatusServiceUnavailable, "batch upload is unavailable; retry later")
}

// decodeObject reads a small JSON object body into dst.
func (h *handlers) decodeObject(w http.ResponseWriter, r *http.Request, dst any) bool {
	var raw json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, h.maxBodyBytes)).Decode(&raw); err != nil || !isJSONObject(raw) || json.Unmarshal(raw, dst) != nil {
		writeValidationError(w, fieldError{Field: "body", Message: "request body must be a JSON object with the documented fields"})
		return false
	}
	return true
}

// CreateBatchFile handles POST /v1/predictions/batch-upload/files.
func (h *handlers) CreateBatchFile(w http.ResponseWriter, r *http.Request) {
	tenantID := h.beginBatch(w, r)
	if tenantID == "" {
		return
	}
	var req struct {
		Format    string `json:"format"`
		SizeBytes int64  `json:"size_bytes"`
	}
	if !h.decodeObject(w, r, &req) {
		return
	}
	var errs []fieldError
	if req.Format != formatCSV && req.Format != formatParquet {
		errs = append(errs, fieldError{Field: "format", Message: "format must be csv or parquet"})
	}
	if req.SizeBytes < 1 || req.SizeBytes > h.batch.cfg.MaxBytes {
		errs = append(errs, fieldError{Field: "size_bytes", Message: fmt.Sprintf("size_bytes must be from 1 to %d", h.batch.cfg.MaxBytes)})
	}
	if len(errs) > 0 {
		writeValidationError(w, errs...)
		return
	}
	key := uploadPrefix + tenantID + "/" + uuid.NewString() + "." + req.Format
	expires := h.now().UTC().Add(h.batch.cfg.LinkTTL)
	link, err := h.batch.store.UploadLink(r.Context(), key, req.SizeBytes, h.batch.cfg.LinkTTL)
	if err != nil {
		batchUnavailable(w, "signing an upload link", tenantID, err)
		return
	}
	writeJSON(w, http.StatusCreated, batchFileCreated{Pointer: "s3://" + h.batch.cfg.Bucket + "/" + key, UploadURL: link, ExpiresAt: expires})
}

var uploadKeyPattern = regexp.MustCompile(`^uploads/([0-9a-f-]{36})/([0-9a-f-]{36})\.(csv|parquet)$`)

// objectKey returns the key a pointer names, if it lies in tenantID's own
// upload area of this service's bucket.
func (a *batchAPI) objectKey(pointer, tenantID string) (string, bool) {
	key, ok := strings.CutPrefix(pointer, "s3://"+a.cfg.Bucket+"/")
	if !ok {
		return "", false
	}
	m := uploadKeyPattern.FindStringSubmatch(key)
	if m == nil || m[1] != tenantID || !isValidUUID(m[2]) {
		return "", false
	}
	return key, true
}

// RegisterBatchUpload handles POST /v1/predictions/batch-upload.
func (h *handlers) RegisterBatchUpload(w http.ResponseWriter, r *http.Request) {
	tenantID := h.beginBatch(w, r)
	if tenantID == "" {
		return
	}
	var raw struct {
		ModelID        json.RawMessage `json:"model_id"`
		ModelVersionID json.RawMessage `json:"model_version_id"`
		Pointer        string          `json:"pointer"`
	}
	if !h.decodeObject(w, r, &raw) {
		return
	}
	var errs []fieldError
	var j newBatchJob
	j.ModelID, errs = requireUUIDField(raw.ModelID, "model_id", errs)
	j.ModelVersionID, errs = requireUUIDField(raw.ModelVersionID, "model_version_id", errs)
	key, ok := h.batch.objectKey(raw.Pointer, tenantID)
	if !ok {
		errs = append(errs, fieldError{Field: "pointer", Message: badPointerMessage})
	}
	if len(errs) > 0 {
		writeValidationError(w, errs...)
		return
	}
	j.ObjectKey = key

	schema, err := h.schemas.Resolve(r.Context(), tenantID, j.ModelVersionID)
	if errors.Is(err, ErrNotFound) || (err == nil && !uuidEqual(schema.ModelID, j.ModelID)) {
		writeError(w, http.StatusNotFound, notFoundMessage)
		return
	}
	if err != nil {
		batchUnavailable(w, "schema lookup", tenantID, err)
		return
	}
	if schema.Status == statusDeprecated {
		writeValidationError(w, fieldError{Field: "model_version_id", Message: deprecatedMessage})
		return
	}
	if _, _, err := parseVersionSchemas(schema); err != nil {
		writeValidationError(w, fieldError{Field: "model_version_id", Message: "the model version's registered schema cannot be used for ingestion: " + err.Error()})
		return
	}

	// A file is registered once: the same request again gets the same job.
	if h.answerExisting(w, r, tenantID, j) {
		return
	}
	size, etag, err := h.batch.store.Head(r.Context(), key)
	switch {
	case errors.Is(err, errFileMissing):
		writeValidationError(w, fieldError{Field: "pointer", Message: "no file has been uploaded to this pointer"})
		return
	case err != nil:
		batchUnavailable(w, "reading the uploaded file's size", tenantID, err)
		return
	case size < 1 || size > h.batch.cfg.MaxBytes || etag == "":
		writeValidationError(w, fieldError{Field: "pointer", Message: fmt.Sprintf("the uploaded file must have from 1 to %d bytes", h.batch.cfg.MaxBytes)})
		return
	}
	j.SizeBytes, j.ETag = size, etag
	id, err := h.batch.repo.CreateJob(r.Context(), tenantID, j, h.batch.cfg.MaxOpenJobs)
	if errors.Is(err, errTooManyOpenJobs) {
		writeError(w, http.StatusTooManyRequests, fmt.Sprintf("%d batch uploads are still being processed; retry when one has finished", h.batch.cfg.MaxOpenJobs))
		return
	}
	if errors.Is(err, ErrNotFound) && h.answerExisting(w, r, tenantID, j) {
		return
	}
	if err != nil {
		batchUnavailable(w, "registering the file", tenantID, err)
		return
	}
	writeJSON(w, http.StatusAccepted, batchUploadAccepted{BatchJobID: id})
}

// answerExisting answers a pointer that is already registered, and reports
// whether it answered.
func (h *handlers) answerExisting(w http.ResponseWriter, r *http.Request, tenantID string, j newBatchJob) bool {
	job, err := h.batch.repo.JobByKey(r.Context(), tenantID, j.ObjectKey)
	switch {
	case errors.Is(err, ErrNotFound):
		return false
	case err != nil:
		batchUnavailable(w, "job lookup", tenantID, err)
	case uuidEqual(job.ModelVersionID, j.ModelVersionID):
		writeJSON(w, http.StatusAccepted, batchUploadAccepted{BatchJobID: job.ID})
	default:
		writeError(w, http.StatusConflict, "this file is already registered for another model version")
	}
	return true
}

// GetBatchUpload handles GET /v1/predictions/batch-upload/{batch_job_id}.
func (h *handlers) GetBatchUpload(w http.ResponseWriter, r *http.Request) {
	tenantID := h.beginBatch(w, r)
	if tenantID == "" {
		return
	}
	id := r.PathValue("batch_job_id")
	if !isValidUUID(id) {
		writeError(w, http.StatusNotFound, jobNotFound)
		return
	}
	j, err := h.batch.repo.JobByID(r.Context(), tenantID, id)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, jobNotFound)
		return
	}
	if err != nil {
		batchUnavailable(w, "job lookup", tenantID, err)
		return
	}
	writeJSON(w, http.StatusOK, batchJobBody{
		BatchJobID: j.ID, ModelID: j.ModelID, ModelVersionID: j.ModelVersionID, Status: j.Status,
		RowsAccepted: j.RowsAccepted, RowsRejected: j.RowsRejected, Errors: j.Errors, ErrorCode: j.ErrorCode,
		CreatedAt: j.CreatedAt.UTC(), StartedAt: utc(j.StartedAt), FinishedAt: utc(j.FinishedAt),
		ArchivePrefix: archivePrefix(h.batch.cfg.ArchiveBucket, tenantID, j),
	})
}

// archivePrefix (Task 39E) names where a completed job's accepted rows are
// archived, as a static baseline's reference_pointer: the archive's folder
// of the day the rows were sent, or of the whole workspace when the job ran
// across midnight UTC. The worker stamps rows between started_at and
// finished_at; the minute on either side allows for clocks that differ.
func archivePrefix(bucket, tenantID string, j *batchJobRow) *string {
	if j.Status != "completed" || j.RowsAccepted < 1 || j.StartedAt == nil || j.FinishedAt == nil {
		return nil
	}
	p := "s3://" + bucket + "/tenant_id=" + tenantID + "/"
	from, to := j.StartedAt.UTC().Add(-time.Minute).Format(time.DateOnly), j.FinishedAt.UTC().Add(time.Minute).Format(time.DateOnly)
	if from == to {
		p += "date=" + from + "/"
	}
	return &p
}

func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

const batchJobColumns = `id::text, model_id::text, model_version_id::text, status, rows_accepted, rows_rejected, errors, error_code, created_at, started_at, finished_at`

func (r *pgxRepository) batchJob(ctx context.Context, tenantID, where string, arg any) (*batchJobRow, error) {
	var j batchJobRow
	err := withTenantTx(ctx, r.pool, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT `+batchJobColumns+` FROM batch_upload_jobs WHERE `+where, arg).Scan(
			&j.ID, &j.ModelID, &j.ModelVersionID, &j.Status, &j.RowsAccepted, &j.RowsRejected, &j.Errors, &j.ErrorCode,
			&j.CreatedAt, &j.StartedAt, &j.FinishedAt)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &j, nil
}

func (r *pgxRepository) JobByKey(ctx context.Context, tenantID, objectKey string) (*batchJobRow, error) {
	return r.batchJob(ctx, tenantID, "object_key = $1", objectKey)
}

func (r *pgxRepository) JobByID(ctx context.Context, tenantID, id string) (*batchJobRow, error) {
	return r.batchJob(ctx, tenantID, "id = $1::uuid", id)
}

func (r *pgxRepository) CreateJob(ctx context.Context, tenantID string, j newBatchJob, maxOpen int) (string, error) {
	var id string
	err := withTenantTxMode(ctx, r.pool, tenantID, pgx.ReadWrite, func(ctx context.Context, tx pgx.Tx) error {
		var open int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM batch_upload_jobs WHERE status IN ('pending', 'running')`).Scan(&open); err != nil {
			return err
		}
		if open >= maxOpen {
			return errTooManyOpenJobs
		}
		return tx.QueryRow(ctx, `INSERT INTO batch_upload_jobs (tenant_id, model_id, model_version_id, object_key, etag, size_bytes)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6)
			ON CONFLICT (tenant_id, object_key) DO NOTHING RETURNING id::text`,
			tenantID, j.ModelID, j.ModelVersionID, j.ObjectKey, j.ETag, j.SizeBytes).Scan(&id)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return id, err
}
