package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

func TestWorker_MixedTenantsSplitIntoSeparateFiles(t *testing.T) {
	w, st, cm, _, _ := testWorker(t, 100, time.Minute)
	recs := []*kgo.Record{
		rec(t, 0, 0, fullEvent(tenantA, day1, "a1")),
		rec(t, 0, 1, fullEvent(tenantB, day1, "b1")),
		rec(t, 0, 2, fullEvent(tenantA, day1, "a2")),
		rec(t, 0, 3, fullEvent(tenantA, day1.Add(24*time.Hour), "a3-nextday")),
	}
	if err := w.handleRecords(context.Background(), recs); err != nil {
		t.Fatal(err)
	}
	if err := w.flushAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	keys := st.keys()
	if len(keys) != 3 {
		t.Fatalf("objects = %v, want 3 (tenant A day1, tenant A day2, tenant B day1)", keys)
	}
	seen := map[string]int{}
	for _, k := range keys {
		rows := readObject(t, st.objects[k])
		for _, r := range rows {
			if !strings.HasPrefix(k, "tenant_id="+r.TenantID+"/date="+r.OccurredAt.Format("2006-01-02")+"/") {
				t.Fatalf("row of tenant %s/%s stored under %s", r.TenantID, r.OccurredAt, k)
			}
			seen[r.EventID]++
		}
	}
	if len(seen) != 4 {
		t.Fatalf("events archived = %v", seen)
	}
	if o, _ := cm.at(0); o != 4 {
		t.Fatalf("committed offset = %d, want 4", o)
	}
}

func TestWorker_SizeTriggeredFlush(t *testing.T) {
	w, st, cm, _, _ := testWorker(t, 3, time.Hour)
	var recs []*kgo.Record
	for i := int64(0); i < 7; i++ {
		recs = append(recs, rec(t, 1, i, fullEvent(tenantA, day1, "e")))
	}
	if err := w.handleRecords(context.Background(), recs); err != nil {
		t.Fatal(err)
	}
	keys := st.keys()
	if len(keys) != 2 || !strings.HasSuffix(keys[0], "-p00001-00000000000000000000-00000000000000000002.parquet") ||
		!strings.HasSuffix(keys[1], "-p00001-00000000000000000003-00000000000000000005.parquet") {
		t.Fatalf("size-flushed objects = %v", keys)
	}
	// Offset 6 is still buffered: commit must stop at 6, not 7.
	if o, _ := cm.at(1); o != 6 {
		t.Fatalf("committed = %d, want 6 (record 6 not yet archived)", o)
	}
}

func TestWorker_TimeTriggeredFlush(t *testing.T) {
	w, st, cm, _, now := testWorker(t, 1000, 30*time.Second)
	if err := w.handleRecords(context.Background(), []*kgo.Record{rec(t, 0, 0, fullEvent(tenantA, day1, "e"))}); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(29 * time.Second)
	_ = w.flushDue(context.Background())
	if len(st.keys()) != 0 || cm.count() != 0 {
		t.Fatal("flushed/committed before the interval elapsed")
	}
	*now = now.Add(time.Second)
	if err := w.flushDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(st.keys()) != 1 {
		t.Fatalf("objects = %v", st.keys())
	}
	if o, _ := cm.at(0); o != 1 {
		t.Fatalf("committed = %d, want 1", o)
	}
}

func TestWorker_MultiplePartitionsAndBuffers(t *testing.T) {
	w, st, cm, _, _ := testWorker(t, 2, time.Hour)
	recs := []*kgo.Record{
		rec(t, 0, 10, fullEvent(tenantA, day1, "a")), // p0 buffer A (stays open)
		rec(t, 1, 20, fullEvent(tenantB, day1, "b")), // p1 buffer B
		rec(t, 1, 21, fullEvent(tenantB, day1, "b")), // p1 buffer B full → flush
		rec(t, 0, 11, fullEvent(tenantB, day1, "b")), // p0 buffer B (stays open)
	}
	if err := w.handleRecords(context.Background(), recs); err != nil {
		t.Fatal(err)
	}
	if len(st.keys()) != 1 {
		t.Fatalf("objects = %v", st.keys())
	}
	if o, _ := cm.at(1); o != 22 {
		t.Fatalf("p1 committed = %d, want 22", o)
	}
	if _, ok := cm.at(0); ok {
		// p0 watermark = 10 (lowest unflushed) — nothing beyond prior state.
		if o, _ := cm.at(0); o != 10 {
			t.Fatalf("p0 committed = %d, must not pass unflushed offset 10", o)
		}
	}
}

func TestWorker_UploadFailure_NoCommit_ThenRetrySucceeds(t *testing.T) {
	w, st, cm, lb, _ := testWorker(t, 2, time.Hour)
	st.failures = 2
	commitsAtFailure := -1
	st.onPut = func(string) {
		if commitsAtFailure < 0 {
			commitsAtFailure = cm.count()
		}
	}
	err := w.handleRecords(context.Background(), []*kgo.Record{
		rec(t, 0, 0, fullEvent(tenantA, day1, "e0")),
		rec(t, 0, 1, fullEvent(tenantA, day1, "e1")),
	})
	if err != nil {
		t.Fatal(err)
	}
	if commitsAtFailure != 0 {
		t.Fatal("an offset was committed before the upload succeeded")
	}
	if len(st.puts) != 3 || len(st.keys()) != 1 {
		t.Fatalf("puts = %v, objects = %v (want 2 failures then 1 success)", st.puts, st.keys())
	}
	if st.puts[0] != st.puts[2] {
		t.Fatal("retry used a different object key")
	}
	if o, _ := cm.at(0); o != 2 {
		t.Fatalf("committed = %d, want 2 after successful retry", o)
	}
	if !strings.Contains(lb.String(), "upload attempt 1 failed") {
		t.Fatalf("failure not logged: %s", lb.String())
	}
}

func TestWorker_UploadFailurePersistent_NeverCommits(t *testing.T) {
	w, st, cm, _, _ := testWorker(t, 1, time.Hour)
	st.failures = -1
	ctx, cancel := context.WithCancel(context.Background())
	attempts := 0
	w.sleep = func(c context.Context, d time.Duration) error {
		if attempts++; attempts == 5 {
			cancel()
		}
		return c.Err()
	}
	err := w.handleRecords(ctx, []*kgo.Record{rec(t, 0, 0, fullEvent(tenantA, day1, "e0"))})
	if err == nil {
		t.Fatal("expected error once retries were abandoned")
	}
	if cm.count() != 0 {
		t.Fatal("offset committed although nothing was archived")
	}
	if w.b.pending() != 1 {
		t.Fatal("event dropped from the buffer after failed upload")
	}
}

func TestWorker_UndecodableRecord_FailsLoudlyWithoutCommit(t *testing.T) {
	w, st, cm, lb, _ := testWorker(t, 100, time.Hour)
	recs := []*kgo.Record{
		rec(t, 0, 0, fullEvent(tenantA, day1, "ok0")),
		rec(t, 0, 1, fullEvent(tenantA, day1, "ok1")),
		{Topic: PredictionsRawTopic, Partition: 0, Offset: 2, Value: []byte{0xff, 0xff, 0xff, 0xff, 0x0f, 's', 'e', 'c', 'r', 'e', 't'}},
		rec(t, 0, 3, fullEvent(tenantA, day1, "after")),
	}
	err := w.handleRecords(context.Background(), recs)
	var ire *invalidRecordError
	if !errors.As(err, &ire) || ire.Partition != 0 || ire.Offset != 2 {
		t.Fatalf("err = %v, want invalidRecordError at p0/o2", err)
	}
	// Records after the bad one were not accepted.
	if w.b.pending() != 2 {
		t.Fatalf("pending = %d, want 2", w.b.pending())
	}
	// Shutdown persists the safe records and commits exactly up to (not past) the bad offset.
	if err := w.shutdown(); err != nil {
		t.Fatal(err)
	}
	if o, _ := cm.at(0); o != 2 {
		t.Fatalf("committed = %d, want 2 (the undecodable record must be re-read)", o)
	}
	if len(st.keys()) != 1 {
		t.Fatalf("objects = %v", st.keys())
	}
	if strings.Contains(lb.String(), "secret") {
		t.Fatal("record payload was logged")
	}
}

func TestWorker_CleanShutdownFlushesAndCommits(t *testing.T) {
	w, st, cm, _, _ := testWorker(t, 1000, time.Hour)
	_ = w.handleRecords(context.Background(), []*kgo.Record{
		rec(t, 0, 5, fullEvent(tenantA, day1, "a")), rec(t, 2, 9, fullEvent(tenantB, day1, "b")),
	})
	if cm.count() != 0 {
		// Nothing archived yet, but next[p] > firstOffset of open buffers:
		// any commit must equal the open buffers' first offsets.
		if o, _ := cm.at(0); o != 5 {
			t.Fatalf("premature commit p0=%d", o)
		}
	}
	if err := w.shutdown(); err != nil {
		t.Fatal(err)
	}
	if len(st.keys()) != 2 || w.b.pending() != 0 {
		t.Fatalf("objects = %v pending = %d", st.keys(), w.b.pending())
	}
	if o0, _ := cm.at(0); o0 != 6 {
		t.Fatalf("p0 committed = %d", o0)
	}
	if o2, _ := cm.at(2); o2 != 10 {
		t.Fatalf("p2 committed = %d", o2)
	}
}

func TestWorker_ShutdownWithStorageDown_NoUnsafeCommit(t *testing.T) {
	w, st, cm, _, _ := testWorker(t, 1000, time.Hour)
	_ = w.handleRecords(context.Background(), []*kgo.Record{rec(t, 0, 7, fullEvent(tenantA, day1, "a"))})
	st.failures = -1
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	w.sleep = sleepCtx
	if err := w.flushAll(ctx); err == nil {
		t.Fatal("expected shutdown flush error")
	}
	if o, ok := cm.at(0); ok && o > 7 {
		t.Fatalf("committed %d past unarchived offset 7", o)
	}
}

func TestWorker_RevokeFlushesAndForgets_LostDropsWithoutCommit(t *testing.T) {
	w, st, cm, _, _ := testWorker(t, 1000, time.Hour)
	_ = w.handleRecords(context.Background(), []*kgo.Record{
		rec(t, 0, 0, fullEvent(tenantA, day1, "a")), rec(t, 1, 0, fullEvent(tenantB, day1, "b")),
	})
	w.onRevoked(context.Background(), []int32{0})
	if len(st.keys()) != 1 {
		t.Fatalf("revoke flush objects = %v", st.keys())
	}
	if o, _ := cm.at(0); o != 1 {
		t.Fatalf("revoked partition committed = %d, want 1", o)
	}
	before := cm.count()
	w.onLost([]int32{1})
	if w.b.pending() != 0 || cm.count() != before {
		t.Fatal("lost partition must be dropped without any commit")
	}
}

func TestWorker_CommitFailureIsRetriedNextCycle(t *testing.T) {
	w, _, cm, _, _ := testWorker(t, 1, time.Hour)
	cm.err = errors.New("coordinator unavailable")
	if err := w.handleRecords(context.Background(), []*kgo.Record{rec(t, 0, 0, fullEvent(tenantA, day1, "a"))}); err != nil {
		t.Fatal(err)
	}
	cm.err = nil
	if err := w.flushDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if o, _ := cm.at(0); o != 1 {
		t.Fatalf("committed = %d after retry, want 1", o)
	}
}

func TestWorker_LogsNeverContainCredentialsOrPayloads(t *testing.T) {
	f := newFakeS3(t)
	cfg := fakeS3Config(f)
	store := newS3Store(cfg, nil, 1)
	if _, err := store.EnsureBucket(context.Background()); err != nil {
		t.Fatal(err)
	}
	w := newWorker(cfg, store, &memCommitter{})
	lb := &logBuf{}
	w.logf = lb.logf
	w.sleep = func(ctx context.Context, d time.Duration) error { return context.Canceled }
	f.failPuts = -1
	ev := fullEvent(tenantA, day1, "e")
	ev.Features["country"] = fcat("SENSITIVE-FEATURE-VALUE")
	w.b.maxEvents = 1
	_ = w.handleRecords(context.Background(), []*kgo.Record{rec(t, 0, 0, ev)})
	_ = w.handleRecords(context.Background(), []*kgo.Record{{Topic: PredictionsRawTopic, Partition: 0, Offset: 1, Value: []byte("SENSITIVE-RAW-BYTES")}})
	out := lb.String() + cfg.summary()
	if out == "" {
		t.Fatal("expected log output")
	}
	for _, s := range []string{testAccessKey, testSecretKey, "SENSITIVE-FEATURE-VALUE", "SENSITIVE-RAW-BYTES"} {
		if strings.Contains(out, s) {
			t.Fatalf("logs contain %q:\n%s", s, out)
		}
	}
}
