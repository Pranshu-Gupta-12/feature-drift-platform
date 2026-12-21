package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// Dependencies of the worker, as interfaces so the state machine and the
// flush pipeline are testable without Kafka.

type baselineSource interface {
	Latest(ctx context.Context, tenantID, modelVersionID string) (*baseline, error)
}

type metricsSink interface {
	Exists(ctx context.Context, tenantID, modelVersionID string, start time.Time) (bool, error)
	WriteWindow(ctx context.Context, tenantID, modelVersionID string, start time.Time, rows []metricRow) (writeOutcome, error)
	// ReadWindow returns a persisted window's stream rows and window_end
	// (read-back for publishing an already-persisted window, Task 19).
	ReadWindow(ctx context.Context, tenantID, modelVersionID string, start time.Time) ([]metricRow, time.Time, error)
}

type driftBridge interface {
	Compute(baseline []byte, features map[string]*featureBuffer) (*computeResult, error)
}

// kafkaOps is everything the worker does to Kafka besides polling.
type kafkaOps interface {
	Commit(ctx context.Context, offsets map[int32]int64) error
	// EndOffsets returns the current log-end offset of each partition.
	EndOffsets(ctx context.Context, parts []int32) (map[int32]int64, error)
	// CommittedOffsets returns the group's committed offset of each
	// partition that has one.
	CommittedOffsets(ctx context.Context, parts []int32) (map[int32]int64, error)
	Pause(parts []int32)
	Resume(parts []int32)
}

type pollClient interface {
	PollFetches(ctx context.Context) kgo.Fetches
	AllowRebalance()
}

// poisonRecordError stops the worker (D14/R4: no DLQ). The record's
// offset is never committed, so a restart re-reads it.
type poisonRecordError struct {
	Partition int32
	Offset    int64
	Reason    string
}

func (e *poisonRecordError) Error() string {
	return fmt.Sprintf("stream-worker: poison record on %s partition %d offset %d (%s); offset NOT committed, worker stopping",
		PredictionsRawTopic, e.Partition, e.Offset, e.Reason)
}

// worker is the stream worker. All state is guarded by mu: the poll loop
// holds it while processing a fetch, and the rebalance callbacks (which
// franz-go runs only between polls with BlockRebalanceOnPoll) take it too.
type worker struct {
	mu sync.Mutex

	tr        *tracker
	baselines baselineSource
	metrics   metricsSink
	bridge    driftBridge
	kafka     kafkaOps
	// publisher publishes persisted windows to drift.metrics.computed
	// (Task 19). main always sets it; nil disables publication (tests).
	publisher windowPublisher

	kafkaTimeout   time.Duration
	maxAttempts    int
	pollWait       time.Duration
	maxDBBackoff   time.Duration
	shutdownBudget time.Duration

	now func() time.Time
	log *slog.Logger

	// bridgeFatal is set once the bridge could not be restarted; no
	// further flush is attempted (the worker is exiting).
	bridgeFatal error
	// publishFatal is set by a permanent publication failure; likewise no
	// further flush is attempted.
	publishFatal error
}

func newWorker(cfg config, baselines baselineSource, metrics metricsSink, br driftBridge, kafka kafkaOps, log *slog.Logger) *worker {
	return &worker{
		tr:             newTracker(cfg.WindowGracePeriod, cfg.MaxBufferedValues),
		baselines:      baselines,
		metrics:        metrics,
		bridge:         br,
		kafka:          kafka,
		kafkaTimeout:   cfg.KafkaOperationTimeout,
		maxAttempts:    cfg.BridgeMaxAttempts,
		pollWait:       tickInterval / 2,
		maxDBBackoff:   30 * time.Second,
		shutdownBudget: ShutdownTimeout,
		now:            time.Now,
		log:            log,
	}
}

// ---- rebalance callbacks ----

func (w *worker) onAssigned(parts []int32) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.tr.assign(parts)
}

// onRevoked is R3 for the revoked partitions: flush their closable
// windows, commit their frontier, drop their remaining (open) windows
// without committing them; the next owner replays those records.
func (w *worker) onRevoked(ctx context.Context, parts []int32) {
	if len(parts) == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	set := partSet(parts)
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), w.shutdownBudget)
	defer cancel()
	if err := w.flushFinal(fctx, set); err != nil {
		w.log.Error("bridge unavailable during revoke flush", "event", "transient_failure", "stage", "bridge", "error", err.Error())
	}
	w.commit(fctx, set)
	w.drop(parts, "revoked")
}

// onLost drops lost partitions without flushing or committing: another
// member may already own them.
func (w *worker) onLost(parts []int32) {
	if len(parts) == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.drop(parts, "lost")
}

func (w *worker) drop(parts []int32, why string) {
	var paused []int32
	for _, p := range parts {
		if ps, ok := w.tr.partitions[p]; ok && ps.paused {
			paused = append(paused, p)
		}
	}
	n := w.tr.dropPartitions(parts)
	if len(paused) > 0 {
		// Pause state survives reassignment in the client; clear it.
		w.kafka.Resume(paused)
	}
	w.log.Info("partitions released", "event", "shutdown", "reason", why, "partitions", parts, "dropped_open_windows", n)
}

func partSet(parts []int32) map[int32]bool {
	m := make(map[int32]bool, len(parts))
	for _, p := range parts {
		m[p] = true
	}
	return m
}

// ---- poll loop ----

// run is the poll loop. It returns nil on a clean shutdown (ctx canceled)
// and an error for a poison record or a fatal bridge failure.
func (w *worker) run(ctx context.Context, cl pollClient) error {
	for {
		if ctx.Err() != nil {
			return w.shutdown("signal")
		}
		pctx, cancel := context.WithTimeout(ctx, w.pollWait)
		fetches := cl.PollFetches(pctx)
		cancel()
		if fetches.IsClientClosed() {
			return w.shutdown("client_closed")
		}
		fetches.EachError(func(topic string, p int32, err error) {
			if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
				w.log.Warn("fetch error", "event", "transient_failure", "stage", "fetch", "partition", p, "error", err.Error())
			}
		})
		var recs []*kgo.Record
		fetches.EachRecord(func(r *kgo.Record) { recs = append(recs, r) })

		w.mu.Lock()
		w.initPartitions(ctx)
		err := w.handleRecords(recs)
		if err == nil {
			err = w.tick(ctx)
		}
		w.mu.Unlock()
		cl.AllowRebalance()

		if err != nil {
			var pe *poisonRecordError
			if errors.As(err, &pe) {
				return errors.Join(err, w.shutdown("poison_record"))
			}
			// Fatal bridge or publication failure: nothing more can be
			// computed or published. Commit what is already terminal and
			// exit non-zero.
			w.mu.Lock()
			cctx, cancel := context.WithTimeout(context.Background(), w.kafkaTimeout)
			w.commit(cctx, nil)
			cancel()
			w.mu.Unlock()
			reason := "bridge_fatal"
			if errors.Is(err, errPublishPermanent) {
				reason = "publish_fatal"
			}
			w.log.Error("worker stopping", "event", "shutdown", "reason", reason, "error", err.Error())
			return err
		}
	}
}

// initPartitions fixes replay_end (R1) — the log-end offset at assignment
// — and the resume offset of newly assigned partitions. Until replay_end
// is known, records are treated as replay records (never dropped) and
// windows do not close, so a lookup failure only delays closing.
func (w *worker) initPartitions(ctx context.Context) {
	parts := w.tr.needsReplayEnd()
	if len(parts) == 0 {
		return
	}
	octx, cancel := context.WithTimeout(ctx, w.kafkaTimeout)
	defer cancel()
	if committed, err := w.kafka.CommittedOffsets(octx, parts); err == nil {
		for p, o := range committed {
			if ps, ok := w.tr.partitions[p]; ok && !ps.replayEndKnown {
				w.tr.setStartOffset(p, o)
			}
		}
	} else {
		w.log.Warn("committed offset lookup failed", "event", "transient_failure", "stage", "kafka_offsets", "error", err.Error())
	}
	ends, err := w.kafka.EndOffsets(octx, parts)
	if err != nil {
		w.log.Warn("log-end offset lookup failed; replay end unknown, will retry", "event", "transient_failure", "stage", "kafka_offsets", "error", err.Error())
		return
	}
	for p, end := range ends {
		if _, ok := w.tr.partitions[p]; ok {
			w.tr.setReplayEnd(p, end)
		}
	}
}

// handleRecords classifies records in order. It stops at the first poison
// record: later records are not observed, so nothing at or past the
// poison offset can become committable.
func (w *worker) handleRecords(recs []*kgo.Record) error {
	now := w.now()
	for _, r := range recs {
		trace := ""
		for _, h := range r.Headers {
			if h.Key == "trace_id" {
				trace = string(h.Value)
			}
		}
		ev, err := decodeEvent(r.Value, trace)
		if err != nil {
			reason, _ := isPoison(err)
			w.tr.poison(r.Partition, r.Offset)
			w.log.Error("poison record", "event", "poison_record", "partition", r.Partition, "offset", r.Offset, "reason", reason)
			return &poisonRecordError{Partition: r.Partition, Offset: r.Offset, Reason: reason}
		}
		w.tr.observe(r.Partition, r.Offset, ev, now)
	}
	return nil
}

// tick runs the periodic work: drop logs, closing and flushing, commit,
// backpressure.
func (w *worker) tick(ctx context.Context) error {
	w.logDrops()
	now := w.now()
	deadline := time.Now().Add(flushBudget)
	for _, win := range w.tr.closeDue(now) {
		if time.Now().After(deadline) || ctx.Err() != nil {
			break // the rest flush next tick
		}
		if err := w.flush(ctx, win); err != nil {
			return err
		}
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), w.kafkaTimeout)
	w.commit(cctx, nil)
	cancel()
	w.backpressure()
	return nil
}

func (w *worker) logDrops() {
	late, future := w.tr.drainAggregates()
	emit := func(m map[aggKey]*aggCount, event, msg string) {
		keys := make([]aggKey, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].start != keys[j].start {
				return keys[i].start < keys[j].start
			}
			return keys[i].tenantID+keys[i].modelVersionID < keys[j].tenantID+keys[j].modelVersionID
		})
		for _, k := range keys {
			a := m[k]
			w.log.Warn(msg, "event", event,
				"tenant_id", k.tenantID, "model_version_id", k.modelVersionID,
				"window_start", time.Unix(k.start, 0).UTC().Format(time.RFC3339),
				"partition", k.partition, "offset_min", a.firstOffset, "offset_max", a.lastOffset,
				"count", a.count, "trace_id", a.firstTraceID)
		}
	}
	emit(late, "late_events", "late records dropped")
	emit(future, "future_event", "future-dated records dropped")
}

func (w *worker) commit(ctx context.Context, parts map[int32]bool) {
	offs := w.tr.committable(parts)
	if len(offs) == 0 {
		return
	}
	if err := w.kafka.Commit(ctx, offs); err != nil {
		w.log.Warn("offset commit failed; retrying next cycle", "event", "commit_failed", "error", err.Error())
		return
	}
	w.tr.markCommitted(offs)
}

func (w *worker) backpressure() {
	if w.tr.overCap() {
		if parts := w.tr.pausable(); len(parts) > 0 {
			w.kafka.Pause(parts)
			w.tr.setPaused(parts, true)
			w.log.Warn("buffered values at cap; fetching paused", "event", "backpressure_paused",
				"partitions", parts, "buffered_values", w.tr.buffered, "max_buffered_values", w.tr.maxBuffered)
		}
		return
	}
	if parts := w.tr.pausedPartitions(); len(parts) > 0 {
		w.kafka.Resume(parts)
		w.tr.setPaused(parts, false)
		w.log.Info("buffered values below cap; fetching resumed", "event", "backpressure_resumed",
			"partitions", parts, "buffered_values", w.tr.buffered)
	}
}

// ---- flushing ----

func (w *worker) windowAttrs(win *window) []any {
	return []any{
		"tenant_id", win.key.tenantID, "model_version_id", win.key.modelVersionID,
		"window_start", win.startTime().Format(time.RFC3339), "partition", win.key.partition,
		"offset_min", win.minOffset, "offset_max", win.maxOffset, "trace_id", win.firstTraceID,
	}
}

func (w *worker) terminal(win *window, s windowState, level slog.Level, msg, event string, extra ...any) {
	w.tr.markTerminal(win, s) // before the frontier is next computed
	attrs := append([]any{"event", event}, w.windowAttrs(win)...)
	attrs = append(attrs, "records", win.records)
	attrs = append(attrs, extra...)
	w.log.Log(context.Background(), level, msg, attrs...)
}

// transientDB keeps the window CLOSING (blocking the frontier) and backs
// off its next attempt. DB failures are not bounded (R5 bounds only the
// bridge).
func (w *worker) transientDB(win *window, stage string, err error) {
	win.dbFailures++
	backoff := time.Second << min(win.dbFailures-1, 5)
	if backoff > w.maxDBBackoff {
		backoff = w.maxDBBackoff
	}
	win.nextAttempt = w.now().Add(backoff)
	attrs := append([]any{"event", "transient_failure", "stage", stage}, w.windowAttrs(win)...)
	attrs = append(attrs, "attempt", win.dbFailures, "retry_in", backoff.String(), "error", err.Error())
	w.log.Warn("transient failure; window will be retried", attrs...)
}

// flush runs one flush attempt of a CLOSING window. It returns an error
// only for a fatal bridge failure or a permanent publication failure; every
// other outcome either makes the window terminal or schedules a retry. A
// persisted window becomes terminal only after its measurement events are
// published (publisher.go).
func (w *worker) flush(ctx context.Context, win *window) error {
	if win.overLimit {
		w.terminal(win, stateSkipped, slog.LevelWarn, "window skipped", "window_skipped",
			"reason", "feature_value_limit", "limit", MaxFeatureWindowValues)
		return nil
	}
	tenant, version, start := win.key.tenantID, win.key.modelVersionID, win.startTime()

	exists, err := w.metrics.Exists(ctx, tenant, version, start)
	if err != nil {
		w.transientDB(win, "metrics_exists", err)
		return nil
	}
	if exists {
		return w.publishAndFinish(ctx, win, nil, stateAlreadyPersisted, "window already persisted", "window_already_persisted")
	}

	bl, err := w.baselines.Latest(ctx, tenant, version)
	if errors.Is(err, errBaselineUnavailable) {
		w.terminal(win, stateSkipped, slog.LevelWarn, "window skipped", "window_skipped", "reason", "no_baseline")
		return nil
	}
	if err != nil {
		w.transientDB(win, "baseline_lookup", err)
		return nil
	}

	send := map[string]*featureBuffer{}
	for name, fb := range win.features {
		if !fb.mixed && fb.len() > 0 {
			send[name] = fb
		}
	}
	if !win.exclusionsLogged {
		win.exclusionsLogged = true
		w.logWorkerExclusions(win)
	}
	if len(send) == 0 {
		w.terminal(win, stateCompletedEmpty, slog.LevelInfo, "window completed with no metrics", "window_completed_empty",
			"reason", "no_supported_features", "baseline_id", bl.ID)
		return nil
	}

	res, err := w.bridge.Compute(bl.Stats, send)
	if err != nil {
		be, _ := bridgeErrorOf(err)
		switch {
		case be == nil || be.kind == bridgeFatal:
			w.bridgeFatal = err
			return err
		case be.kind == bridgeEngineError:
			w.terminal(win, stateSkipped, slog.LevelWarn, "window skipped", "window_skipped",
				"reason", "engine_error", "error_type", be.errType, "error", be.msg, "baseline_id", bl.ID)
			return nil
		}
		win.bridgeAttempts++
		attrs := append([]any{"event", "transient_failure", "stage", "bridge"}, w.windowAttrs(win)...)
		attrs = append(attrs, "attempt", win.bridgeAttempts, "max_attempts", w.maxAttempts, "error_type", be.errType, "error", be.msg)
		w.log.Warn("bridge failure; bridge restarted", attrs...)
		if win.bridgeAttempts >= w.maxAttempts {
			w.terminal(win, stateFailedPermanent, slog.LevelError, "window failed permanently", "window_failed_permanent",
				"attempts", win.bridgeAttempts, "error_type", be.errType)
			return nil
		}
		win.nextAttempt = w.now() // retry the same window next tick
		return nil
	}
	for _, ex := range res.Excluded {
		attrs := append([]any{"event", "feature_excluded"}, w.windowAttrs(win)...)
		w.log.Info("feature excluded", append(attrs, "feature", ex.Feature, "reason", ex.Reason)...)
	}

	rows := rowsFromReport(res.Report)
	if len(rows) == 0 {
		w.terminal(win, stateCompletedEmpty, slog.LevelInfo, "window completed with no metrics", "window_completed_empty",
			"reason", "insufficient_data", "baseline_id", bl.ID)
		return nil
	}
	outcome, err := w.metrics.WriteWindow(ctx, tenant, version, start, rows)
	switch {
	case errors.Is(err, errInvalidMetricRow):
		w.terminal(win, stateSkipped, slog.LevelError, "window skipped", "window_skipped", "reason", "invalid_engine_result")
	case err != nil:
		w.transientDB(win, "metrics_write", err)
	case outcome == writeAlreadyPersisted:
		return w.publishAndFinish(ctx, win, nil, stateAlreadyPersisted, "window already persisted", "window_already_persisted")
	default:
		return w.publishAndFinish(ctx, win, rows, statePersisted, "window flushed", "window_flushed",
			"rows", len(rows), "baseline_id", bl.ID)
	}
	return nil
}

func (w *worker) logWorkerExclusions(win *window) {
	var names []string
	reasons := map[string]string{}
	for name, fb := range win.features {
		if fb.mixed {
			names = append(names, name)
			reasons[name] = "mixed_kinds"
		}
	}
	for name := range win.unsupported {
		names = append(names, name)
		reasons[name] = "unsupported_kind"
	}
	sort.Strings(names)
	for _, name := range names {
		attrs := append([]any{"event", "feature_excluded"}, w.windowAttrs(win)...)
		w.log.Info("feature excluded", append(attrs, "feature", name, "reason", reasons[name])...)
	}
}

// flushFinal is R3: close every closable window of parts (nil = all) and
// give each CLOSING window one flush attempt, within ctx. Open windows are
// left alone (never committed).
func (w *worker) flushFinal(ctx context.Context, parts map[int32]bool) error {
	if w.bridgeFatal != nil || w.publishFatal != nil {
		return nil // nothing can be computed or published; open/closing windows are replayed
	}
	for _, win := range w.tr.closingForShutdown(w.now(), parts) {
		if ctx.Err() != nil {
			return nil
		}
		if err := w.flush(ctx, win); err != nil {
			return err
		}
	}
	return nil
}

// shutdown is R3 for the whole worker: polling has stopped; flush the
// closable windows, commit the frontier, drop open windows without
// committing. Bounded by ShutdownTimeout.
func (w *worker) shutdown(reason string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), w.shutdownBudget)
	defer cancel()
	ferr := w.flushFinal(ctx, nil)
	w.commit(ctx, nil)
	open := len(w.tr.windows)
	w.log.Info("worker stopped", "event", "shutdown", "reason", reason, "uncommitted_open_windows", open)
	if ferr != nil {
		return fmt.Errorf("stream-worker: shutdown flush failed: %w", ferr)
	}
	return nil
}

// ---- franz-go wiring ----

type kgoOps struct {
	cl  *kgo.Client
	adm *kadm.Client
}

func (k *kgoOps) Commit(ctx context.Context, offsets map[int32]int64) error {
	req := map[int32]kgo.EpochOffset{}
	for p, o := range offsets {
		req[p] = kgo.EpochOffset{Epoch: -1, Offset: o}
	}
	var cerr error
	k.cl.CommitOffsetsSync(ctx, map[string]map[int32]kgo.EpochOffset{PredictionsRawTopic: req},
		func(_ *kgo.Client, _ *kmsg.OffsetCommitRequest, resp *kmsg.OffsetCommitResponse, err error) {
			if err != nil {
				cerr = err
				return
			}
			for _, t := range resp.Topics {
				for _, p := range t.Partitions {
					if e := kerr.ErrorForCode(p.ErrorCode); e != nil {
						cerr = errors.Join(cerr, fmt.Errorf("partition %d: %w", p.Partition, e))
					}
				}
			}
		})
	return cerr
}

func (k *kgoOps) EndOffsets(ctx context.Context, parts []int32) (map[int32]int64, error) {
	listed, err := k.adm.ListEndOffsets(ctx, PredictionsRawTopic)
	if err != nil {
		return nil, err
	}
	out := map[int32]int64{}
	var errs error
	for _, p := range parts {
		lo, ok := listed.Lookup(PredictionsRawTopic, p)
		switch {
		case !ok:
			errs = errors.Join(errs, fmt.Errorf("partition %d: no end offset", p))
		case lo.Err != nil:
			errs = errors.Join(errs, fmt.Errorf("partition %d: %w", p, lo.Err))
		default:
			out[p] = lo.Offset
		}
	}
	if len(out) == 0 && errs != nil {
		return nil, errs
	}
	return out, nil
}

func (k *kgoOps) CommittedOffsets(ctx context.Context, parts []int32) (map[int32]int64, error) {
	resp, err := k.adm.FetchOffsetsForTopics(ctx, ConsumerGroup, PredictionsRawTopic)
	if err != nil {
		return nil, err
	}
	out := map[int32]int64{}
	for _, p := range parts {
		if o, ok := resp.Lookup(PredictionsRawTopic, p); ok && o.Err == nil && o.At >= 0 {
			out[p] = o.At
		}
	}
	return out, nil
}

func (k *kgoOps) Pause(parts []int32) {
	k.cl.PauseFetchPartitions(map[string][]int32{PredictionsRawTopic: parts})
}

func (k *kgoOps) Resume(parts []int32) {
	k.cl.ResumeFetchPartitions(map[string][]int32{PredictionsRawTopic: parts})
}

// newConsumerClient builds the consumer-group client: manual commits
// only, rebalances processed only between polls, a new group starts at
// the earliest offset. The worker never creates predictions.raw.
func newConsumerClient(cfg config, w *worker, extra ...kgo.Opt) (*kgo.Client, error) {
	opts := []kgo.Opt{
		kgo.SeedBrokers(cfg.KafkaBootstrapServers...),
		kgo.ConsumerGroup(ConsumerGroup),
		kgo.ConsumeTopics(PredictionsRawTopic),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.OnPartitionsAssigned(func(_ context.Context, _ *kgo.Client, assigned map[string][]int32) {
			w.onAssigned(assigned[PredictionsRawTopic])
		}),
		kgo.OnPartitionsRevoked(func(ctx context.Context, _ *kgo.Client, revoked map[string][]int32) {
			w.onRevoked(ctx, revoked[PredictionsRawTopic])
		}),
		kgo.OnPartitionsLost(func(_ context.Context, _ *kgo.Client, lost map[string][]int32) {
			w.onLost(lost[PredictionsRawTopic])
		}),
	}
	opts = append(opts, extra...)
	cl, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("stream-worker: create kafka client: %w", err)
	}
	return cl, nil
}
