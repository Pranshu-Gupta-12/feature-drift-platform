package main

// Evaluator loop: consumer group alert-engine on drift.metrics.computed.
//
// Records are processed one at a time, in partition order. A record is
// "done" when its transaction committed, it was a no-op, or it was durably
// quarantined; offsets are committed only for done records, after the
// database commit (at-least-once; redelivery is idempotent through the
// per-rule watermark). A retryable failure is retried with backoff
// indefinitely and the consumer stalls rather than skip the record; a
// failure of the quarantine insert itself is retried the same way and the
// offset is never committed before it succeeds.

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

// processor is the database side, faked in unit tests.
type processor interface {
	process(ctx context.Context, ev *measurementEvent) (processResult, error)
	quarantine(ctx context.Context, topic string, partition int32, offset int64, reason string, value []byte) error
}

// pollClient is the subset of *kgo.Client the loop uses.
type pollClient interface {
	PollRecords(ctx context.Context, maxPollRecords int) kgo.Fetches
	CommitRecords(ctx context.Context, rs ...*kgo.Record) error
	AllowRebalance()
}

type evaluator struct {
	db      processor
	log     *slog.Logger
	maxPoll int
	// commitTimeout bounds an offset commit (not canceled by shutdown).
	commitTimeout time.Duration
	backoffMin    time.Duration
	backoffMax    time.Duration
	sleep         func(ctx context.Context, d time.Duration) error
}

func newEvaluator(db processor, log *slog.Logger, cfg config) *evaluator {
	return &evaluator{db: db, log: log, maxPoll: cfg.MaxPollRecords, commitTimeout: cfg.KafkaOperationTimeout,
		backoffMin: retryInitialBackoff, backoffMax: retryMaxBackoff, sleep: sleepCtx}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// errStopping: the context was canceled while a record was being retried;
// the record is not done and its offset is not committed.
var errStopping = errors.New("alert-engine: stopping")

// run polls until ctx is canceled (graceful shutdown: the record in flight
// finishes or is left uncommitted, done records are committed, then the
// caller closes the client, leaving the group).
func (e *evaluator) run(ctx context.Context, cl pollClient) error {
	for {
		if ctx.Err() != nil {
			return nil
		}
		fetches := cl.PollRecords(ctx, e.maxPoll)
		if fetches.IsClientClosed() {
			return nil
		}
		fetches.EachError(func(topic string, p int32, err error) {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				e.log.Warn("fetch error", "event", "transient_failure", "stage", "fetch", "topic", topic, "partition", p, "error", errorClass(err))
			}
		})
		var done []*kgo.Record
		var stopErr error
		fetches.EachRecord(func(r *kgo.Record) {
			if stopErr != nil {
				return
			}
			if err := e.handle(ctx, r); err != nil {
				stopErr = err
				return
			}
			done = append(done, r)
		})
		if len(done) > 0 {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.commitTimeout)
			if err := cl.CommitRecords(cctx, done...); err != nil {
				// Not fatal: the records are redelivered and are no-ops.
				e.log.Warn("offset commit failed; records will be redelivered", "event", "commit_failed", "error", errorClass(err))
			}
			cancel()
		}
		cl.AllowRebalance()
		if stopErr != nil {
			return nil
		}
	}
}

func recordAttrs(r *kgo.Record) []any {
	return []any{"topic", r.Topic, "partition", r.Partition, "offset", r.Offset}
}

// handle makes one record done, or returns errStopping on shutdown.
func (e *evaluator) handle(ctx context.Context, r *kgo.Record) error {
	ev, err := decodeEvent(r.Value)
	if err != nil {
		_, reason := classify(err)
		return e.quarantine(ctx, r, reason)
	}
	attrs := append(recordAttrs(r), "event_id", ev.EventID, "tenant_id", ev.TenantID, "model_version_id", ev.ModelVersionID,
		"window_start", ev.WindowStart.Format(time.RFC3339), "chunk_index", ev.ChunkIndex, "chunk_count", ev.ChunkCount)
	if ev.ComputedBy != computedByStream {
		e.log.Info("measurement event ignored (batch measurements are not evaluated)", append(attrs, "event", "measurement_ignored", "computed_by", ev.ComputedBy)...)
		return nil
	}
	backoff := e.backoffMin
	for attempt := 1; ; attempt++ {
		// The transaction is not canceled by shutdown: it commits or rolls
		// back within its own timeout.
		res, err := e.db.process(context.WithoutCancel(ctx), ev)
		if err == nil {
			e.log.Info("measurement event evaluated", append(attrs, "event", "measurement_evaluated", "rules", res.Rules,
				"stale", res.Stale, "no_breach", res.NoBreach, "new_alerts", res.NewAlerts, "evidence_updates", res.Evidence,
				"reminders", res.Reminders, "escalated", res.Escalated)...)
			return nil
		}
		retryable, reason := classify(err)
		if !retryable {
			e.log.Error("measurement event permanently unprocessable; quarantining", append(attrs, "event", "measurement_rejected", "reason", reason, "error", errorClass(err))...)
			return e.quarantine(ctx, r, reason)
		}
		e.log.Warn("transient failure; measurement event will be retried", append(attrs, "event", "transient_failure", "stage", "evaluate",
			"attempt", attempt, "retry_in", backoff.String(), "error", errorClass(err))...)
		if e.sleep(ctx, backoff) != nil {
			return errStopping
		}
		backoff = min(backoff*2, e.backoffMax)
	}
}

// quarantine retries the durable quarantine insert until it succeeds; the
// record is done only then.
func (e *evaluator) quarantine(ctx context.Context, r *kgo.Record, reason string) error {
	backoff := e.backoffMin
	for attempt := 1; ; attempt++ {
		err := e.db.quarantine(context.WithoutCancel(ctx), r.Topic, r.Partition, r.Offset, reason, r.Value)
		if err == nil {
			e.log.Error("measurement record quarantined", append(recordAttrs(r), "event", "record_quarantined", "reason", reason)...)
			return nil
		}
		e.log.Warn("quarantine failed; offset not committed, retrying", append(recordAttrs(r), "event", "transient_failure", "stage", "quarantine",
			"attempt", attempt, "retry_in", backoff.String(), "error", errorClass(err))...)
		if e.sleep(ctx, backoff) != nil {
			return errStopping
		}
		backoff = min(backoff*2, e.backoffMax)
	}
}
