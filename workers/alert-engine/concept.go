package main

// Task 29 (ADR-0019; owner decisions M2, M4, M5): concept-drift alerting.
//
// The batch worker queues every concept target-day it writes (new or
// revised) in concept_evaluation_queue (migration 0030). This loop claims
// queued rows through concept_queue_claim (FOR UPDATE SKIP LOCKED; a claim
// older than 10 minutes is retried, at most 20 attempts) and evaluates each
// one as a measurement event of its tenant — window = the UTC day, the
// measurements keyed by label and concept metric — in one transaction with
// the same rules, alert, audit and outbox code as stream events
// (store.process). A day older than the revision window is not evaluated.
// A permanent failure records its reason on the row; a retryable one leaves
// the row claimed, so it is retried after the claim expires.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
)

// conceptItem is one claimed queue row.
type conceptItem struct {
	ID, TenantID, ModelVersionID, Label string
	Day                                 time.Time
	Metrics                             map[string]float64
	Attempts                            int
}

func (s *store) claimConcept(ctx context.Context, limit int) ([]conceptItem, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	rows, err := s.pool.Query(ctx, `SELECT id::text, tenant_id::text, model_version_id::text, label, day, metrics, attempts
		FROM concept_queue_claim($1)`, limit)
	if err != nil {
		return nil, fmt.Errorf("alert-engine: claim concept rows: %w", err)
	}
	defer rows.Close()
	var out []conceptItem
	for rows.Next() {
		var it conceptItem
		var raw []byte
		if err := rows.Scan(&it.ID, &it.TenantID, &it.ModelVersionID, &it.Label, &it.Day, &raw, &it.Attempts); err != nil {
			return nil, fmt.Errorf("alert-engine: claim concept rows: %w", err)
		}
		if err := json.Unmarshal(raw, &it.Metrics); err != nil {
			it.Metrics = nil // finished below as invalid
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

var errorCodeChars = regexp.MustCompile(`[^a-z_]+`)

// errorCode turns a classify reason into the queue's [a-z_]{1,40} code.
func errorCode(reason string) string {
	c := strings.Trim(errorCodeChars.ReplaceAllString(strings.ToLower(reason), "_"), "_")
	if c == "" {
		c = "failed"
	}
	if len(c) > 40 {
		c = c[:40]
	}
	return c
}

func (s *store) finishConcept(ctx context.Context, id string, code *string) error {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var ok bool
	if err := s.pool.QueryRow(ctx, `SELECT concept_queue_finish($1::uuid, $2)`, id, code).Scan(&ok); err != nil {
		return fmt.Errorf("alert-engine: finish concept row: %w", err)
	}
	return nil
}

// conceptEvent is the measurement event of one queued target-day.
func conceptEvent(it conceptItem) (*measurementEvent, error) {
	if !isUUID(it.TenantID) || !isUUID(it.ModelVersionID) || it.Label == "" || len(it.Label) > maxFeatureNameBytes || len(it.Metrics) == 0 {
		return nil, invalid("concept row: malformed tenant, version, label or metrics")
	}
	day := time.Date(it.Day.Year(), it.Day.Month(), it.Day.Day(), 0, 0, 0, 0, time.UTC)
	ev := &measurementEvent{EventID: strings.ToLower(it.ID), TenantID: strings.ToLower(it.TenantID),
		ModelVersionID: strings.ToLower(it.ModelVersionID), WindowStart: day, WindowEnd: day.Add(24 * time.Hour),
		ComputedBy: "batch", Concept: true, Measurements: map[measurementKey]measurement{}}
	for name, v := range it.Metrics {
		ev.Measurements[measurementKey{feature: it.Label, metric: name}] = measurement{FeatureName: it.Label, MetricType: name, Value: v}
	}
	return ev, nil
}

// conceptProcessor is the store's part the loop needs (a fake in tests).
type conceptProcessor interface {
	claimConcept(ctx context.Context, limit int) ([]conceptItem, error)
	finishConcept(ctx context.Context, id string, code *string) error
	process(ctx context.Context, ev *measurementEvent) (processResult, error)
}

type conceptLoop struct {
	db       conceptProcessor
	log      *slog.Logger
	interval time.Duration
	lookback int // days
	batch    int
	now      func() time.Time
}

// run polls until ctx ends; a full batch is followed at once by the next.
func (l *conceptLoop) run(ctx context.Context) error {
	for {
		n, err := l.once(ctx)
		if err != nil && ctx.Err() == nil {
			l.log.Warn("concept evaluation poll failed", "event", "concept_poll_failed", "error", err.Error())
		}
		if ctx.Err() != nil {
			return nil
		}
		if n == l.batch && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(l.interval):
		}
	}
}

// once claims and evaluates one batch; it returns how many rows it claimed.
func (l *conceptLoop) once(ctx context.Context) (int, error) {
	items, err := l.db.claimConcept(ctx, l.batch)
	if err != nil {
		return 0, err
	}
	now := l.now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	oldest := today.AddDate(0, 0, -l.lookback)
	for _, it := range items {
		ev, err := conceptEvent(it)
		if err != nil {
			code := "invalid_row"
			if ferr := l.db.finishConcept(ctx, it.ID, &code); ferr != nil {
				return len(items), ferr
			}
			l.log.Warn("concept row refused", "event", "concept_refused", "row", it.ID, "reason", code)
			continue
		}
		if ev.WindowStart.Before(oldest) {
			code := "outside_revision_window"
			if ferr := l.db.finishConcept(ctx, it.ID, &code); ferr != nil {
				return len(items), ferr
			}
			continue
		}
		res, err := l.db.process(ctx, ev)
		if err != nil {
			retryable, reason := classify(err)
			if retryable {
				l.log.Warn("concept evaluation failed, will retry", "event", "concept_retry", "row", it.ID,
					"tenant_id", ev.TenantID, "attempt", it.Attempts, "error_class", errorClass(err))
				continue
			}
			code := errorCode(reason)
			if ferr := l.db.finishConcept(ctx, it.ID, &code); ferr != nil {
				return len(items), ferr
			}
			l.log.Error("concept evaluation failed permanently", "event", "concept_failed", "row", it.ID,
				"tenant_id", ev.TenantID, "reason", code)
			continue
		}
		if err := l.db.finishConcept(ctx, it.ID, nil); err != nil {
			return len(items), err
		}
		l.log.Info("concept day evaluated", "event", "concept_evaluated", "row", it.ID, "tenant_id", ev.TenantID,
			"model_version_id", ev.ModelVersionID, "day", ev.WindowStart.Format("2006-01-02"), "rules", res.Rules,
			"new_alerts", res.NewAlerts, "evidence", res.Evidence, "reminders", res.Reminders, "escalated", res.Escalated, "no_breach", res.NoBreach)
	}
	return len(items), nil
}
