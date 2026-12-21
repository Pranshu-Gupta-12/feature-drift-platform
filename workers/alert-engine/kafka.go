package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
)

// newConsumerClient is the evaluator's consumer-group client: manual
// commits only, rebalances only between polls, a new group starts at the
// earliest offset. The engine never creates drift.metrics.computed (the
// stream worker does).
func newConsumerClient(cfg config, extra ...kgo.Opt) (*kgo.Client, error) {
	opts := []kgo.Opt{
		kgo.SeedBrokers(cfg.KafkaBootstrapServers...),
		kgo.ConsumerGroup(ConsumerGroup),
		kgo.ConsumeTopics(MeasurementsTopic),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		// Bounded fetch buffers (records are at most 1 MiB each).
		kgo.FetchMaxBytes(16 << 20),
		kgo.FetchMaxPartitionBytes(2 << 20),
	}
	cl, err := kgo.NewClient(append(opts, extra...)...)
	if err != nil {
		return nil, fmt.Errorf("alert-engine: create consumer client: %w", err)
	}
	return cl, nil
}

// newProducerClient is the relay's client: acks from every in-sync
// replica, no idempotent producer (so the delivery timeout is honored, as
// in ingestion-service and audit-service), murmur2 key partitioning.
func newProducerClient(cfg config, extra ...kgo.Opt) (*kgo.Client, error) {
	opts := []kgo.Opt{
		kgo.SeedBrokers(cfg.KafkaBootstrapServers...),
		kgo.DefaultProduceTopic(AlertsTopic),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.DisableIdempotentWrite(),
		kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)),
		kgo.ProducerLinger(0),
		kgo.RecordDeliveryTimeout(cfg.KafkaOperationTimeout),
	}
	cl, err := kgo.NewClient(append(opts, extra...)...)
	if err != nil {
		return nil, fmt.Errorf("alert-engine: create producer client: %w", err)
	}
	return cl, nil
}

// ensureTopic creates topic if it is missing and leaves an existing topic
// untouched (never deleted, recreated or reconfigured).
func ensureTopic(ctx context.Context, cl *kgo.Client, topic string, partitions int32, rf int16) (bool, error) {
	resp, err := kadm.NewClient(cl).CreateTopic(ctx, partitions, rf, nil, topic)
	if err == nil {
		err = resp.Err
	}
	if err != nil {
		if errors.Is(err, kerr.TopicAlreadyExists) {
			return false, nil
		}
		return false, fmt.Errorf("ensure topic %q: %w", topic, err)
	}
	return true, nil
}

// permanentProduceErrors are broker rejections of one record that a retry
// cannot fix; the outbox row is quarantined. Everything else (outages,
// leadership changes, authorization) is transient for the row.
var permanentProduceErrors = []error{kerr.MessageTooLarge, kerr.RecordListTooLarge, kerr.InvalidRecord, kerr.CorruptMessage}

func isPermanentProduceError(err error) bool {
	for _, p := range permanentProduceErrors {
		if errors.Is(err, p) {
			return true
		}
	}
	return false
}

// kgoProducer adapts *kgo.Client to producer.
type kgoProducer struct{ cl *kgo.Client }

func (p kgoProducer) Produce(ctx context.Context, rec *kgo.Record) error {
	return p.cl.ProduceSync(ctx, rec).FirstErr()
}
