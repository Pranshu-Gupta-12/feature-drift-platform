package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
)

// exportHeader is the file's first line; its columns never change order.
var exportHeader = []string{"model_version_id", "resolution", "window_start", "window_end", "feature_name", "metric_type", "value", "sample_count"}

// exportZone: the file gives times as the dashboard does, in Indian Standard
// Time, each with its offset (+05:30).
var exportZone = time.FixedZone("IST", 5*3600+30*60)

var errTooManyRows = errors.New("query-service: export has too many rows")

// exportWorker writes the files of drift_exports (Task 39C, ADR-0031): one
// job at a time, the whole file or nothing. A worker that dies leaves its
// job running; after the lease the job is taken again.
type exportWorker struct {
	queue   exportQueue
	results resultReader
	files   fileStore
	cfg     exportConfig
}

func (w *exportWorker) run(ctx context.Context) {
	for ctx.Err() == nil {
		worked, err := w.once(ctx)
		if err != nil && ctx.Err() == nil {
			log.Printf("query-service: export worker: %v", err)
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

func exportKey(t *exportTask, attempt int) string {
	return fmt.Sprintf("drift/%s/%s-%d.csv", t.TenantID, t.ID, attempt)
}

// once deletes expired files, then does one job; worked reports whether
// there was one. An error leaves the job to be taken again.
func (w *exportWorker) once(ctx context.Context) (worked bool, err error) {
	if err := w.expire(ctx); err != nil {
		return false, err
	}
	t, err := w.queue.Claim(ctx, w.cfg.Lease)
	if err != nil || t == nil {
		return false, err
	}
	// Stop before another worker may take the job.
	ctx, cancel := context.WithTimeout(ctx, w.cfg.Lease*8/10)
	defer cancel()
	for a := 1; a < t.Attempt; a++ { // a file an earlier, lost attempt may have left
		if err := w.files.Delete(ctx, exportKey(t, a)); err != nil {
			return true, err
		}
	}
	body, rows, err := w.build(ctx, t)
	if errors.Is(err, errTooManyRows) {
		log.Printf("query-service: export %s failed: more than %d rows", t.ID, w.cfg.MaxRows)
		return true, w.queue.Fail(ctx, t, "too_many_rows")
	}
	if err != nil {
		return true, fmt.Errorf("export %s: %w", t.ID, err)
	}
	key := exportKey(t, t.Attempt)
	if err := w.files.Put(ctx, key, body); err != nil {
		return true, fmt.Errorf("export %s: %w", t.ID, err)
	}
	ok, err := w.queue.Finish(ctx, t, rows, key)
	if err != nil {
		return true, fmt.Errorf("export %s: finish: %w", t.ID, err)
	}
	if !ok { // another attempt owns the job now
		return true, w.files.Delete(ctx, key)
	}
	log.Printf("query-service: export %s completed (%d rows, attempt %d)", t.ID, rows, t.Attempt)
	return true, nil
}

func (w *exportWorker) build(ctx context.Context, t *exportTask) ([]byte, int, error) {
	var buf bytes.Buffer
	out := csv.NewWriter(&buf)
	if err := out.Write(exportHeader); err != nil {
		return nil, 0, err
	}
	n := 0
	err := w.results.Read(ctx, t, func(m metricRow) error {
		if n++; n > w.cfg.MaxRows {
			return errTooManyRows
		}
		return out.Write([]string{
			m.ModelVersionID, t.Resolution,
			m.WindowStart.In(exportZone).Format(time.RFC3339), m.WindowEnd.In(exportZone).Format(time.RFC3339),
			spreadsheetText(m.FeatureName), m.MetricType,
			strconv.FormatFloat(m.Value, 'g', -1, 64), strconv.FormatInt(m.SampleCount, 10),
		})
	})
	if err != nil {
		return nil, 0, err
	}
	out.Flush()
	return buf.Bytes(), n, out.Error()
}

// spreadsheetText keeps a spreadsheet from running a customer-defined name
// as a formula: such a name gets a leading apostrophe.
func spreadsheetText(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r\n", rune(s[0])) {
		return "'" + s
	}
	return s
}

func (w *exportWorker) expire(ctx context.Context) error {
	jobs, err := w.queue.Expired(ctx, 100)
	if err != nil {
		return fmt.Errorf("list expired exports: %w", err)
	}
	for _, j := range jobs {
		if err := w.files.Delete(ctx, j[1]); err != nil {
			return err
		}
		if err := w.queue.MarkExpired(ctx, j[0]); err != nil {
			return fmt.Errorf("mark export expired: %w", err)
		}
	}
	return nil
}
