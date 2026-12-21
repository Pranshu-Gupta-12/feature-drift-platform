package main

// kfake harness (in-process Kafka; NOT a real broker — NS-82/NS-83 need
// the external kit).

import (
	"context"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
)

type kafkaEnv struct {
	cluster *kfake.Cluster
	addrs   []string
}

func newKafka(t *testing.T) *kafkaEnv {
	t.Helper()
	c, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(3, DispatchTopic))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return &kafkaEnv{cluster: c, addrs: c.ListenAddrs()}
}

func (k *kafkaEnv) client(t *testing.T, opts ...kgo.Opt) *kgo.Client {
	t.Helper()
	cl, err := kgo.NewClient(append([]kgo.Opt{kgo.SeedBrokers(k.addrs...)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cl.Close)
	return cl
}

func (k *kafkaEnv) produce(t *testing.T, recs ...*kgo.Record) {
	t.Helper()
	cl := k.client(t, kgo.DefaultProduceTopic(DispatchTopic), kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)))
	for _, r := range recs {
		if err := cl.ProduceSync(context.Background(), r).FirstErr(); err != nil {
			t.Fatal(err)
		}
	}
}

func (k *kafkaEnv) allCommitted(t *testing.T) bool {
	t.Helper()
	adm := kadm.NewClient(k.client(t))
	committed := map[int32]int64{}
	if resp, err := adm.FetchOffsets(context.Background(), ConsumerGroup); err == nil {
		resp.Each(func(o kadm.OffsetResponse) {
			if o.Topic == DispatchTopic && o.Err == nil {
				committed[o.Partition] = o.At
			}
		})
	}
	ends, err := adm.ListEndOffsets(context.Background(), DispatchTopic)
	if err != nil {
		return false
	}
	ok := true
	ends.Each(func(o kadm.ListedOffset) {
		if o.Offset > 0 && committed[o.Partition] != o.Offset {
			ok = false
		}
	})
	return ok
}

type running struct {
	cancel context.CancelFunc
	done   chan error
}

func (r *running) stop(t *testing.T) error {
	t.Helper()
	if r.cancel == nil {
		return nil
	}
	r.cancel()
	r.cancel = nil
	select {
	case err := <-r.done:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("worker did not stop")
	}
	return nil
}

func (k *kafkaEnv) startWorker(t *testing.T, w *worker) *running {
	t.Helper()
	cl, err := newConsumerClient(config{KafkaBootstrapServers: k.addrs}, kgo.FetchMaxWait(100*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &running{cancel: cancel, done: make(chan error, 1)}
	go func() {
		err := w.run(ctx, cl)
		cl.Close()
		r.done <- err
	}()
	t.Cleanup(func() { _ = r.stop(t) })
	return r
}
