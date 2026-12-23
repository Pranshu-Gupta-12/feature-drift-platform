package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
)

// PredictionsRawTopic is the EDD §17.2 topic this service produces to.
const PredictionsRawTopic = "predictions.raw"

// kafkaConfig is read from the environment. KAFKA_BOOTSTRAP_SERVERS is
// a comma-separated list; the default (localhost:9092) is the host-side
// address of tools/local-dev-stack's broker. Inside the compose network
// set KAFKA_BOOTSTRAP_SERVERS=kafka:9092.
type kafkaConfig struct {
	BootstrapServers  []string
	Topic             string
	Partitions        int32
	ReplicationFactor int16
	DeliveryTimeout   time.Duration
	// Task 27: ground_truth.raw, created like predictions.raw.
	LabelTopic             string
	LabelPartitions        int32
	LabelReplicationFactor int16
}

func kafkaConfigFromEnv() (kafkaConfig, error) {
	partitions, err := getEnvInt("KAFKA_PREDICTIONS_RAW_PARTITIONS", 6)
	if err != nil {
		return kafkaConfig{}, err
	}
	rf, err := getEnvInt("KAFKA_PREDICTIONS_RAW_REPLICATION_FACTOR", 1)
	if err != nil {
		return kafkaConfig{}, err
	}
	timeout, err := getEnvDuration("KAFKA_DELIVERY_TIMEOUT", 10*time.Second)
	if err != nil {
		return kafkaConfig{}, err
	}
	if partitions < 1 || rf < 1 {
		return kafkaConfig{}, errors.New("KAFKA_PREDICTIONS_RAW_PARTITIONS and KAFKA_PREDICTIONS_RAW_REPLICATION_FACTOR must be >= 1")
	}
	labelPartitions, err := getEnvInt("KAFKA_GROUND_TRUTH_RAW_PARTITIONS", 6)
	if err != nil {
		return kafkaConfig{}, err
	}
	labelRF, err := getEnvInt("KAFKA_GROUND_TRUTH_RAW_REPLICATION_FACTOR", 1)
	if err != nil {
		return kafkaConfig{}, err
	}
	if labelPartitions < 1 || labelRF < 1 {
		return kafkaConfig{}, errors.New("KAFKA_GROUND_TRUTH_RAW_PARTITIONS and KAFKA_GROUND_TRUTH_RAW_REPLICATION_FACTOR must be >= 1")
	}
	var brokers []string
	for _, b := range strings.Split(getEnvDefault("KAFKA_BOOTSTRAP_SERVERS", "localhost:9092"), ",") {
		if b = strings.TrimSpace(b); b != "" {
			brokers = append(brokers, b)
		}
	}
	if len(brokers) == 0 {
		return kafkaConfig{}, errors.New("KAFKA_BOOTSTRAP_SERVERS is empty")
	}
	return kafkaConfig{
		BootstrapServers:  brokers,
		Topic:             PredictionsRawTopic,
		Partitions:        int32(partitions),
		ReplicationFactor: int16(rf),
		DeliveryTimeout:   timeout,

		LabelTopic:             GroundTruthRawTopic,
		LabelPartitions:        int32(labelPartitions),
		LabelReplicationFactor: int16(labelRF),
	}, nil
}

// newKafkaClient builds a franz-go producer client configured for
// durable, bounded acknowledgement:
//
//   - RequiredAcks(AllISRAcks): the broker acks only once the record is
//     replicated to all in-sync replicas (acks=all).
//   - RecordDeliveryTimeout: a produce that cannot be acknowledged in
//     time FAILS, so a broker outage becomes an HTTP 503 rather than a
//     hung request.
//   - DisableIdempotentWrite: required for the timeout above to be
//     enforced unconditionally. With franz-go's default idempotent
//     producer the delivery timeout is skipped whenever failing a
//     record could break sequence numbers — e.g. a connection lost
//     mid-request — and the produce then retries indefinitely (found by
//     this service's integration test: a Kafka outage hung handlers).
//     Trade-off: a retry after a lost ack can duplicate a record
//     (at-least-once). Task 12 explicitly permits Kafka-level retries
//     and has no application-level deduplication.
//   - MaxProduceRequestsInflightPerBroker(1): with idempotency off, this
//     keeps retries from reordering records within a partition, which
//     preserves EDD §17.2's per-(tenant, model) ordering guarantee.
//   - StickyKeyPartitioner(nil): keyed records are hashed with murmur2
//     (Java-client compatible), so a given partition key always lands
//     on the same partition.
func newKafkaClient(cfg kafkaConfig, extra ...kgo.Opt) (*kgo.Client, error) {
	opts := []kgo.Opt{
		kgo.SeedBrokers(cfg.BootstrapServers...),
		kgo.DefaultProduceTopic(cfg.Topic),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.RecordDeliveryTimeout(cfg.DeliveryTimeout),
		kgo.DisableIdempotentWrite(),
		kgo.MaxProduceRequestsInflightPerBroker(1),
		kgo.ProducerLinger(0),
		kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)),
	}
	// AllowAutoTopicCreation is deliberately NOT set: topic creation is
	// owned by ensureTopic, never broker defaults on first produce.
	opts = append(opts, extra...)
	client, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("ingestion-service: create kafka client: %w", err)
	}
	return client, nil
}

// ensureTopic idempotently guarantees the topic exists. No other
// component in the repo currently owns creation of predictions.raw, so
// the producer does it at startup. If the topic already exists it is
// left untouched — never deleted, recreated, or reconfigured — so
// existing messages are preserved.
func ensureTopic(ctx context.Context, client *kgo.Client, topic string, partitions int32, replicationFactor int16) (created bool, err error) {
	adm := kadm.NewClient(client)
	resp, err := adm.CreateTopic(ctx, partitions, replicationFactor, nil, topic)
	if err != nil {
		if errors.Is(err, kerr.TopicAlreadyExists) {
			return false, nil
		}
		return false, fmt.Errorf("ingestion-service: ensure topic %q: %w", topic, err)
	}
	if resp.Err != nil {
		if errors.Is(resp.Err, kerr.TopicAlreadyExists) {
			return false, nil
		}
		return false, fmt.Errorf("ingestion-service: ensure topic %q: %w", topic, resp.Err)
	}
	return true, nil
}

// EventPublisher publishes one serialized event and returns only after
// the broker has durably acknowledged it (or returns an error).
type EventPublisher interface {
	Publish(ctx context.Context, key, value []byte, headers map[string]string) error
}

type kafkaPublisher struct {
	client *kgo.Client
	topic  string
}

func newKafkaPublisher(client *kgo.Client, topic string) *kafkaPublisher {
	return &kafkaPublisher{client: client, topic: topic}
}

// Publish uses ProduceSync, which blocks until the broker response for
// this record arrives (acks=all, see newKafkaClient) — the handler only
// writes 202 after this returns nil.
func (p *kafkaPublisher) Publish(ctx context.Context, key, value []byte, headers map[string]string) error {
	rec := &kgo.Record{Topic: p.topic, Key: key, Value: value}
	for _, k := range sortedKeys(headers) {
		rec.Headers = append(rec.Headers, kgo.RecordHeader{Key: k, Value: []byte(headers[k])})
	}
	if err := p.client.ProduceSync(ctx, rec).FirstErr(); err != nil {
		return fmt.Errorf("ingestion-service: produce to %s: %w", p.topic, err)
	}
	return nil
}

// PublishBlock publishes values in order under one key and returns after
// the broker acknowledged all of them (Task 38). On an error some may have
// been written; the caller sends the whole block again.
func (p *kafkaPublisher) PublishBlock(ctx context.Context, key []byte, values [][]byte, headers map[string]string) error {
	recs := make([]*kgo.Record, len(values))
	for i, v := range values {
		recs[i] = &kgo.Record{Topic: p.topic, Key: key, Value: v}
		for _, k := range sortedKeys(headers) {
			recs[i].Headers = append(recs[i].Headers, kgo.RecordHeader{Key: k, Value: []byte(headers[k])})
		}
	}
	if err := p.client.ProduceSync(ctx, recs...).FirstErr(); err != nil {
		return fmt.Errorf("ingestion-service: produce %d records to %s: %w", len(recs), p.topic, err)
	}
	return nil
}
