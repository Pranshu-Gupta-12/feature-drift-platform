package main

import (
	"context"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/feature-drift-platform/tools/local-dev-stack/demo/seeder/gen/eventsv1"
)

func fakeQueue(t *testing.T) (context.Context, *kgo.Client, []string) {
	t.Helper()
	k, err := kfake.NewCluster(kfake.NumBrokers(1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(k.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	t.Cleanup(cancel)
	cl, err := newQueue(k.ListenAddrs())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cl.Close)
	for i := 0; i < 2; i++ { // the second time everything exists
		if err := makeTopics(ctx, cl); err != nil {
			t.Fatalf("make topics, time %d: %v", i+1, err)
		}
	}
	return ctx, cl, k.ListenAddrs()
}

func TestQueue_TopicsAreMadeOnce(t *testing.T) {
	ctx, cl, _ := fakeQueue(t)
	got, err := kadm.NewClient(cl).ListTopics(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range topics {
		if n := len(got[name].Partitions); n != topicPartitions {
			t.Errorf("%s has %d partitions, want %d", name, n, topicPartitions)
		}
	}
}

func TestQueue_WritesInOrderToOnePartition(t *testing.T) {
	ctx, cl, brokers := fakeQueue(t)
	s := normalData(noon)[:writeChunk+500]
	last, err := write(ctx, cl, stepNormal, modelID, len(s), func(i int) *eventsv1.PredictionEvent {
		return event(stepNormal, i, s[i].At, modelID, versionID, s[i].example())
	})
	if err != nil {
		t.Fatal(err)
	}
	if last.Offset != int64(len(s)-1) {
		t.Errorf("the last prediction is at %d, want %d: more than one partition was used", last.Offset, len(s)-1)
	}
	in, err := newQueue(brokers, kgo.ConsumeTopics(predictionsTopic), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	n := 0
	for n < len(s) {
		f := in.PollFetches(ctx)
		if err := f.Err(); err != nil {
			t.Fatalf("after %d predictions: %v", n, err)
		}
		f.EachRecord(func(r *kgo.Record) {
			var e eventsv1.PredictionEvent
			if err := proto.Unmarshal(r.Value, &e); err != nil {
				t.Fatal(err)
			}
			if e.Metadata.EventId != eventUUID(stepNormal, n) || !e.Metadata.OccurredAt.AsTime().Equal(s[n].At) ||
				e.Metadata.TenantId != tenantID || e.ModelVersionId != versionID || r.Partition != last.Partition {
				t.Fatalf("record %d is not sample prediction %d", r.Offset, n)
			}
			n++
		})
	}
}

func TestQueue_ArchivedMeansPastTheLastOne(t *testing.T) {
	ctx, cl, _ := fakeQueue(t)
	commit := func(at int64) {
		t.Helper()
		var o kadm.Offsets
		o.Add(kadm.Offset{Topic: predictionsTopic, Partition: 2, At: at, LeaderEpoch: -1})
		if err := kadm.NewClient(cl).CommitAllOffsets(ctx, archiveGroup, o); err != nil {
			t.Fatal(err)
		}
	}
	p := position{Partition: 2, Offset: 41}
	commit(41) // the next one to read is the last one: not saved
	short, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	if waitArchived(short, cl, p) == nil {
		t.Fatal("counted as archived although the last prediction was not")
	}
	commit(42)
	if err := waitArchived(ctx, cl, p); err != nil {
		t.Fatal(err)
	}
}
