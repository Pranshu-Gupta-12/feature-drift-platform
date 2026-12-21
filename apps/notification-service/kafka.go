package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
)

// newRouterClient is the router's consumer-group client: manual commits
// only, rebalances only between polls, a new group starts at the earliest
// offset. The router never creates alerts.triggered (Task 19 owns it).
func newRouterClient(cfg config, extra ...kgo.Opt) (*kgo.Client, error) {
	opts := []kgo.Opt{
		kgo.SeedBrokers(cfg.KafkaBootstrapServers...),
		kgo.ConsumerGroup(RouterGroup),
		kgo.ConsumeTopics(AlertsTopic),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.FetchMaxBytes(16 << 20),
		kgo.FetchMaxPartitionBytes(2 << 20),
	}
	cl, err := kgo.NewClient(append(opts, extra...)...)
	if err != nil {
		return nil, fmt.Errorf("notification-service: create router client: %w", err)
	}
	return cl, nil
}

// newProducerClient is the relay's client: acks from every in-sync
// replica (acks=all), no idempotent producer (so the delivery timeout is
// honoured, as in the Task 19 relay), key-hash partitioning.
func newProducerClient(cfg config, extra ...kgo.Opt) (*kgo.Client, error) {
	opts := []kgo.Opt{
		kgo.SeedBrokers(cfg.KafkaBootstrapServers...),
		kgo.DefaultProduceTopic(DispatchTopic),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.DisableIdempotentWrite(),
		kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)),
		kgo.ProducerLinger(0),
		kgo.RecordDeliveryTimeout(cfg.KafkaOperationTimeout),
	}
	cl, err := kgo.NewClient(append(opts, extra...)...)
	if err != nil {
		return nil, fmt.Errorf("notification-service: create producer client: %w", err)
	}
	return cl, nil
}

// ensureDispatchTopic creates notifications.dispatch only if it is missing
// (OD-15). An existing topic is never altered, deleted or recreated; a
// configuration that differs from the settings is logged as
// topic_config_mismatch.
func ensureDispatchTopic(ctx context.Context, cl *kgo.Client, log *slog.Logger, partitions int32, rf int16) (bool, error) {
	adm := kadm.NewClient(cl)
	resp, err := adm.CreateTopic(ctx, partitions, rf, nil, DispatchTopic)
	if err == nil {
		err = resp.Err
	}
	if err == nil {
		log.Info("dispatch topic created", "event", "topic_created", "topic", DispatchTopic, "partitions", partitions, "replication_factor", rf)
		return true, nil
	}
	if !errors.Is(err, kerr.TopicAlreadyExists) {
		return false, fmt.Errorf("ensure topic %q: %s", DispatchTopic, errorClass(err))
	}
	td, err := adm.ListTopics(ctx, DispatchTopic)
	if err != nil {
		return false, fmt.Errorf("describe topic %q: %s", DispatchTopic, errorClass(err))
	}
	d, ok := td[DispatchTopic]
	if !ok || d.Err != nil {
		return false, fmt.Errorf("describe topic %q: not found after creation conflict", DispatchTopic)
	}
	gotRF := 0
	for _, p := range d.Partitions {
		gotRF = len(p.Replicas)
		break
	}
	if int32(len(d.Partitions)) != partitions || gotRF != int(rf) {
		log.Warn("existing dispatch topic differs from the configured settings; it is not altered", "event", "topic_config_mismatch",
			"topic", DispatchTopic, "partitions", len(d.Partitions), "configured_partitions", partitions,
			"replication_factor", gotRF, "configured_replication_factor", rf)
	}
	return false, nil
}

// permanentProduceErrors are broker rejections of one record that a retry
// cannot fix; everything else is transient for the row.
var permanentProduceErrors = []error{kerr.MessageTooLarge, kerr.RecordListTooLarge, kerr.InvalidRecord, kerr.CorruptMessage}

func isPermanentProduceError(err error) bool {
	for _, p := range permanentProduceErrors {
		if errors.Is(err, p) {
			return true
		}
	}
	return false
}

type producer interface {
	Produce(ctx context.Context, rec *kgo.Record) error
}

type kgoProducer struct{ cl *kgo.Client }

func (p kgoProducer) Produce(ctx context.Context, rec *kgo.Record) error {
	return p.cl.ProduceSync(ctx, rec).FirstErr()
}

// pollClient is the subset of *kgo.Client the consumer loop uses.
type pollClient interface {
	PollRecords(ctx context.Context, maxPollRecords int) kgo.Fetches
	CommitRecords(ctx context.Context, rs ...*kgo.Record) error
	AllowRebalance()
}

// errStopping: the context was canceled while a record was being retried;
// the record is not done and its offset is not committed.
var errStopping = errors.New("notification-service: stopping")

// consume polls until ctx is canceled. handle makes a record done (its
// database work committed, it was a no-op, or it was durably quarantined)
// or returns errStopping. Offsets are committed only for done records,
// after their database commit.
func consume(ctx context.Context, cl pollClient, log *slog.Logger, maxPoll int, commitTimeoutFn func() (context.Context, context.CancelFunc),
	handle func(ctx context.Context, r *kgo.Record) error) error {
	for {
		if ctx.Err() != nil {
			return nil
		}
		fetches := cl.PollRecords(ctx, maxPoll)
		if fetches.IsClientClosed() {
			return nil
		}
		fetches.EachError(func(topic string, p int32, err error) {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				log.Warn("fetch error", "event", "transient_failure", "stage", "fetch", "topic", topic, "partition", p, "error", errorClass(err))
			}
		})
		var done []*kgo.Record
		var stop bool
		fetches.EachRecord(func(r *kgo.Record) {
			if stop {
				return
			}
			if err := handle(ctx, r); err != nil {
				stop = true
				return
			}
			done = append(done, r)
		})
		if len(done) > 0 {
			cctx, cancel := commitTimeoutFn()
			if err := cl.CommitRecords(cctx, done...); err != nil {
				log.Warn("offset commit failed; records will be redelivered", "event", "commit_failed", "error", errorClass(err))
			}
			cancel()
		}
		cl.AllowRebalance()
		if stop {
			return nil
		}
	}
}

func recordAttrs(r *kgo.Record) []any {
	return []any{"topic", r.Topic, "partition", r.Partition, "offset", r.Offset}
}
