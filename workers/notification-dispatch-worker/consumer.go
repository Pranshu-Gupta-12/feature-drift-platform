package main

// Consumer loop: group notification-dispatch on notifications.dispatch.
// Records are handled one at a time in partition order. A record is done
// when its Tx B (or no-op / permanent failure) committed or it was durably
// quarantined; offsets are committed only for done records, after the
// database commit. The worker never creates the topic.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

func newConsumerClient(cfg config, extra ...kgo.Opt) (*kgo.Client, error) {
	opts := []kgo.Opt{
		kgo.SeedBrokers(cfg.KafkaBootstrapServers...),
		kgo.ConsumerGroup(ConsumerGroup),
		kgo.ConsumeTopics(DispatchTopic),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.FetchMaxBytes(8 << 20),
		kgo.FetchMaxPartitionBytes(1 << 20),
	}
	cl, err := kgo.NewClient(append(opts, extra...)...)
	if err != nil {
		return nil, fmt.Errorf("notification-dispatch-worker: create consumer client: %w", err)
	}
	return cl, nil
}

// brokerConnectLogInterval bounds how often a broker connection failure is
// logged while the broker stays unreachable.
const brokerConnectLogInterval = 5 * time.Second

// brokerConnectLogger is a kgo.HookBrokerConnect. franz-go retries failed
// broker dials inside the client and does not return them from
// PollRecords, so a broker outage would otherwise leave no fetch-side log
// (NS-83.2). It logs transient_failure stage:fetch at most once per
// interval. Broker host, port and address are never logged (§8.4).
type brokerConnectLogger struct {
	log      *slog.Logger
	interval time.Duration
	now      func() time.Time

	mu   sync.Mutex
	last time.Time
}

var _ kgo.HookBrokerConnect = (*brokerConnectLogger)(nil)

func newBrokerConnectLogger(log *slog.Logger) *brokerConnectLogger {
	return &brokerConnectLogger{log: log, interval: brokerConnectLogInterval, now: time.Now}
}

// OnBrokerConnect is called by franz-go after every dial attempt, possibly
// from several goroutines at once.
func (b *brokerConnectLogger) OnBrokerConnect(_ kgo.BrokerMetadata, _ time.Duration, _ net.Conn, err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	b.mu.Lock()
	t := b.now()
	if !b.last.IsZero() && t.Sub(b.last) < b.interval {
		b.mu.Unlock()
		return
	}
	b.last = t
	b.mu.Unlock()
	b.log.Warn("broker connection failed", "event", "transient_failure", "stage", "fetch", "error", dialErrorClass(err))
}

// dialErrorClass describes a dial error without the address it carries.
func dialErrorClass(err error) string {
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return "timeout"
	}
	return "connection failed"
}

type pollClient interface {
	PollRecords(ctx context.Context, maxPollRecords int) kgo.Fetches
	CommitRecords(ctx context.Context, rs ...*kgo.Record) error
	AllowRebalance()
}

var errStopping = errors.New("notification-dispatch-worker: stopping")

// run polls until ctx is canceled. Graceful shutdown: the record in flight
// finishes (or is abandoned uncommitted), done records are committed, then
// the caller closes the client (leaving the group).
func (w *worker) run(ctx context.Context, cl pollClient) error {
	for {
		if ctx.Err() != nil {
			return nil
		}
		fetches := cl.PollRecords(ctx, w.maxPoll)
		if fetches.IsClientClosed() {
			return nil
		}
		fetches.EachError(func(topic string, p int32, err error) {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				w.log.Warn("fetch error", "event", "transient_failure", "stage", "fetch", "topic", topic, "partition", p, "error", errorClass(err))
			}
		})
		var done []*kgo.Record
		stop := false
		fetches.EachRecord(func(r *kgo.Record) {
			if stop {
				return
			}
			if err := w.handle(ctx, r); err != nil {
				stop = true
				return
			}
			done = append(done, r)
		})
		if len(done) > 0 {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), w.commitTimeout)
			if err := cl.CommitRecords(cctx, done...); err != nil {
				w.log.Warn("offset commit failed; records will be redelivered", "event", "commit_failed", "error", errorClass(err))
			}
			cancel()
		}
		cl.AllowRebalance()
		if stop {
			return nil
		}
	}
}
