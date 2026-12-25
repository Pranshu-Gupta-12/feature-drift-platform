package main

import (
	"context"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/encoding/protowire"
)

// The queue here is kfake, an in-process stand-in that speaks Kafka's
// protocol; the demo test (tasks0-18/demo-e2e.sh) uses a real Kafka.

const (
	wsA = "aaaaaaaa-0000-4000-8000-000000000001"
	wsB = "bbbbbbbb-0000-4000-8000-000000000002"
)

// event is the start of a PredictionEvent: its metadata with the workspace,
// then a field that must be left alone.
func event(workspace string) []byte {
	meta := protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), "event-id")
	meta = protowire.AppendString(protowire.AppendTag(meta, 2, protowire.BytesType), workspace)
	b := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), meta)
	return protowire.AppendString(protowire.AppendTag(b, 2, protowire.BytesType), "model-id")
}

type testQueue struct {
	t       *testing.T
	cluster *kfake.Cluster
	cl      *kgo.Client
}

func newTestQueue(t *testing.T, topics ...string) *testQueue {
	t.Helper()
	c, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(2, topics...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	cl, err := kgo.NewClient(kgo.SeedBrokers(c.ListenAddrs()...), kgo.RecordPartitioner(kgo.ManualPartitioner()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cl.Close)
	return &testQueue{t: t, cluster: c, cl: cl}
}

func (q *testQueue) put(topic string, partition int32, value []byte, arrived time.Time) {
	q.t.Helper()
	r := &kgo.Record{Topic: topic, Partition: partition, Value: value, Timestamp: arrived}
	if err := q.cl.ProduceSync(context.Background(), r).FirstErr(); err != nil {
		q.t.Fatal(err)
	}
}

func (q *testQueue) confirm(group, topic string, partition int32, next int64) {
	q.t.Helper()
	var o kadm.Offsets
	o.AddOffset(topic, partition, next, -1)
	if err := kadm.NewClient(q.cl).CommitAllOffsets(context.Background(), group, o); err != nil {
		q.t.Fatal(err)
	}
}

// join makes one member read topic in group until the test ends or the
// returned function is called. It confirms nothing.
func (q *testQueue) join(group, topic string) (leave func()) {
	q.t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(q.cluster.ListenAddrs()...), kgo.ConsumerGroup(group), kgo.ConsumeTopics(topic), kgo.DisableAutoCommit())
	if err != nil {
		q.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for ctx.Err() == nil {
			cl.PollFetches(ctx)
		}
	}()
	leave = func() { cancel(); cl.Close() }
	q.t.Cleanup(leave)
	return leave
}

func (q *testQueue) reader(required ...string) *queueReader {
	q.t.Helper()
	r, err := newQueueReader(q.cluster.ListenAddrs(), required)
	if err != nil {
		q.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.follow(ctx); close(done) }()
	q.t.Cleanup(func() { cancel(); <-done; r.close() })
	return r
}

// until asks again until good says yes.
func until(t *testing.T, r *queueReader, now time.Time, what string, good func(queueState) bool) queueState {
	t.Helper()
	var s queueState
	var err error
	for end := time.Now().Add(12 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		s, err = r.state(ctx, now)
		cancel()
		if err == nil && good(s) {
			return s
		}
	}
	t.Fatalf("%s: never; last state %+v, error %v", what, s, err)
	return s
}

func ready(s queueState) bool { return s.Ready }

// How much waits, how long the oldest has waited, and for whom.
func TestQueue_WaitingPerProgramAndWorkspace(t *testing.T) {
	t.Parallel()
	q := newTestQueue(t, "predictions.raw", "alerts.triggered")
	now := time.Now().Truncate(time.Millisecond)
	q.put("predictions.raw", 0, event(wsA), now.Add(-20*time.Minute)) // 0
	q.put("predictions.raw", 0, event(wsB), now.Add(-15*time.Minute)) // 1
	q.put("predictions.raw", 0, event(wsA), now.Add(-8*time.Minute))  // 2
	q.put("predictions.raw", 1, event(wsA), now.Add(-2*time.Minute))  // 0
	q.put("alerts.triggered", 1, []byte("alert"), now.Add(-time.Minute))
	q.confirm("drift-stream", "predictions.raw", 0, 1)
	q.confirm("archive", "predictions.raw", 0, 3)
	q.confirm("archive", "predictions.raw", 1, 1)

	s := until(t, q.reader("drift-stream", "archive", "notification-router"), now, "ready", ready)
	want := []programState{
		{Name: "Drift calculation", Waiting: 3, Oldest: 15 * time.Minute},
		{Name: "Prediction storage", Waiting: 0},
		{Name: "Alert routing", Waiting: 1, Oldest: time.Minute},
	}
	if len(s.Programs) != len(want) {
		t.Fatalf("programs: %+v", s.Programs)
	}
	for i, w := range want {
		if s.Programs[i] != w {
			t.Errorf("%+v, want %+v", s.Programs[i], w)
		}
	}
	if len(s.Workspaces) != 2 || s.Workspaces[wsA] != 8*time.Minute || s.Workspaces[wsB] != 15*time.Minute {
		t.Errorf("workspaces: %v, want A 8 minutes and B 15 minutes", s.Workspaces)
	}

	if s.Received != 4 {
		t.Errorf("%d predictions received, want 4", s.Received)
	}

	// Once the drift worker confirms everything, nothing waits for anybody.
	r := q.reader("drift-stream")
	q.confirm("drift-stream", "predictions.raw", 0, 3)
	q.confirm("drift-stream", "predictions.raw", 1, 1)
	s = until(t, r, now, "ready", ready)
	if p := s.Programs[0]; p.Waiting != 0 || p.Oldest != 0 {
		t.Errorf("%+v, want nothing waiting", p)
	}
}

// A new prediction is seen while the program runs, and a workspace whose
// predictions are done stays on the page with nothing waiting.
func TestQueue_FollowsNewRecords(t *testing.T) {
	t.Parallel()
	q := newTestQueue(t, "predictions.raw")
	now := time.Now().Truncate(time.Millisecond)
	r := q.reader("drift-stream")
	until(t, r, now, "ready", ready)
	q.put("predictions.raw", 0, event(wsA), now.Add(-3*time.Minute))
	until(t, r, now, "the new prediction", func(s queueState) bool { return s.Workspaces[wsA] == 3*time.Minute })
	q.confirm("drift-stream", "predictions.raw", 0, 1)
	until(t, r, now, "done", func(s queueState) bool {
		d, known := s.Workspaces[wsA]
		return known && d == 0 && s.Programs[0].Waiting == 0
	})
}

// A program runs while its group has a member. One that must run is shown
// even if it never started; any other only once it has.
func TestQueue_RunningAndStopped(t *testing.T) {
	t.Parallel()
	q := newTestQueue(t, "predictions.raw", "audit.events")
	now := time.Now()
	r := q.reader("drift-stream")
	s := until(t, r, now, "ready", ready)
	if len(s.Programs) != 1 || s.Programs[0].Running {
		t.Fatalf("programs %+v, want the drift calculation, not running", s.Programs)
	}
	leave := q.join("drift-stream", "predictions.raw")
	until(t, r, now, "running", func(s queueState) bool { return s.Programs[0].Running })
	leave()
	until(t, r, now, "stopped", func(s queueState) bool { return !s.Programs[0].Running })

	stopAudit := q.join("audit", "audit.events")
	until(t, r, now, "the activity log", func(s queueState) bool {
		return len(s.Programs) == 2 && s.Programs[1].Name == "Activity log" && s.Programs[1].Running
	})
	stopAudit()
	q.confirm("audit", "audit.events", 0, 0) // as the real one does: Kafka keeps a group that has positions
	until(t, r, now, "the activity log stopped", func(s queueState) bool { return len(s.Programs) == 2 && !s.Programs[1].Running })
}

// A topic that is made later is followed from then on.
func TestQueue_TopicMadeLater(t *testing.T) {
	t.Parallel()
	q := newTestQueue(t, "alerts.triggered")
	now := time.Now().Truncate(time.Millisecond)
	r := q.reader("drift-stream")
	until(t, r, now, "ready", ready)
	if _, err := kadm.NewClient(q.cl).CreateTopics(context.Background(), 1, 1, nil, "predictions.raw"); err != nil {
		t.Fatal(err)
	}
	q.put("predictions.raw", 0, event(wsB), now.Add(-time.Minute))
	until(t, r, now, "the prediction", func(s queueState) bool { return s.Workspaces[wsB] == time.Minute })
}

func TestQueue_Unreachable(t *testing.T) {
	t.Parallel()
	q := newTestQueue(t, "predictions.raw")
	r := q.reader("drift-stream")
	until(t, r, time.Now(), "ready", ready)
	q.cluster.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if s, err := r.state(ctx, time.Now()); err == nil {
		t.Errorf("the queue is gone, yet the state is %+v", s)
	}
}

func TestWorkspaceOf(t *testing.T) {
	if got := workspaceOf(event(wsA)); got != wsA {
		t.Errorf("workspace %q, want %q", got, wsA)
	}
	if got := workspaceOf(event("AAAAAAAA-0000-4000-8000-000000000001")); got != wsA {
		t.Errorf("workspace %q, want lower case", got)
	}
	for _, bad := range [][]byte{nil, []byte("no event"), event(""), event("not a workspace"), event(wsA)[:20]} {
		if got := workspaceOf(bad); got != "" {
			t.Errorf("%q: workspace %q, want none", bad, got)
		}
	}
}
