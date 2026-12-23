package main

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/feature-drift-platform/apps/billing-service/gen/eventsv1"
)

const (
	tenantA = "aaaaaaaa-0000-4000-8000-000000000001"
	tenantB = "bbbbbbbb-0000-4000-8000-000000000002"
)

var december = time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

// fakeFuncs keeps migration 0037's rules in memory: counts and offset move
// together, and only from the stored offset.
type fakeFuncs struct {
	offsets   map[int32]int64
	counts    map[string]int64 // tenant/period
	storage   map[string]int64
	tenants   []string
	failNext  int  // the next n Record calls fail before any change
	failAfter bool // the next Record call changes the data, then reports an error
}

func newFakeFuncs(tenants ...string) *fakeFuncs {
	return &fakeFuncs{offsets: map[int32]int64{}, counts: map[string]int64{}, storage: map[string]int64{}, tenants: tenants}
}

func (f *fakeFuncs) Offset(_ context.Context, p int32) (int64, error) { return f.offsets[p], nil }

func (f *fakeFuncs) Record(_ context.Context, p int32, from, next int64, counts []tenantCount) (int64, bool, error) {
	if f.failNext > 0 {
		f.failNext--
		return 0, false, errors.New("database down")
	}
	if f.offsets[p] != from {
		return 0, false, nil
	}
	for _, c := range counts {
		f.counts[c.TenantID+"/"+c.Period] += c.Predictions
	}
	f.offsets[p] = next
	if f.failAfter {
		f.failAfter = false
		return 0, false, errors.New("connection lost after commit")
	}
	return 0, true, nil
}

func (f *fakeFuncs) Tenants(context.Context) ([]string, error) { return f.tenants, nil }

func (f *fakeFuncs) RecordStorage(_ context.Context, t string, n int64) error {
	f.storage[t] = n
	return nil
}

func event(t *testing.T, offset int64, tenant string, at time.Time) *kgo.Record {
	t.Helper()
	v, err := proto.Marshal(&eventsv1.PredictionEvent{
		Metadata: &eventsv1.EventMetadata{TenantId: tenant, OccurredAt: timestamppb.New(at)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &kgo.Record{Topic: PredictionsRawTopic, Offset: offset, Value: v}
}

func testMeter(db meterFuncs) (*meter, *strings.Builder) {
	log := &strings.Builder{}
	m := newMeter(db)
	m.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	m.logf = func(f string, a ...any) { fmt.Fprintf(log, f+"\n", a...) }
	return m, log
}

func TestMeter_CountsPerTenantAndUTCMonth(t *testing.T) {
	db := newFakeFuncs()
	m, _ := testMeter(db)
	// 01:00 on 1 January in UTC+2 is still December in UTC.
	newYearEast := time.Date(2027, 1, 1, 1, 0, 0, 0, time.FixedZone("east", 2*3600))
	recs := []*kgo.Record{
		event(t, 0, tenantA, december), event(t, 1, tenantA, newYearEast),
		event(t, 2, tenantB, december), event(t, 3, strings.ToUpper(tenantA), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)),
	}
	if !m.countWithRetry(context.Background(), 0, recs) {
		t.Fatal("not counted")
	}
	want := map[string]int64{tenantA + "/2026-12": 2, tenantA + "/2027-01": 1, tenantB + "/2026-12": 1}
	if !reflect.DeepEqual(db.counts, want) || db.offsets[0] != 4 {
		t.Fatalf("counts %v, offset %d", db.counts, db.offsets[0])
	}
}

func TestMeter_NeverCountsTwice(t *testing.T) {
	recs := []*kgo.Record{event(t, 5, tenantA, december), event(t, 6, tenantA, december), event(t, 8, tenantA, december)}
	key := tenantA + "/2026-12"

	t.Run("redelivery", func(t *testing.T) {
		db := newFakeFuncs()
		m, _ := testMeter(db)
		m.countWithRetry(context.Background(), 0, recs[:2])
		m.countWithRetry(context.Background(), 0, recs) // re-read from the start, one new event
		m.countWithRetry(context.Background(), 0, recs)
		if db.counts[key] != 3 || db.offsets[0] != 9 {
			t.Fatalf("counted %d, offset %d", db.counts[key], db.offsets[0])
		}
	})
	t.Run("retry after a failure", func(t *testing.T) {
		db := newFakeFuncs()
		db.failNext = 3
		m, log := testMeter(db)
		if !m.countWithRetry(context.Background(), 0, recs) || db.counts[key] != 3 {
			t.Fatalf("counted %d", db.counts[key])
		}
		if strings.Count(log.String(), "will retry") != 3 {
			t.Fatalf("log: %s", log)
		}
	})
	t.Run("commit whose answer was lost", func(t *testing.T) {
		db := newFakeFuncs()
		db.failAfter = true
		m, _ := testMeter(db)
		if !m.countWithRetry(context.Background(), 0, recs) || db.counts[key] != 3 {
			t.Fatalf("counted %d", db.counts[key])
		}
	})
	t.Run("another meter moved the offset", func(t *testing.T) {
		db := &racingFuncs{fakeFuncs: newFakeFuncs()}
		m, _ := testMeter(db)
		if !m.countWithRetry(context.Background(), 0, recs) || db.counts[key] != 3 {
			t.Fatalf("counted %d", db.counts[key])
		}
	})
}

// racingFuncs lets another meter count offsets 0 to 6 between the first
// Offset and Record calls.
type racingFuncs struct {
	*fakeFuncs
	raced bool
}

func (r *racingFuncs) Record(ctx context.Context, p int32, from, next int64, c []tenantCount) (int64, bool, error) {
	if !r.raced {
		r.raced = true
		r.offsets[p] = 7
		r.counts[tenantA+"/2026-12"] = 2
	}
	return r.fakeFuncs.Record(ctx, p, from, next, c)
}

func TestMeter_SkipsInvalidRecordsWithoutLoggingContent(t *testing.T) {
	db := newFakeFuncs()
	m, log := testMeter(db)
	noTime, _ := proto.Marshal(&eventsv1.PredictionEvent{Metadata: &eventsv1.EventMetadata{TenantId: tenantA}})
	recs := []*kgo.Record{
		{Offset: 0, Value: []byte("\xffsecret-content")},
		event(t, 1, "secret-tenant", december),
		{Offset: 2, Value: noTime},
		{Offset: 3},
		event(t, 4, tenantA, december),
	}
	if !m.countWithRetry(context.Background(), 2, recs) {
		t.Fatal("not counted")
	}
	if db.counts[tenantA+"/2026-12"] != 1 || len(db.counts) != 1 || db.offsets[2] != 5 {
		t.Fatalf("counts %v, offset %d", db.counts, db.offsets[2])
	}
	if strings.Count(log.String(), "skipped invalid record") != 4 || strings.Contains(log.String(), "secret") {
		t.Fatalf("log: %s", log)
	}
}

func TestMeter_StopsOnShutdownWithoutCounting(t *testing.T) {
	db := newFakeFuncs()
	db.failNext = 1 << 30
	m, _ := testMeter(db)
	ctx, cancel := context.WithCancel(context.Background())
	m.sleep = func(context.Context, time.Duration) error { cancel(); return context.Canceled }
	if m.countWithRetry(ctx, 0, []*kgo.Record{event(t, 0, tenantA, december)}) {
		t.Fatal("reported as counted")
	}
	if db.offsets[0] != 0 {
		t.Fatal("offset moved")
	}
}

type fakeConsumer struct {
	polls     []kgo.Fetches
	stop      context.CancelFunc
	committed []int64
	allowed   int
}

func (c *fakeConsumer) PollFetches(context.Context) kgo.Fetches {
	if len(c.polls) == 0 {
		c.stop()
		return nil
	}
	f := c.polls[0]
	c.polls = c.polls[1:]
	return f
}
func (c *fakeConsumer) AllowRebalance() { c.allowed++ }
func (c *fakeConsumer) CommitRecords(_ context.Context, rs ...*kgo.Record) error {
	for _, r := range rs {
		c.committed = append(c.committed, r.Offset)
	}
	return errors.New("commit refused") // never fatal: the database holds the truth
}

func TestMeter_RunCountsThenCommits(t *testing.T) {
	db := newFakeFuncs()
	m, _ := testMeter(db)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	poll := kgo.Fetches{{Topics: []kgo.FetchTopic{{Topic: PredictionsRawTopic, Partitions: []kgo.FetchPartition{
		{Partition: 0, Records: []*kgo.Record{event(t, 0, tenantA, december), event(t, 1, tenantB, december)}},
		{Partition: 1, Records: []*kgo.Record{event(t, 0, tenantA, december)}},
	}}}}}
	cl := &fakeConsumer{polls: []kgo.Fetches{poll, poll}, stop: cancel}
	if err := m.run(ctx, cl); err != nil {
		t.Fatal(err)
	}
	if db.counts[tenantA+"/2026-12"] != 2 || db.counts[tenantB+"/2026-12"] != 1 {
		t.Fatalf("counts %v", db.counts)
	}
	if !reflect.DeepEqual(cl.committed, []int64{1, 0, 1, 0}) || cl.allowed != 3 {
		t.Fatalf("committed %v, rebalances allowed %d", cl.committed, cl.allowed)
	}
}
