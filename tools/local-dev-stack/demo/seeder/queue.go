package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/feature-drift-platform/tools/local-dev-stack/demo/seeder/gen/eventsv1"
)

const (
	predictionsTopic = "predictions.raw"
	archiveGroup     = "archive" // the archival worker's consumer group
	topicPartitions  = 6         // every service's own default

	writeChunk = 1000
)

// topics are the ones the platform's consumers read. Each is normally made
// by the service that writes it; the demo makes them first so that no consumer
// starts before its topic exists. Services leave an existing topic unchanged.
var topics = []string{predictionsTopic, "ground_truth.raw", "drift.metrics.computed", "alerts.triggered", "notifications.dispatch", "audit.events"}

func newQueue(brokers []string, opts ...kgo.Opt) (*kgo.Client, error) {
	return kgo.NewClient(append([]kgo.Opt{
		kgo.SeedBrokers(brokers...),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)), // as the ingestion service
		kgo.RecordDeliveryTimeout(time.Minute),
	}, opts...)...)
}

func makeTopics(ctx context.Context, cl *kgo.Client) error {
	return until(ctx, 3*time.Minute, "the queue", func(ctx context.Context) error {
		made, err := kadm.NewClient(cl).CreateTopics(ctx, topicPartitions, 1, nil, topics...)
		if err != nil {
			return err
		}
		for _, t := range topics {
			if r := made[t]; r.Err != nil && !errors.Is(r.Err, kerr.TopicAlreadyExists) {
				return fmt.Errorf("make topic %s: %w", t, r.Err)
			}
		}
		return nil
	})
}

// position is a place in predictions.raw.
type position struct {
	Partition int32 `json:"partition"`
	Offset    int64 `json:"offset"`
}

// write puts n sample predictions of one model into the queue in order and
// returns the last one's place.
func write(ctx context.Context, cl *kgo.Client, kind, modelID string, n int, row func(int) *eventsv1.PredictionEvent) (position, error) {
	var last position
	key, trace := partitionKey(modelID), []kgo.RecordHeader{{Key: "trace_id", Value: []byte(traceID(kind))}}
	for from := 0; from < n; from += writeChunk {
		recs := make([]*kgo.Record, min(writeChunk, n-from))
		for i := range recs {
			b, err := proto.Marshal(row(from + i))
			if err != nil {
				return last, err
			}
			recs[i] = &kgo.Record{Topic: predictionsTopic, Key: key, Value: b, Headers: trace}
		}
		if err := cl.ProduceSync(ctx, recs...).FirstErr(); err != nil {
			return last, fmt.Errorf("write sample predictions: %w", err)
		}
		last = position{Partition: recs[len(recs)-1].Partition, Offset: recs[len(recs)-1].Offset}
	}
	return last, nil
}

// waitArchived returns once the archival worker has saved everything up to p.
func waitArchived(ctx context.Context, cl *kgo.Client, p position) error {
	return until(ctx, 10*time.Minute, "the archive to hold the sample predictions", func(ctx context.Context) error {
		got, err := kadm.NewClient(cl).FetchOffsets(ctx, archiveGroup)
		if err != nil {
			return err
		}
		o, ok := got.Lookup(predictionsTopic, p.Partition)
		if !ok || o.At <= p.Offset {
			return errors.New("not saved yet")
		}
		return nil
	})
}

// until repeats f every two seconds until it succeeds or limit has passed.
func until(ctx context.Context, limit time.Duration, what string, f func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for told := time.Now(); ; {
		try, stop := context.WithTimeout(ctx, 20*time.Second)
		err := f(try)
		stop()
		if err == nil {
			return nil
		}
		if time.Since(told) > 30*time.Second {
			log.Printf("still waiting for %s: %v", what, err)
			told = time.Now()
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("gave up waiting for %s: %w", what, err)
		case <-time.After(2 * time.Second):
		}
	}
}
