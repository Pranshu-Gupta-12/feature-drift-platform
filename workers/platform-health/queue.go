package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	predictionsTopic = "predictions.raw"
	driftGroup       = "drift-stream"
	driftName        = "Drift calculation"
)

// program is one that reads the queue. Name is what the operator sees.
type program struct{ Group, Topic, Name string }

// programs are all of them, in the order of the way a prediction takes.
var programs = []program{
	{driftGroup, predictionsTopic, driftName},
	{"archive", predictionsTopic, "Prediction storage"},
	{"alert-engine", "drift.metrics.computed", "Limit check"},
	{"notification-router", "alerts.triggered", "Alert routing"},
	{"notification-dispatch", "notifications.dispatch", "Alert delivery"},
	{"archive-ground-truth", "ground_truth.raw", "Correct answer storage"},
	{"billing-usage", predictionsTopic, "Usage count"},
	{"audit", "audit.events", "Activity log"},
}

type programState struct {
	Name    string
	Running bool  // its group has a member
	Waiting int64 // records it has not confirmed
	Oldest  time.Duration
}

type queueState struct {
	// Ready is false until everything that was in the queue at the start has
	// been read once: before that, waiting times would be too short.
	Ready    bool
	Programs []programState
	Received int64 // predictions that ever arrived
	// Workspaces has, for each one seen, how long its oldest prediction has
	// waited for the drift calculation.
	Workspaces map[string]time.Duration
}

// queueReader reads the queue beside the platform's programs, without a
// consumer group: it changes nothing for them.
type queueReader struct {
	cl       *kgo.Client
	adm      *kadm.Client
	required map[string]bool

	mu    sync.Mutex
	parts map[string]map[int32]*followed
}

// followed is one partition: next is the offset to read next, and target
// where the partition ended when following began.
type followed struct {
	marks        *marks
	next, target int64
}

// newQueueReader connects lazily. required are the groups to report even if
// they never started.
func newQueueReader(brokers, required []string) (*queueReader, error) {
	r := &queueReader{required: map[string]bool{}, parts: map[string]map[int32]*followed{}}
	for _, g := range required {
		if !knownGroup(g) {
			return nil, fmt.Errorf("%q is not a program that reads the queue", g)
		}
		r.required[g] = true
	}
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.ClientID("platform-health"),
		kgo.FetchMaxBytes(8<<20), kgo.FetchMaxPartitionBytes(1<<20))
	if err != nil {
		return nil, err
	}
	r.cl, r.adm = cl, kadm.NewClient(cl)
	return r, nil
}

func knownGroup(group string) bool {
	for _, p := range programs {
		if p.Group == group {
			return true
		}
	}
	return false
}

func (r *queueReader) close() { r.cl.Close() }

// follow notes the arrival of every record until ctx ends.
func (r *queueReader) follow(ctx context.Context) error {
	for {
		fetches := r.cl.PollFetches(ctx)
		if ctx.Err() != nil || fetches.IsClientClosed() {
			return nil
		}
		for _, e := range fetches.Errors() {
			var lost *kgo.ErrDataLoss // the client goes on by itself
			if !errors.As(e.Err, &lost) {
				return fmt.Errorf("read %s: %w", e.Topic, e.Err)
			}
		}
		r.mu.Lock()
		fetches.EachRecord(func(rec *kgo.Record) {
			p := r.parts[rec.Topic][rec.Partition]
			owner := ""
			if rec.Topic == predictionsTopic {
				owner = workspaceOf(rec.Value)
			}
			p.marks.add(owner, rec.Offset, rec.Timestamp)
			p.next = rec.Offset + 1
		})
		r.mu.Unlock()
	}
}

// state asks the queue where every program is and compares that with what
// arrived. It also starts following topics that are new.
func (r *queueReader) state(ctx context.Context, now time.Time) (queueState, error) {
	var topics, groups []string
	for _, p := range programs {
		groups = append(groups, p.Group)
		if !slices.Contains(topics, p.Topic) {
			topics = append(topics, p.Topic)
		}
	}
	starts, err := r.offsets(ctx, r.adm.ListStartOffsets, topics)
	if err != nil {
		return queueState{}, err
	}
	ends, err := r.offsets(ctx, r.adm.ListEndOffsets, topics)
	if err != nil {
		return queueState{}, err
	}
	members, err := r.adm.DescribeGroups(ctx, groups...)
	if err != nil {
		return queueState{}, err
	}
	positions := r.adm.FetchManyOffsets(ctx, groups...)

	out := queueState{Ready: true, Workspaces: map[string]time.Duration{}}
	for _, end := range ends[predictionsTopic] {
		out.Received += end
	}
	confirmed := map[string]map[string]map[int32]int64{} // topic, group, partition
	var shown []program
	for _, p := range programs {
		g, at := members[p.Group], positions[p.Group]
		for _, err := range []error{g.Err, at.Err} {
			if err != nil && !errors.Is(err, kerr.GroupIDNotFound) {
				return queueState{}, fmt.Errorf("group %s: %w", p.Group, err)
			}
		}
		if (g.State == "Dead" || g.Err != nil) && !r.required[p.Group] {
			continue // the queue has never heard of it
		}
		shown = append(shown, p)
		out.Programs = append(out.Programs, programState{Name: p.Name, Running: len(g.Members) > 0})
		if confirmed[p.Topic] == nil {
			confirmed[p.Topic] = map[string]map[int32]int64{}
		}
		confirmed[p.Topic][p.Group] = map[int32]int64{}
		for partition := range ends[p.Topic] {
			next := starts[p.Topic][partition] // every program begins at the oldest record
			if o, ok := at.Fetched.Lookup(p.Topic, partition); ok && o.At > next {
				next = o.At
			}
			confirmed[p.Topic][p.Group][partition] = next
		}
	}

	r.mu.Lock()
	added := r.followNew(ends, confirmed)
	for i, p := range shown {
		s := &out.Programs[i]
		for partition, next := range confirmed[p.Topic][p.Group] {
			s.Waiting += max(ends[p.Topic][partition]-next, 0)
			for owner, arrived := range r.parts[p.Topic][partition].marks.oldest(next) {
				wait := time.Duration(0)
				if !arrived.IsZero() {
					wait = max(now.Sub(arrived), 0)
				}
				s.Oldest = max(s.Oldest, wait)
				if p.Group == driftGroup && owner != "" {
					out.Workspaces[owner] = max(out.Workspaces[owner], wait)
				}
			}
		}
	}
	for topic, parts := range r.parts {
		for partition, f := range parts {
			out.Ready = out.Ready && f.next >= f.target
			if done, ok := least(confirmed[topic], partition); ok {
				f.marks.forget(done)
			}
		}
	}
	r.mu.Unlock()
	if len(added) > 0 {
		r.cl.AddConsumePartitions(added)
	}
	return out, nil
}

// followNew begins every partition not followed yet, from the oldest record
// that a program still has to confirm.
func (r *queueReader) followNew(ends map[string]map[int32]int64, confirmed map[string]map[string]map[int32]int64) map[string]map[int32]kgo.Offset {
	added := map[string]map[int32]kgo.Offset{}
	for topic, groups := range confirmed {
		for partition, end := range ends[topic] {
			if r.parts[topic][partition] != nil {
				continue
			}
			from, _ := least(groups, partition)
			if r.parts[topic] == nil {
				r.parts[topic] = map[int32]*followed{}
			}
			if added[topic] == nil {
				added[topic] = map[int32]kgo.Offset{}
			}
			r.parts[topic][partition] = &followed{marks: newMarks(), next: from, target: end}
			added[topic][partition] = kgo.NewOffset().At(from)
		}
	}
	return added
}

// least is how far the slowest of the groups is.
func least(groups map[string]map[int32]int64, partition int32) (offset int64, ok bool) {
	for _, at := range groups {
		if next, has := at[partition]; has && (!ok || next < offset) {
			offset, ok = next, true
		}
	}
	return offset, ok
}

func (r *queueReader) offsets(ctx context.Context, list func(context.Context, ...string) (kadm.ListedOffsets, error), topics []string) (map[string]map[int32]int64, error) {
	listed, err := list(ctx, topics...)
	if err != nil {
		return nil, err
	}
	out := map[string]map[int32]int64{}
	listed.Each(func(o kadm.ListedOffset) {
		switch {
		case errors.Is(o.Err, kerr.UnknownTopicOrPartition): // not made yet
		case o.Err != nil:
			err = fmt.Errorf("topic %s: %w", o.Topic, o.Err)
		default:
			if out[o.Topic] == nil {
				out[o.Topic] = map[int32]int64{}
			}
			out[o.Topic][o.Partition] = o.Offset
		}
	})
	return out, err
}

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// workspaceOf reads the tenant of a serialized PredictionEvent
// (metadata = 1, tenant_id = 2) and nothing else of it: features and
// predictions are not looked at. "" when there is none.
func workspaceOf(event []byte) string {
	id := strings.ToLower(string(field(field(event, 1), 2)))
	if !uuidPattern.MatchString(id) {
		return ""
	}
	return id
}

// field returns the first length-delimited field with this number.
func field(message []byte, number protowire.Number) []byte {
	for len(message) > 0 {
		num, kind, n := protowire.ConsumeTag(message)
		if n < 0 {
			return nil
		}
		message = message[n:]
		if num == number && kind == protowire.BytesType {
			value, n := protowire.ConsumeBytes(message)
			if n < 0 {
				return nil
			}
			return value
		}
		if n = protowire.ConsumeFieldValue(num, kind, message); n < 0 {
			return nil
		}
		message = message[n:]
	}
	return nil
}
