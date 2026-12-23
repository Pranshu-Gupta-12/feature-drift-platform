package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/feature-drift-platform/apps/billing-service/gen/eventsv1"
)

const (
	pollWait       = time.Second
	commitTimeout  = 10 * time.Second
	backoffInitial = 500 * time.Millisecond
	backoffMax     = 30 * time.Second
	periodLayout   = "2006-01"
)

var (
	tenantIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	errInvalidEvent = errors.New("not a countable PredictionEvent")
)

// periodOf is the usage period of a time: its UTC calendar month.
func periodOf(t time.Time) string { return t.UTC().Format(periodLayout) }

// newConsumerClient joins the meter's consumer group: manual commits,
// rebalances only between polls. A new group starts at the earliest offset,
// so nothing sent before the meter's first start is missed.
func newConsumerClient(cfg config) (*kgo.Client, error) {
	cl, err := kgo.NewClient(
		kgo.SeedBrokers(cfg.KafkaBootstrapServers...),
		kgo.ConsumerGroup(ConsumerGroup),
		kgo.ConsumeTopics(PredictionsRawTopic),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
	)
	if err != nil {
		return nil, fmt.Errorf("create kafka consumer: %w", err)
	}
	return cl, nil
}

// consumer is the part of *kgo.Client the meter uses.
type consumer interface {
	PollFetches(ctx context.Context) kgo.Fetches
	AllowRebalance()
	CommitRecords(ctx context.Context, rs ...*kgo.Record) error
}

// meter counts predictions.raw. The database, not Kafka, decides what has
// been counted: the counts and the partition's next offset move in one
// transaction, so a crash, a redelivery or a second meter on the same
// partition never counts an event twice. The Kafka commit only saves
// re-reading after a restart.
type meter struct {
	db    meterFuncs
	sleep func(ctx context.Context, d time.Duration) error
	logf  func(format string, args ...any)
}

func newMeter(db meterFuncs) *meter {
	return &meter{db: db, sleep: sleepCtx, logf: log.Printf}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (m *meter) run(ctx context.Context, cl consumer) error {
	for ctx.Err() == nil {
		pctx, cancel := context.WithTimeout(ctx, pollWait)
		fetches := cl.PollFetches(pctx)
		cancel()
		if fetches.IsClientClosed() {
			return nil
		}
		fetches.EachError(func(topic string, p int32, err error) {
			if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
				m.logf("billing-service: meter: fetch error %s/%d: %s", topic, p, errorClass(err))
			}
		})
		var counted []*kgo.Record
		fetches.EachPartition(func(p kgo.FetchTopicPartition) {
			if len(p.Records) == 0 || p.Topic != PredictionsRawTopic {
				return
			}
			if m.countWithRetry(ctx, p.Partition, p.Records) {
				counted = append(counted, p.Records[len(p.Records)-1])
			}
		})
		m.commit(ctx, cl, counted)
		cl.AllowRebalance()
	}
	return nil
}

func (m *meter) commit(ctx context.Context, cl consumer, last []*kgo.Record) {
	if len(last) == 0 {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), commitTimeout)
	defer cancel()
	if err := cl.CommitRecords(cctx, last...); err != nil {
		m.logf("billing-service: meter: offset commit failed (records will be re-read, not counted again): %s", errorClass(err))
	}
}

// countWithRetry counts a partition's records, retrying until it succeeds
// or ctx ends (false). Consumption pauses meanwhile: fall behind, never drop.
func (m *meter) countWithRetry(ctx context.Context, partition int32, recs []*kgo.Record) bool {
	for backoff := backoffInitial; ; backoff = min(2*backoff, backoffMax) {
		err := m.count(ctx, partition, recs)
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		m.logf("billing-service: meter: partition %d not counted (will retry): %s", partition, errorClass(err))
		if m.sleep(ctx, backoff) != nil {
			return false
		}
	}
}

var errOffsetMoved = errors.New("another meter counted this partition meanwhile")

// count adds the records that have not been counted yet.
func (m *meter) count(ctx context.Context, partition int32, recs []*kgo.Record) error {
	from, err := m.db.Offset(ctx, partition)
	if err != nil {
		return fmt.Errorf("read offset: %w", err)
	}
	next := recs[len(recs)-1].Offset + 1
	if next <= from {
		return nil // all counted before
	}
	unknown, recorded, err := m.db.Record(ctx, partition, from, next, m.tally(partition, from, recs))
	if err != nil {
		return fmt.Errorf("record counts: %w", err)
	}
	if !recorded {
		return errOffsetMoved
	}
	if unknown > 0 {
		m.logf("billing-service: meter: partition %d: %d event(s) of a tenant that does not exist, not counted", partition, unknown)
	}
	return nil
}

// tally counts the records at or after from per tenant and month. A record
// that is not a valid PredictionEvent is skipped; only its coordinates are
// logged, never its content.
func (m *meter) tally(partition int32, from int64, recs []*kgo.Record) []tenantCount {
	type key struct{ tenant, period string }
	n := map[key]int64{}
	for _, r := range recs {
		if r.Offset < from {
			continue
		}
		tenant, period, err := attribute(r.Value)
		if err != nil {
			m.logf("billing-service: meter: skipped invalid record at partition %d offset %d: %v", partition, r.Offset, err)
			continue
		}
		n[key{tenant, period}]++
	}
	out := make([]tenantCount, 0, len(n))
	for k, c := range n {
		out = append(out, tenantCount{TenantID: k.tenant, Period: k.period, Predictions: c})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TenantID != out[j].TenantID {
			return out[i].TenantID < out[j].TenantID
		}
		return out[i].Period < out[j].Period
	})
	return out
}

// attribute returns the tenant and month a prediction counts for. Both come
// from the event's metadata, which the ingestion service set from the
// authenticated caller and its own clock.
func attribute(value []byte) (tenant, period string, err error) {
	var ev eventsv1.PredictionEvent
	if err := proto.Unmarshal(value, &ev); err != nil {
		return "", "", fmt.Errorf("%w: protobuf decode failed", errInvalidEvent)
	}
	md := ev.GetMetadata()
	tenant = strings.ToLower(md.GetTenantId())
	if !tenantIDPattern.MatchString(tenant) {
		return "", "", fmt.Errorf("%w: no tenant UUID", errInvalidEvent)
	}
	if md.GetOccurredAt() == nil || md.GetOccurredAt().CheckValid() != nil {
		return "", "", fmt.Errorf("%w: no valid occurred_at", errInvalidEvent)
	}
	return tenant, periodOf(md.GetOccurredAt().AsTime()), nil
}
