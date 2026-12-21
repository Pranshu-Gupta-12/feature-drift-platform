package main

// Measurement-event publication (Task 19, ADR-0008 D2/D19).
//
// After a window's drift_metrics transaction commits — or when the window
// is found already persisted — the worker publishes the window's stored
// measurements as DriftMetricsComputedEvent records on
// drift.metrics.computed, BEFORE the window becomes terminal. Because the
// commit frontier on predictions.raw is derived from non-terminal windows,
// the frontier never passes a persisted window whose events were not all
// acknowledged: a crash after the TSDB commit and before publication
// replays the window, which is then found ALREADY_PERSISTED and published
// from the rows read back from TimescaleDB (never recomputed).
//
// Ordering gate (G1): a window is not published while an earlier,
// unfinished window of the same (partition, tenant, model version) exists.
// Chunks of one window are produced synchronously, in index order, one at
// a time. Together with the record key — one model version always maps to
// one partition — the Alert Engine therefore receives the windows of a
// model version in window-start order, and its per-rule watermark can never
// discard a window it has not evaluated.

import (
	"context"
	"crypto/sha1" //nolint:gosec // RFC 4122 §4.3 name-based UUIDs are defined over SHA-1; not used for security.
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/feature-drift-platform/workers/stream-worker/gen/eventsv1"
)

const (
	// DriftMetricsTopic carries DriftMetricsComputedEvent (ADR-0008).
	DriftMetricsTopic = "drift.metrics.computed"
	// MaxMeasurementsPerEvent bounds one event (C2): a window with more
	// measurements is split into deterministic chunks.
	MaxMeasurementsPerEvent = 1000
)

// metricsEventNamespace is the RFC 4122 namespace of measurement-event ids.
// A fixed constant: changing it would change every event id.
var metricsEventNamespace = [16]byte{0x2c, 0x8e, 0x41, 0x7d, 0x5b, 0x90, 0x4a, 0x3f, 0x9e, 0x12, 0x6d, 0xc4, 0x0b, 0x77, 0x58, 0xa1}

// errPublishPermanent marks a publication failure a retry cannot fix
// (authorization, invalid topic, record rejected): the worker stops
// without committing the window (fatal-error policy, as for the bridge).
var errPublishPermanent = errors.New("permanent publication failure")

// windowPublisher publishes one persisted window: every chunk, in order,
// each acknowledged before the next is sent. A nil publisher disables
// publication (unit tests of unrelated behavior only; main always wires
// one).
type windowPublisher interface {
	Publish(ctx context.Context, recs []*kgo.Record) error
}

// uuidV5 returns the RFC 4122 version-5 UUID of name in namespace ns.
func uuidV5(ns [16]byte, name string) string {
	h := sha1.New() //nolint:gosec
	h.Write(ns[:])
	h.Write([]byte(name))
	var b [16]byte
	copy(b[:], h.Sum(nil))
	b[6] = b[6]&0x0f | 0x50
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// metricsRecordKey is the record key of a model version's events: lowercase
// hex SHA-256 of lower(tenant) ":" lower(model version) — the ingestion
// partition-key convention, so one model version maps to one partition.
func metricsRecordKey(tenantID, modelVersionID string) []byte {
	sum := sha256.Sum256([]byte(strings.ToLower(tenantID) + ":" + strings.ToLower(modelVersionID)))
	return []byte(hex.EncodeToString(sum[:]))
}

// buildWindowRecords turns a window's stored rows into its chunked records.
// Deterministic: the same rows always give the same records, ids and order.
func buildWindowRecords(tenantID, modelVersionID string, start, end time.Time, traceID string, rows []metricRow) ([]*kgo.Record, error) {
	if len(rows) == 0 {
		return nil, errors.New("stream-worker: no rows to publish")
	}
	sorted := append([]metricRow(nil), rows...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].FeatureName != sorted[j].FeatureName {
			return sorted[i].FeatureName < sorted[j].FeatureName
		}
		return sorted[i].MetricType < sorted[j].MetricType
	})
	for i := 1; i < len(sorted); i++ {
		if sorted[i].FeatureName == sorted[i-1].FeatureName && sorted[i].MetricType == sorted[i-1].MetricType {
			return nil, errors.New("stream-worker: duplicate (feature, metric) in window rows")
		}
	}
	tenantID, modelVersionID = strings.ToLower(tenantID), strings.ToLower(modelVersionID)
	start, end = start.UTC(), end.UTC()
	count := (len(sorted) + MaxMeasurementsPerEvent - 1) / MaxMeasurementsPerEvent
	key := metricsRecordKey(tenantID, modelVersionID)
	recs := make([]*kgo.Record, 0, count)
	for i := 0; i < count; i++ {
		lo, hi := i*MaxMeasurementsPerEvent, min((i+1)*MaxMeasurementsPerEvent, len(sorted))
		ev := &eventsv1.DriftMetricsComputedEvent{
			Metadata: &eventsv1.EventMetadata{
				EventId: uuidV5(metricsEventNamespace, fmt.Sprintf("drift-metrics|%s|%s|%s|%s|%d/%d",
					tenantID, modelVersionID, start.Format(time.RFC3339), ComputedBy, i, count)),
				TenantId:   tenantID,
				TraceId:    traceID,
				OccurredAt: timestamppb.New(end),
			},
			ModelVersionId: modelVersionID,
			WindowStart:    timestamppb.New(start),
			WindowEnd:      timestamppb.New(end),
			ComputedBy:     ComputedBy,
			ChunkIndex:     int32(i),
			ChunkCount:     int32(count),
		}
		for _, r := range sorted[lo:hi] {
			ev.Measurements = append(ev.Measurements, &eventsv1.DriftMeasurement{
				FeatureName: r.FeatureName, MetricType: r.MetricType, Value: r.Value, SampleCount: r.SampleCount,
			})
		}
		value, err := proto.MarshalOptions{Deterministic: true}.Marshal(ev)
		if err != nil {
			return nil, fmt.Errorf("stream-worker: marshal measurement event: %w", err)
		}
		rec := &kgo.Record{Topic: DriftMetricsTopic, Key: key, Value: value}
		if traceID != "" {
			rec.Headers = []kgo.RecordHeader{{Key: "trace_id", Value: []byte(traceID)}}
		}
		recs = append(recs, rec)
	}
	return recs, nil
}

// kafkaPublisher produces with acks=all through a dedicated producer client.
type kafkaPublisher struct {
	cl      *kgo.Client
	timeout time.Duration
}

// permanentProduceErrors are rejections a retry cannot fix.
var permanentProduceErrors = []error{
	kerr.TopicAuthorizationFailed, kerr.ClusterAuthorizationFailed, kerr.InvalidTopicException,
	kerr.MessageTooLarge, kerr.RecordListTooLarge, kerr.InvalidRecord, kerr.CorruptMessage,
}

func classifyProduceError(err error) error {
	for _, p := range permanentProduceErrors {
		if errors.Is(err, p) {
			return fmt.Errorf("%w: %w", errPublishPermanent, err)
		}
	}
	return err
}

func (p *kafkaPublisher) Publish(ctx context.Context, recs []*kgo.Record) error {
	for _, rec := range recs {
		pctx, cancel := context.WithTimeout(ctx, p.timeout)
		err := p.cl.ProduceSync(pctx, rec).FirstErr()
		cancel()
		if err != nil {
			return classifyProduceError(err)
		}
	}
	return nil
}

// newProducerClient is the publication client: acks from every in-sync
// replica, no idempotent producer (so the delivery timeout is honored, as
// in ingestion-service), murmur2 key partitioning, no lingering.
func newProducerClient(cfg config, extra ...kgo.Opt) (*kgo.Client, error) {
	opts := []kgo.Opt{
		kgo.SeedBrokers(cfg.KafkaBootstrapServers...),
		kgo.DefaultProduceTopic(DriftMetricsTopic),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.DisableIdempotentWrite(),
		kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)),
		kgo.ProducerLinger(0),
		kgo.RecordDeliveryTimeout(cfg.PublishTimeout),
	}
	cl, err := kgo.NewClient(append(opts, extra...)...)
	if err != nil {
		return nil, fmt.Errorf("stream-worker: create producer client: %w", err)
	}
	return cl, nil
}

// ensureMetricsTopic creates drift.metrics.computed if it is missing and
// leaves an existing topic untouched (never deleted or reconfigured).
func ensureMetricsTopic(ctx context.Context, cl *kgo.Client, partitions int32, rf int16) (bool, error) {
	resp, err := kadm.NewClient(cl).CreateTopic(ctx, partitions, rf, nil, DriftMetricsTopic)
	if err == nil {
		err = resp.Err
	}
	if err != nil {
		if errors.Is(err, kerr.TopicAlreadyExists) {
			return false, nil
		}
		return false, fmt.Errorf("ensure topic %q: %w", DriftMetricsTopic, err)
	}
	return true, nil
}

// earlierUnfinished returns an unfinished window of the same partition,
// tenant and model version that starts before win (the ordering gate). A
// window is finished once it is terminal; terminal windows are removed from
// the tracker, so skipped, empty and permanently failed windows never block.
func (w *worker) earlierUnfinished(win *window) *window {
	var earliest *window
	for _, o := range w.tr.windows {
		if o == win || o.state.terminal() || o.key.partition != win.key.partition ||
			o.key.tenantID != win.key.tenantID || o.key.modelVersionID != win.key.modelVersionID ||
			o.key.start >= win.key.start {
			continue
		}
		if earliest == nil || o.key.start < earliest.key.start {
			earliest = o
		}
	}
	return earliest
}

// publishAndFinish publishes a persisted window and only then makes it
// terminal with state s. rows are the committed rows, or nil to read them
// back from TimescaleDB (already-persisted windows). It returns an error
// only for a permanent publication failure (fatal).
func (w *worker) publishAndFinish(ctx context.Context, win *window, rows []metricRow, s windowState, msg, event string, extra ...any) error {
	if w.publisher == nil {
		w.terminal(win, s, slog.LevelInfo, msg, event, extra...)
		return nil
	}
	if e := w.earlierUnfinished(win); e != nil {
		// Retried when the earlier window can next make progress.
		win.nextAttempt = w.now()
		if e.nextAttempt.After(win.nextAttempt) {
			win.nextAttempt = e.nextAttempt
		}
		attrs := append([]any{"event", "publication_deferred"}, w.windowAttrs(win)...)
		w.log.Info("window publication deferred until an earlier window of the model version finishes",
			append(attrs, "earlier_window_start", e.startTime().Format(time.RFC3339))...)
		return nil
	}
	tenant, version, start := win.key.tenantID, win.key.modelVersionID, win.startTime()
	end := win.endTime()
	if rows == nil {
		stored, storedEnd, err := w.metrics.ReadWindow(ctx, tenant, version, start)
		if err != nil {
			w.transientDB(win, "metrics_read_back", err)
			return nil
		}
		if len(stored) == 0 {
			// The window exists (R2) but has no stream rows left to read.
			w.terminal(win, s, slog.LevelWarn, msg, event, append(extra, "published_chunks", 0, "reason", "no_rows_read_back")...)
			return nil
		}
		rows, end = stored, storedEnd
	}
	recs, err := buildWindowRecords(tenant, version, start, end, win.firstTraceID, rows)
	if err != nil {
		// Cannot happen with rows from one drift_metrics window (unique
		// key); never drop the window silently — stop like any other
		// permanent publication failure.
		err = fmt.Errorf("%w: %w", errPublishPermanent, err)
		w.publishFatal = err
		return err
	}
	if err := w.publisher.Publish(ctx, recs); err != nil {
		if errors.Is(err, errPublishPermanent) {
			w.publishFatal = err
			attrs := append([]any{"event", "publication_failed_permanent"}, w.windowAttrs(win)...)
			w.log.Error("window publication failed permanently; worker stopping", append(attrs, "error", err.Error())...)
			return err
		}
		w.transientDB(win, "publish", err)
		return nil
	}
	w.terminal(win, s, slog.LevelInfo, msg, event, append(extra, "published_chunks", len(recs))...)
	return nil
}
