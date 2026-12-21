package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// shutdownFlushTimeout bounds the final flush + commit on shutdown.
const shutdownFlushTimeout = 30 * time.Second

// invalidRecordError reports an undecodable / unarchivable record
// (decision D9). Its offset is never committed; the worker stops so the
// failure is loud, and on restart the group resumes at (or before) this
// record, so it is retried rather than skipped.
type invalidRecordError struct {
	Topic     string
	Partition int32
	Offset    int64
	Err       error
}

func (e *invalidRecordError) Error() string {
	return fmt.Sprintf("archival-worker: %s partition %d offset %d: %v (offset NOT committed; worker stopping so the record is retried, not skipped)",
		e.topic(), e.Partition, e.Offset, e.Err)
}
func (e *invalidRecordError) Unwrap() error { return e.Err }

func (e *invalidRecordError) topic() string {
	if e.Topic == "" {
		return PredictionsRawTopic
	}
	return e.Topic
}

// errPermanent marks a flush failure that retrying cannot fix.
var errPermanent = errors.New("permanent archive failure")

// offsetCommitter commits predictions.raw offsets for consumer group
// "archive". Offsets are "next offset to read" (Kafka convention).
type offsetCommitter interface {
	Commit(ctx context.Context, offsets map[int32]int64) error
}

// pollClient is the subset of *kgo.Client the run loop needs.
type pollClient interface {
	PollFetches(ctx context.Context) kgo.Fetches
	AllowRebalance()
}

// worker ties the batcher, the object store and the committer together.
// The ordering rule it enforces everywhere is:
//
//	decode → buffer → flush → successful upload → commit
//
// An offset is committed only when every record below it in that
// partition is durably in object storage.
type worker struct {
	mu            sync.Mutex
	topic         string
	labels        bool // ground_truth mode (Task 27)
	b             *batcher
	store         ObjectStore
	committer     offsetCommitter
	kafkaTimeout  time.Duration
	uploadTimeout time.Duration
	now           func() time.Time
	sleep         func(ctx context.Context, d time.Duration) error
	logf          func(format string, args ...interface{})
	maxBackoff    time.Duration
	pollWait      time.Duration
	// maxBuffered caps rows buffered across all buffers; 0 = no cap (r7).
	maxBuffered int
}

func newWorker(cfg config, store ObjectStore, committer offsetCommitter) *worker {
	poll := cfg.FlushInterval / 4
	if poll > time.Second {
		poll = time.Second
	}
	if poll < 50*time.Millisecond {
		poll = 50 * time.Millisecond
	}
	return &worker{
		topic:         cfg.topic(),
		labels:        cfg.Source == SourceGroundTruth,
		b:             newBatcher(cfg.FlushMaxEvents, cfg.FlushInterval),
		store:         store,
		committer:     committer,
		kafkaTimeout:  cfg.KafkaOperationTimeout,
		uploadTimeout: cfg.UploadTimeout,
		now:           time.Now,
		sleep:         sleepCtx,
		logf:          log.Printf,
		maxBackoff:    30 * time.Second,
		pollWait:      poll,
		maxBuffered:   cfg.MaxBufferedEvents,
	}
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

// handleRecords decodes and buffers records in order, flushing any
// buffer that reaches the size threshold, then commits what is safe.
// On an invalid record it stops immediately (later records are not
// accepted, so the commit watermark stays at or below the bad offset)
// and returns *invalidRecordError.
func (w *worker) handleRecords(ctx context.Context, recs []*kgo.Record) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, rec := range recs {
		if rec.Topic != w.topic {
			continue
		}
		key, full, err := w.accept(rec)
		if err != nil {
			// Log coordinates only — never the payload (it carries
			// tenant feature data or labels).
			w.logf("archival-worker: invalid record at %s partition %d offset %d: %v", rec.Topic, rec.Partition, rec.Offset, err)
			return &invalidRecordError{Topic: rec.Topic, Partition: rec.Partition, Offset: rec.Offset, Err: err}
		}
		if full {
			if err := w.flushWithRetry(ctx, key); err != nil {
				return err
			}
		}
		if w.maxBuffered > 0 && w.b.pending() >= w.maxBuffered {
			// r7: overall memory cap reached (many tenants or dates, each
			// buffer below FlushMaxEvents). Flush everything; offsets are
			// committed below exactly as after any other flush.
			w.logf("archival-worker: %d buffered events reached ARCHIVE_MAX_BUFFERED_EVENTS; flushing all buffers", w.b.pending())
			for _, k := range w.b.allKeys() {
				if err := w.flushWithRetry(ctx, k); err != nil {
					return err
				}
			}
		}
	}
	w.commitLocked(ctx)
	return nil
}

// accept decodes one record of the worker's source and buffers it. It
// returns the buffer's key and whether that buffer is full.
func (w *worker) accept(rec *kgo.Record) (bufferKey, bool, error) {
	if w.labels {
		dl, err := decodeLabel(rec.Value)
		if err != nil {
			return bufferKey{}, false, err
		}
		key := bufferKey{TenantID: dl.TenantID, Date: dl.Date, Partition: rec.Partition}
		row := toLabelRow(dl.Event, rec.Value, rec.Topic, rec.Partition, rec.Offset)
		return key, w.b.addLabel(key, row, rec.Offset, w.now()), nil
	}
	de, err := decodeEvent(rec.Value)
	if err != nil {
		return bufferKey{}, false, err
	}
	key := bufferKey{TenantID: de.TenantID, Date: de.Date, Partition: rec.Partition}
	row := toRow(de.Event, rec.Value, rec.Topic, rec.Partition, rec.Offset)
	return key, w.b.add(key, row, rec.Offset, w.now()), nil
}

// flushDue flushes buffers whose age reached the flush interval.
func (w *worker) flushDue(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, key := range w.b.due(w.now()) {
		if err := w.flushWithRetry(ctx, key); err != nil {
			return err
		}
	}
	w.commitLocked(ctx)
	return nil
}

// flushAll flushes every buffer (shutdown). Buffers that fail to upload
// within ctx are left uncommitted; their records will be re-read.
func (w *worker) flushAll(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	var errs []error
	for _, key := range w.b.allKeys() {
		if err := w.flushWithRetry(ctx, key); err != nil {
			errs = append(errs, err)
		}
	}
	if err := w.commitLocked(ctx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// onRevoked runs from the consumer-group rebalance callback: flush and
// commit what this worker can for the partitions it is losing, then
// forget them. Anything not durably uploaded is dropped uncommitted and
// re-read by the next owner.
func (w *worker) onRevoked(ctx context.Context, parts []int32) {
	set := map[int32]bool{}
	for _, p := range parts {
		set[p] = true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, key := range w.b.keysForPartitions(set) {
		if err := w.flushOnce(ctx, key); err != nil {
			w.logf("archival-worker: flush on revoke failed for partition %d (records will be re-read by the new owner): %v", key.Partition, err)
		}
	}
	w.commitLocked(ctx)
	if n := w.b.dropPartitions(set); n > 0 {
		w.logf("archival-worker: dropped %d unarchived buffered records for revoked partitions (not committed)", n)
	}
}

// onLost: partitions were lost without a clean revoke — commits would be
// rejected, so drop the buffers without committing.
func (w *worker) onLost(parts []int32) {
	set := map[int32]bool{}
	for _, p := range parts {
		set[p] = true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if n := w.b.dropPartitions(set); n > 0 {
		w.logf("archival-worker: dropped %d buffered records for lost partitions (not committed)", n)
	}
}

// flushWithRetry retries a failed upload with capped exponential
// backoff until it succeeds, a permanent error occurs, or ctx ends.
// Nothing is committed while it retries; consumption pauses, which is
// the EDD §17.3 "fall behind, never drop" backpressure behaviour.
func (w *worker) flushWithRetry(ctx context.Context, key bufferKey) error {
	backoff := 500 * time.Millisecond
	for attempt := 1; ; attempt++ {
		err := w.flushOnce(ctx, key)
		if err == nil {
			return nil
		}
		if errors.Is(err, errPermanent) {
			return err
		}
		w.logf("archival-worker: upload attempt %d failed for partition %d (will retry; offsets not committed): %v", attempt, key.Partition, err)
		if serr := w.sleep(ctx, backoff); serr != nil {
			return fmt.Errorf("archival-worker: giving up on upload for partition %d: %w (last error: %v)", key.Partition, serr, err)
		}
		if backoff *= 2; backoff > w.maxBackoff {
			backoff = w.maxBackoff
		}
	}
}

// flushOnce encodes and uploads one buffer; on success the buffer is
// removed (its records become committable).
func (w *worker) flushOnce(ctx context.Context, key bufferKey) error {
	buf, ok := w.b.buffers[key]
	if !ok {
		return nil
	}
	objKey, err := objectKey(key, w.topic, buf.firstOffset, buf.lastOffset)
	if err != nil {
		return fmt.Errorf("%w: %v", errPermanent, err)
	}
	var body []byte
	if w.labels {
		body, err = encodeLabelParquet(buf.labels, key.TenantID)
	} else {
		body, err = encodeParquet(buf.rows, key.TenantID)
	}
	if err != nil {
		return fmt.Errorf("%w: %v", errPermanent, err)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	uctx, cancel := context.WithTimeout(ctx, w.uploadTimeout)
	defer cancel()
	if err := w.store.Put(uctx, objKey, body); err != nil {
		return err
	}
	w.logf("archival-worker: archived %d events → %s", buf.size(), objKey)
	w.b.remove(key)
	return nil
}

// commitLocked commits every partition whose safe watermark advanced.
// A commit failure is logged and retried on the next cycle; the data is
// already durable, so the only effect is possible re-archiving
// (at-least-once) after a restart.
func (w *worker) commitLocked(ctx context.Context) error {
	offs := w.b.committable()
	if len(offs) == 0 {
		return nil
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), w.kafkaTimeout)
	defer cancel()
	if err := w.committer.Commit(cctx, offs); err != nil {
		w.logf("archival-worker: offset commit failed (will retry next cycle): %v", err)
		return err
	}
	w.b.markCommitted(offs)
	return nil
}

// run is the poll loop. It returns nil on a clean shutdown (ctx
// canceled and everything flushed + committed), and an error otherwise.
func (w *worker) run(ctx context.Context, cl pollClient) error {
	for {
		if ctx.Err() != nil {
			return w.shutdown()
		}
		pctx, cancel := context.WithTimeout(ctx, w.pollWait)
		fetches := cl.PollFetches(pctx)
		cancel()
		if fetches.IsClientClosed() {
			return w.shutdown()
		}
		fetches.EachError(func(topic string, p int32, err error) {
			if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
				w.logf("archival-worker: fetch error %s partition %d: %v", topic, p, err)
			}
		})
		var recs []*kgo.Record
		fetches.EachRecord(func(r *kgo.Record) { recs = append(recs, r) })

		err := w.handleRecords(ctx, recs)
		if err == nil {
			err = w.flushDue(ctx)
		}
		cl.AllowRebalance()
		if err != nil {
			if ctx.Err() != nil && !isInvalidRecord(err) && !errors.Is(err, errPermanent) {
				// Shutdown interrupted an upload retry: the outcome is
				// whatever the final flush achieves.
				return w.shutdown()
			}
			// Invalid record or permanent failure: persist and commit
			// whatever is safe, then stop loudly.
			return errors.Join(err, w.shutdown())
		}
	}
}

func isInvalidRecord(err error) bool {
	var ire *invalidRecordError
	return errors.As(err, &ire)
}

// shutdown flushes everything it can within shutdownFlushTimeout and
// commits only what was durably uploaded.
func (w *worker) shutdown() error {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownFlushTimeout)
	defer cancel()
	if err := w.flushAll(ctx); err != nil {
		return fmt.Errorf("archival-worker: shutdown flush incomplete (unflushed records were NOT committed and will be re-read): %w", err)
	}
	return nil
}

// kgoCommitter commits through the consumer-group client.
type kgoCommitter struct {
	cl    *kgo.Client
	topic string
}

func (c *kgoCommitter) Commit(ctx context.Context, offsets map[int32]int64) error {
	req := map[int32]kgo.EpochOffset{}
	for p, o := range offsets {
		req[p] = kgo.EpochOffset{Epoch: -1, Offset: o}
	}
	var cerr error
	c.cl.CommitOffsetsSync(ctx, map[string]map[int32]kgo.EpochOffset{c.topic: req},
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

// newConsumerClient builds the consumer-group client. Offsets are
// committed manually (never auto-committed), rebalances are only
// processed between polls, and a brand-new group starts from the
// earliest offset so nothing produced before the worker's first start
// is skipped. The worker never creates predictions.raw (Task 12 owns it).
func newConsumerClient(cfg config, w *worker, extra ...kgo.Opt) (*kgo.Client, error) {
	opts := []kgo.Opt{
		kgo.SeedBrokers(cfg.KafkaBootstrapServers...),
		kgo.ConsumerGroup(cfg.group()),
		kgo.ConsumeTopics(cfg.topic()),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.OnPartitionsRevoked(func(ctx context.Context, _ *kgo.Client, revoked map[string][]int32) {
			w.onRevoked(ctx, revoked[cfg.topic()])
		}),
		kgo.OnPartitionsLost(func(_ context.Context, _ *kgo.Client, lost map[string][]int32) {
			w.onLost(lost[cfg.topic()])
		}),
	}
	opts = append(opts, extra...)
	cl, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("archival-worker: create kafka client: %w", err)
	}
	return cl, nil
}
