package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
)

// Publisher publishes one record and returns only after the broker has
// acknowledged it (acks=all) or with an error.
type Publisher interface {
	Publish(ctx context.Context, key, value []byte, headers map[string]string) error
}

// newProducerClient mirrors apps/ingestion-service's producer settings:
// acks=all, a bounded delivery timeout (idempotence disabled so the
// timeout is always enforced), one in-flight request per broker, and the
// murmur2 key partitioner. A duplicate after a lost ack is harmless here:
// the sink stores each event_id once (G-3).
func newProducerClient(cfg config, extra ...kgo.Opt) (*kgo.Client, error) {
	opts := []kgo.Opt{
		kgo.SeedBrokers(cfg.KafkaBootstrapServers...),
		kgo.DefaultProduceTopic(cfg.Topic),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.RecordDeliveryTimeout(cfg.DeliveryTimeout),
		kgo.DisableIdempotentWrite(),
		kgo.MaxProduceRequestsInflightPerBroker(1),
		kgo.ProducerLinger(0),
		kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)),
	}
	opts = append(opts, extra...)
	cl, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("create kafka producer: %w", err)
	}
	return cl, nil
}

type kafkaPublisher struct {
	client *kgo.Client
	topic  string
}

func (p *kafkaPublisher) Publish(ctx context.Context, key, value []byte, headers map[string]string) error {
	rec := &kgo.Record{Topic: p.topic, Key: key, Value: value}
	for _, k := range sortedKeys(headers) {
		rec.Headers = append(rec.Headers, kgo.RecordHeader{Key: k, Value: []byte(headers[k])})
	}
	if err := p.client.ProduceSync(ctx, rec).FirstErr(); err != nil {
		return fmt.Errorf("produce: %w", err)
	}
	return nil
}

// ensureTopic creates the topic if it is missing and leaves an existing
// topic untouched (never deleted, recreated or reconfigured).
func ensureTopic(ctx context.Context, client *kgo.Client, topic string, partitions int32, rf int16) (bool, error) {
	resp, err := kadm.NewClient(client).CreateTopic(ctx, partitions, rf, nil, topic)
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

// newConsumerClient builds the sink's consumer-group client: manual
// commits only, rebalances processed only between polls, and a new group
// starts from the earliest offset so no event published before the
// sink's first start is skipped.
func newConsumerClient(cfg config, extra ...kgo.Opt) (*kgo.Client, error) {
	opts := []kgo.Opt{
		kgo.SeedBrokers(cfg.KafkaBootstrapServers...),
		kgo.ConsumerGroup(ConsumerGroup),
		kgo.ConsumeTopics(cfg.Topic),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
	}
	opts = append(opts, extra...)
	cl, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("create kafka consumer: %w", err)
	}
	return cl, nil
}
