package main

// Task 38 (ADR-0028): the batch-upload worker. It logs in as
// fddp_batch_upload, which can only call migration 0038's functions; the
// tenant is always the stored job's. A file is downloaded to a temporary
// file, its columns and row count are checked, and its rows are sent to
// predictions.raw in blocks, saving progress after each block. An event's
// id depends only on the job and the row, so after a crash at most the
// block in flight is sent twice, with the same ids.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"
)

const (
	maxStoredErrors = 20
	// maxEventBytes keeps an event under Kafka's default 1 MiB record batch.
	maxEventBytes = 900_000
	// maxBlockBytes ends a block of large rows early.
	maxBlockBytes = 8 << 20
	// unpackFactor bounds a Parquet file's unpacked size (× the size limit).
	unpackFactor    = 10
	uploadRetention = 7 * 24 * time.Hour
	purgeInterval   = time.Hour
)

type claimedJob struct {
	ID, TenantID, ObjectKey, ETag string
	SizeBytes, RowsDone           int64
	Attempt                       int
	Schema                        ModelVersionSchema
	Found                         bool // the model version is still the tenant's
}

// batchFuncs is all the worker can do in the database.
type batchFuncs interface {
	Claim(ctx context.Context, lease time.Duration) (*claimedJob, error) // nil: nothing to do
	Record(ctx context.Context, j *claimedJob, from, next, accepted, rejected int64, errs []storedError) (bool, error)
	Finish(ctx context.Context, j *claimedJob, code string, errs []storedError) (bool, error)
	Release(ctx context.Context, j *claimedJob) error
}

// blockPublisher returns only after Kafka acknowledged every record.
type blockPublisher interface {
	PublishBlock(ctx context.Context, key []byte, values [][]byte, headers map[string]string) error
}

type batchWorker struct {
	db        batchFuncs
	store     uploadStore
	publisher blockPublisher
	cfg       batchConfig
	now       func() time.Time
	lastPurge time.Time
}

var errJobTaken = errors.New("another worker took the job over")

func (w *batchWorker) run(ctx context.Context) {
	for ctx.Err() == nil {
		worked, err := w.once(ctx)
		if err != nil && ctx.Err() == nil {
			log.Printf("ingestion-service: batch worker: %v", err)
		}
		if worked && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(w.cfg.Poll):
		}
	}
}

// once processes one job, if there is one.
func (w *batchWorker) once(ctx context.Context) (bool, error) {
	if now := w.now(); now.Sub(w.lastPurge) >= purgeInterval {
		w.lastPurge = now
		if n, err := w.store.Purge(ctx, now.Add(-uploadRetention)); err != nil {
			log.Printf("ingestion-service: batch worker: deleting old uploads: %v", err)
		} else if n > 0 {
			log.Printf("ingestion-service: batch worker: deleted %d uploads older than 7 days", n)
		}
	}
	j, err := w.db.Claim(ctx, w.cfg.Lease)
	if err != nil || j == nil {
		return false, err
	}
	err = w.process(ctx, j)
	var fe *fileError
	code := ""
	switch {
	case err == nil:
	case errors.Is(err, errJobTaken):
		log.Printf("ingestion-service: batch job %s: %v", j.ID, err)
		return true, nil
	case errors.As(err, &fe):
		code = fe.code
	default:
		// An outage or shutdown: give the job back; its progress is saved.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return true, errors.Join(fmt.Errorf("job %s: %w", j.ID, err), w.db.Release(rctx, j))
	}
	var errs []storedError
	if fe != nil {
		for _, e := range fe.errs[:min(len(fe.errs), maxStoredErrors)] {
			errs = append(errs, newStoredError(nil, e))
		}
	}
	ok, err := w.db.Finish(ctx, j, code, errs)
	if err != nil {
		return true, fmt.Errorf("job %s: finish: %w", j.ID, err)
	}
	if !ok {
		return true, nil
	}
	if code == "" {
		code = "completed"
	}
	log.Printf("ingestion-service: batch job %s: %s", j.ID, code)
	if err := w.store.Delete(ctx, j.ObjectKey); err != nil {
		log.Printf("ingestion-service: batch job %s: the file is left for the 7-day cleanup: %v", j.ID, err)
	}
	return true, nil
}

func (w *batchWorker) process(ctx context.Context, j *claimedJob) error {
	if !j.Found || j.Schema.Status == statusDeprecated {
		return &fileError{code: "model_version_unavailable", errs: []fieldError{{Field: "model_version_id", Message: deprecatedMessage}}}
	}
	feat, pred, err := parseVersionSchemas(&j.Schema)
	if err != nil {
		return &fileError{code: "model_version_unavailable", errs: []fieldError{{Field: "model_version_id", Message: err.Error()}}}
	}
	f, err := os.CreateTemp("", "fddp-batch-*")
	if err != nil {
		return err
	}
	defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
	stopBeating := w.keepAlive(ctx, j)
	defer stopBeating()
	switch err := w.store.Download(ctx, j.ObjectKey, j.ETag, f); {
	case errors.Is(err, errFileMissing):
		return &fileError{code: "file_missing", errs: []fieldError{{Field: "file", Message: err.Error()}}}
	case errors.Is(err, errFileChanged):
		return &fileError{code: "file_changed", errs: []fieldError{{Field: "file", Message: err.Error()}}}
	case err != nil:
		return err
	}
	rows, err := openRows(f, formatOf(j.ObjectKey), feat, pred, w.cfg.MaxBytes*unpackFactor)
	if err != nil {
		return err
	}
	if rows.NumRows() > w.cfg.MaxRows {
		return tooManyRows(rows.NumRows(), w.cfg.MaxRows)
	}
	for range j.RowsDone { // sent before a restart
		if _, err := rows.Next(); err != nil {
			return err
		}
	}
	stopBeating() // from here on every block says "still working"
	if err := w.record(ctx, j, j.RowsDone, 0, 0, nil); err != nil {
		return err
	}
	for {
		done, err := w.block(ctx, j, rows)
		if done || err != nil {
			return err
		}
	}
}

// keepAlive says "still working" while a file is downloaded and checked, so
// that a slow download is not mistaken for a dead worker. The returned
// function stops it and may be called more than once.
func (w *batchWorker) keepAlive(ctx context.Context, j *claimedJob) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(w.cfg.Lease / 4)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if _, err := w.db.Record(ctx, j, j.RowsDone, j.RowsDone, 0, 0, nil); err != nil && ctx.Err() == nil {
					log.Printf("ingestion-service: batch job %s: heartbeat: %v", j.ID, err)
				}
			}
		}
	}()
	return func() { cancel(); <-done }
}

// block sends the next rows and saves the progress; done after the last row.
func (w *batchWorker) block(ctx context.Context, j *claimedJob, rows rowReader) (done bool, err error) {
	var events [][]byte
	var errs []storedError
	var fileErr error
	next, rejected, size := j.RowsDone, int64(0), 0
	for next < j.RowsDone+int64(w.cfg.BlockRows) && size < maxBlockBytes {
		row, err := rows.Next()
		if errors.Is(err, io.EOF) {
			done = true
			break
		}
		if err != nil {
			fileErr = err // the rows read before the damage still count
			break
		}
		next++
		event, problems, err := w.event(j, next, &row)
		if err != nil {
			return false, err
		}
		if len(problems) == 0 {
			events, size = append(events, event), size+len(event)
			continue
		}
		rejected++
		if len(errs) < maxStoredErrors {
			n := next
			errs = append(errs, newStoredError(&n, problems[0]))
		}
	}
	if len(events) > 0 {
		headers := map[string]string{"trace_id": traceIDOf(j.ID)}
		if err := w.publisher.PublishBlock(ctx, partitionKey(j.TenantID, j.Schema.ModelID), events, headers); err != nil {
			return false, err
		}
	}
	if next > j.RowsDone {
		if err := w.record(ctx, j, next, int64(len(events)), rejected, errs); err != nil {
			return false, err
		}
	}
	return done, fileErr
}

func (w *batchWorker) record(ctx context.Context, j *claimedJob, next, accepted, rejected int64, errs []storedError) error {
	ok, err := w.db.Record(ctx, j, j.RowsDone, next, accepted, rejected, errs)
	if err != nil {
		return fmt.Errorf("save progress: %w", err)
	}
	if !ok {
		return errJobTaken
	}
	j.RowsDone = next
	return nil
}

// event returns the serialized event of one row, or why it is rejected.
func (w *batchWorker) event(j *claimedJob, row int64, r *batchRow) ([]byte, []fieldError, error) {
	problems, err := checkRow(r, &j.Schema)
	if err != nil || len(problems) > 0 {
		return nil, problems, err
	}
	r.req.ModelID, r.req.ModelVersionID = j.Schema.ModelID, j.Schema.ModelVersionID
	b, err := proto.Marshal(buildPredictionEvent(batchEventID(j.ID, row), j.TenantID, traceIDOf(j.ID), w.now().UTC(), &r.req))
	if err != nil {
		return nil, nil, fmt.Errorf("row %d: marshal: %w", row, err)
	}
	if len(b) > maxEventBytes {
		return nil, []fieldError{{Field: "row", Message: fmt.Sprintf("the row is larger than %d bytes", maxEventBytes)}}, nil
	}
	return b, nil, nil
}

// batchEventID is the same for the same row of the same job, always.
func batchEventID(jobID string, row int64) string {
	return uuid.NewSHA1(uuid.MustParse(jobID), fmt.Appendf(nil, "row:%d", row)).String()
}

// traceIDOf gives every event of a job one trace id: the job's own id.
func traceIDOf(jobID string) string { return strings.ReplaceAll(strings.ToLower(jobID), "-", "") }

// pgxBatchFuncs calls the definer functions as fddp_batch_upload.
type pgxBatchFuncs struct{ pool *pgxpool.Pool }

func (p *pgxBatchFuncs) Claim(ctx context.Context, lease time.Duration) (*claimedJob, error) {
	var j claimedJob
	var status *string
	err := p.pool.QueryRow(ctx, `SELECT id::text, tenant_id::text, model_id::text, model_version_id::text, object_key, etag, size_bytes,
			attempt, rows_done, feature_schema, prediction_schema, version_status FROM batch_upload_claim($1)`, int(lease/time.Second)).Scan(
		&j.ID, &j.TenantID, &j.Schema.ModelID, &j.Schema.ModelVersionID, &j.ObjectKey, &j.ETag, &j.SizeBytes,
		&j.Attempt, &j.RowsDone, &j.Schema.FeatureSchema, &j.Schema.PredictionSchema, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("claim: %w", err)
	}
	if status != nil {
		j.Found, j.Schema.Status = true, *status
	}
	return &j, nil
}

func errorsJSON(errs []storedError) (string, error) {
	if len(errs) == 0 {
		return "[]", nil
	}
	b, err := json.Marshal(errs)
	return string(b), err
}

func (p *pgxBatchFuncs) Record(ctx context.Context, j *claimedJob, from, next, accepted, rejected int64, errs []storedError) (ok bool, err error) {
	e, err := errorsJSON(errs)
	if err != nil {
		return false, err
	}
	err = p.pool.QueryRow(ctx, `SELECT batch_upload_record($1::uuid, $2, $3, $4, $5, $6, $7::jsonb)`,
		j.ID, j.Attempt, from, next, accepted, rejected, e).Scan(&ok)
	return ok, err
}

func (p *pgxBatchFuncs) Finish(ctx context.Context, j *claimedJob, code string, errs []storedError) (ok bool, err error) {
	e, err := errorsJSON(errs)
	if err != nil {
		return false, err
	}
	var c *string
	if code != "" {
		c = &code
	}
	err = p.pool.QueryRow(ctx, `SELECT batch_upload_finish($1::uuid, $2, $3, $4::jsonb)`, j.ID, j.Attempt, c, e).Scan(&ok)
	return ok, err
}

func (p *pgxBatchFuncs) Release(ctx context.Context, j *claimedJob) error {
	_, err := p.pool.Exec(ctx, `SELECT batch_upload_release($1::uuid, $2)`, j.ID, j.Attempt)
	return err
}
