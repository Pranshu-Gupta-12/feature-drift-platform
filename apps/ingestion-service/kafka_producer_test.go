package main

import (
	"context"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/feature-drift-platform/apps/ingestion-service/gen/eventsv1"
)

// These tests run the real franz-go producer and admin code against
// kfake, franz-go's in-process implementation of the Kafka wire
// protocol (a real TCP listener speaking Kafka; not a mock of our
// interfaces). It is not a substitute for a real Apache Kafka broker.

func newFakeCluster(t *testing.T, opts ...kfake.Opt) *kfake.Cluster {
	t.Helper()
	c, err := kfake.NewCluster(append([]kfake.Opt{kfake.NumBrokers(1)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func testKafkaCfg(c *kfake.Cluster) kafkaConfig {
	return kafkaConfig{BootstrapServers: c.ListenAddrs(), Topic: PredictionsRawTopic, Partitions: 6, ReplicationFactor: 1, DeliveryTimeout: 2 * time.Second}
}

func consumeAll(t *testing.T, addrs []string, want int) []*kgo.Record {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(addrs...), kgo.ConsumeTopics(PredictionsRawTopic), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out []*kgo.Record
	for len(out) < want {
		fs := cl.PollFetches(ctx)
		if ctx.Err() != nil {
			t.Fatalf("consumed %d/%d records before timeout", len(out), want)
		}
		fs.EachRecord(func(r *kgo.Record) { out = append(out, r) })
	}
	return out
}

func TestKafka_EnsureTopicCreatesThenLeavesExistingUntouched(t *testing.T) {
	c := newFakeCluster(t)
	cfg := testKafkaCfg(c)
	cl, err := newKafkaClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	ctx := context.Background()

	created, err := ensureTopic(ctx, cl, cfg.Topic, cfg.Partitions, cfg.ReplicationFactor)
	if err != nil || !created {
		t.Fatalf("first ensure: created=%v err=%v", created, err)
	}
	details, err := kadm.NewClient(cl).ListTopics(ctx, cfg.Topic)
	if err != nil || len(details[cfg.Topic].Partitions) != 6 {
		t.Fatalf("topic details = %+v, err=%v", details, err)
	}

	// Put a message in, then ensure again with a different partition
	// count: the existing topic and its data must be left untouched.
	if err := newKafkaPublisher(cl, cfg.Topic).Publish(ctx, []byte("k"), []byte("v1"), nil); err != nil {
		t.Fatal(err)
	}
	created, err = ensureTopic(ctx, cl, cfg.Topic, 12, 1)
	if err != nil || created {
		t.Fatalf("second ensure: created=%v err=%v (want existing topic handled as success)", created, err)
	}
	details, _ = kadm.NewClient(cl).ListTopics(ctx, cfg.Topic)
	if len(details[cfg.Topic].Partitions) != 6 {
		t.Fatal("existing topic was modified")
	}
	if recs := consumeAll(t, cfg.BootstrapServers, 1); string(recs[0].Value) != "v1" {
		t.Fatal("existing message lost")
	}
}

func TestKafka_SuccessfulProduceTopicKeyAndReadback(t *testing.T) {
	c := newFakeCluster(t)
	cfg := testKafkaCfg(c)
	cl, err := newKafkaClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	ctx := context.Background()
	if _, err := ensureTopic(ctx, cl, cfg.Topic, cfg.Partitions, cfg.ReplicationFactor); err != nil {
		t.Fatal(err)
	}

	pub := newKafkaPublisher(cl, cfg.Topic)
	req := decodeOK(t, validBody(modelA, versionA))
	ev := buildPredictionEvent("evt-kafka", tenantA, "trace", time.Now().UTC(), req)
	payload, _ := proto.Marshal(ev)
	key := partitionKey(tenantA, modelA)
	if err := pub.Publish(ctx, key, payload, map[string]string{"trace_id": "trace"}); err != nil {
		t.Fatal(err)
	}
	// Same tenant+model, different version → same key → same partition.
	req2 := decodeOK(t, validBody(modelA, versionB))
	payload2, _ := proto.Marshal(buildPredictionEvent("evt-2", tenantA, "trace", time.Now().UTC(), req2))
	if err := pub.Publish(ctx, partitionKey(tenantA, req2.ModelID), payload2, nil); err != nil {
		t.Fatal(err)
	}

	recs := consumeAll(t, cfg.BootstrapServers, 2)
	for _, r := range recs {
		if r.Topic != PredictionsRawTopic {
			t.Fatalf("topic = %q", r.Topic)
		}
		if string(r.Key) != string(key) {
			t.Fatalf("key = %q, want hash(tenant, model)", r.Key)
		}
	}
	if recs[0].Partition != recs[1].Partition {
		t.Fatalf("same (tenant, model) landed on partitions %d and %d", recs[0].Partition, recs[1].Partition)
	}
	var got eventsv1.PredictionEvent
	if err := proto.Unmarshal(recs[0].Value, &got); err != nil {
		t.Fatal(err)
	}
	if got.GetMetadata().GetEventId() != "evt-kafka" || got.GetMetadata().GetTenantId() != tenantA {
		t.Fatalf("readback metadata = %+v", got.GetMetadata())
	}
	if len(recs[0].Headers) != 1 || recs[0].Headers[0].Key != "trace_id" {
		t.Fatalf("headers = %+v", recs[0].Headers)
	}
}

func TestKafka_ProducerFailureReturnsError(t *testing.T) {
	c := newFakeCluster(t)
	cfg := testKafkaCfg(c)
	cl, err := newKafkaClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	if _, err := ensureTopic(context.Background(), cl, cfg.Topic, 1, 1); err != nil {
		t.Fatal(err)
	}
	// Warm the client first: a client with established connections and
	// produce state is the case that previously retried forever.
	if err := newKafkaPublisher(cl, cfg.Topic).Publish(context.Background(), []byte("k"), []byte("warm"), nil); err != nil {
		t.Fatal(err)
	}
	c.Close() // broker gone
	start := time.Now()
	err = newKafkaPublisher(cl, cfg.Topic).Publish(context.Background(), []byte("k"), []byte("v"), nil)
	if err == nil {
		t.Fatal("expected produce error with broker down")
	}
	if time.Since(start) > 15*time.Second {
		t.Fatal("produce failure was not bounded by the delivery timeout")
	}
}

func TestKafka_NoAutoCreateOnProduce(t *testing.T) {
	c := newFakeCluster(t, kfake.AllowAutoTopicCreation())
	cfg := testKafkaCfg(c)
	cfg.DeliveryTimeout = time.Second
	cl, err := newKafkaClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	if err := newKafkaPublisher(cl, cfg.Topic).Publish(context.Background(), []byte("k"), []byte("v"), nil); err == nil {
		t.Fatal("producer must not auto-create predictions.raw; ensureTopic owns creation")
	}
}

func TestKafka_ConfigFromEnv(t *testing.T) {
	t.Setenv("KAFKA_BOOTSTRAP_SERVERS", "kafka:9092, other:9092")
	cfg, err := kafkaConfigFromEnv()
	if err != nil || len(cfg.BootstrapServers) != 2 || cfg.BootstrapServers[0] != "kafka:9092" || cfg.Topic != "predictions.raw" {
		t.Fatalf("cfg = %+v, err = %v", cfg, err)
	}
	t.Setenv("KAFKA_BOOTSTRAP_SERVERS", "")
	cfg, _ = kafkaConfigFromEnv()
	if cfg.BootstrapServers[0] != "localhost:9092" {
		t.Fatalf("default bootstrap = %v", cfg.BootstrapServers)
	}
	t.Setenv("KAFKA_PREDICTIONS_RAW_PARTITIONS", "0")
	if _, err := kafkaConfigFromEnv(); err == nil {
		t.Fatal("expected error for 0 partitions")
	}
}
