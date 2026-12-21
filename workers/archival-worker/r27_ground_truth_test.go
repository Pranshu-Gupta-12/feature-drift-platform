package main

// Task 27 (ADR-0017): the ground_truth mode.

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/feature-drift-platform/workers/archival-worker/gen/eventsv1"
)

const predEventA = "5e5e5e5e-5e5e-4e5e-8e5e-5e5e5e5e5e5e"

// withRoot sets archiveRoot for one test and restores it.
func withRoot(t *testing.T, root string) {
	t.Helper()
	old := archiveRoot
	archiveRoot = root
	t.Cleanup(func() { archiveRoot = old })
}

func labelEvent(tenant string, at time.Time, labels map[string]*eventsv1.FeatureValue) *eventsv1.GroundTruthEvent {
	return &eventsv1.GroundTruthEvent{
		Metadata: &eventsv1.EventMetadata{
			EventId:    "7a7a7a7a-7a7a-4a7a-8a7a-7a7a7a7a7a7a",
			TenantId:   tenant,
			TraceId:    "0123456789abcdef0123456789abcdef",
			OccurredAt: timestamppb.New(at),
		},
		ModelId:           "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		ModelVersionId:    "a1a1a1a1-a1a1-4a1a-8a1a-a1a1a1a1a1a1",
		PredictionEventId: predEventA,
		Labels:            labels,
		ObservedAt:        timestamppb.New(at),
	}
}

func labelRec(t *testing.T, partition int32, offset int64, ev *eventsv1.GroundTruthEvent) *kgo.Record {
	t.Helper()
	b, err := proto.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	return &kgo.Record{Topic: GroundTruthRawTopic, Partition: partition, Offset: offset, Value: b}
}

func labelWorker(t *testing.T, maxEvents int) (*worker, *memStore, *memCommitter) {
	t.Helper()
	withRoot(t, GroundTruthRoot)
	cfg := config{Source: SourceGroundTruth, FlushMaxEvents: maxEvents, FlushInterval: time.Minute, KafkaOperationTimeout: time.Second, UploadTimeout: time.Second}
	st, cm, lb := newMemStore(), &memCommitter{}, &logBuf{}
	w := newWorker(cfg, st, cm)
	w.now = func() time.Time { return day1 }
	w.sleep = func(ctx context.Context, d time.Duration) error { return ctx.Err() }
	w.logf = lb.logf
	return w, st, cm
}

// envWith returns a getenv with retention off (it needs a password) plus kv.
func envWith(kv ...string) func(string) string {
	m := map[string]string{"ARCHIVE_RETENTION_ENABLED": "false", "ARCHIVE_S3_ACCESS_KEY_ID": "test-id", "ARCHIVE_S3_SECRET_ACCESS_KEY": "test-secret"}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return func(k string) string { return m[k] }
}

func TestGroundTruthMode_Config(t *testing.T) {
	cfg, err := loadConfig(envWith("ARCHIVE_SOURCE", "ground_truth"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.topic() != GroundTruthRawTopic || cfg.group() != GroundTruthConsumerGroup || cfg.root() != GroundTruthRoot {
		t.Fatalf("topic=%s group=%s root=%s", cfg.topic(), cfg.group(), cfg.root())
	}
	if !strings.Contains(cfg.summary(), "source=ground_truth topic=ground_truth.raw group=archive-ground-truth") {
		t.Fatalf("summary = %s", cfg.summary())
	}
	def, err := loadConfig(envWith())
	if err != nil || def.topic() != PredictionsRawTopic || def.group() != ConsumerGroup || def.root() != "" {
		t.Fatalf("default source changed: %v %s %s", err, def.topic(), def.group())
	}
	if _, err := loadConfig(envWith("ARCHIVE_SOURCE", "labels")); err == nil || !strings.Contains(err.Error(), "ARCHIVE_SOURCE") {
		t.Fatalf("bad ARCHIVE_SOURCE accepted: %v", err)
	}
}

func TestGroundTruthMode_ArchivesUnderItsRootAndRoundTrips(t *testing.T) {
	w, st, cm := labelWorker(t, 2)
	labels := map[string]*eventsv1.FeatureValue{
		"label": {Kind: &eventsv1.FeatureValue_CategoricalValue{CategoricalValue: "approve"}},
		"flag":  {Kind: &eventsv1.FeatureValue_BooleanValue{BooleanValue: true}},
	}
	ev := labelEvent(tenantA, day1, labels)
	recs := []*kgo.Record{labelRec(t, 3, 10, ev), labelRec(t, 3, 11, ev)}
	if err := w.handleRecords(context.Background(), recs); err != nil {
		t.Fatal(err)
	}
	keys := st.keys()
	want := "ground_truth/tenant_id=" + tenantA + "/date=2026-10-04/ground_truth.raw-p00003-00000000000000000010-00000000000000000011.parquet"
	if len(keys) != 1 || keys[0] != want {
		t.Fatalf("keys = %v, want %s", keys, want)
	}
	rows, err := decodeLabelParquet(st.objects[keys[0]])
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows = %d err = %v", len(rows), err)
	}
	back, err := labelRowToEvent(rows[0])
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(back, ev) {
		t.Fatalf("round trip differs:\n%v\n%v", back, ev)
	}
	if rows[0].PredictionEventID != predEventA || rows[1].KafkaOffset != 11 {
		t.Fatalf("row = %+v", rows[1])
	}
	if o, ok := cm.at(3); !ok || o != 12 {
		t.Fatalf("committed = %d %v, want 12", o, ok)
	}
}

func TestGroundTruthMode_InvalidLabelStopsWithoutCommit(t *testing.T) {
	w, st, cm := labelWorker(t, 10)
	bad := labelEvent(tenantA, day1, nil)
	bad.PredictionEventId = "not-a-uuid"
	err := w.handleRecords(context.Background(), []*kgo.Record{labelRec(t, 0, 5, bad)})
	if !isInvalidRecord(err) || !strings.Contains(err.Error(), GroundTruthRawTopic) {
		t.Fatalf("err = %v", err)
	}
	if len(st.keys()) != 0 || cm.count() != 0 {
		t.Fatal("an invalid label must not be archived or committed")
	}
	// a PredictionEvent on the label topic is not a GroundTruthEvent with a
	// valid prediction_event_id either
	if _, err := decodeLabel([]byte("not protobuf at all \xff\xfe")); err == nil {
		t.Fatal("garbage decoded")
	}
}

func TestGroundTruthMode_EncodeRefusesMixedTenants(t *testing.T) {
	r1 := toLabelRow(labelEvent(tenantA, day1, nil), nil, GroundTruthRawTopic, 0, 1)
	r2 := toLabelRow(labelEvent("22222222-2222-4222-8222-222222222222", day1, nil), nil, GroundTruthRawTopic, 0, 2)
	if _, err := encodeLabelParquet([]labelRow{r1, r2}, tenantA); err == nil || !strings.Contains(err.Error(), "tenant isolation") {
		t.Fatalf("err = %v", err)
	}
}

func TestGroundTruthMode_ObjectKeyChecksTopicAndRoot(t *testing.T) {
	key := bufferKey{TenantID: tenantA, Date: "2026-10-04", Partition: 1}
	withRoot(t, GroundTruthRoot)
	if _, err := objectKey(key, PredictionsRawTopic, 1, 2); err == nil {
		t.Fatal("a predictions key under the label root must be refused")
	}
	withRoot(t, "")
	if _, err := objectKey(key, GroundTruthRawTopic, 1, 2); err == nil {
		t.Fatal("a label key under the predictions root must be refused")
	}
	if k, err := objectKey(key, PredictionsRawTopic, 1, 2); err != nil || strings.HasPrefix(k, GroundTruthRoot) {
		t.Fatalf("predictions key = %q %v", k, err)
	}
}

func TestGroundTruthMode_RetentionStaysUnderItsRoot(t *testing.T) {
	gt := func(tenant, date string) string { return GroundTruthRoot + archKey(tenant, date, "a.parquet") }
	m := newMemArchive(
		gt(tenantA, "2026-11-30"),                   // old label → deleted
		gt(tenantA, "2026-12-09"),                   // recent label → kept
		archKey(tenantA, "2026-11-30", "a.parquet"), // old prediction: not this worker's → untouched
	)
	withRoot(t, GroundTruthRoot)
	res, err := runPurge(context.Background(), staticPolicies{{TenantID: tenantA, RawArchiveDays: 7}}, m, purgeNow)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{archKey(tenantA, "2026-11-30", "a.parquet"), gt(tenantA, "2026-12-09")}
	sort.Strings(want)
	if got := m.remaining(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("remaining:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if res.Deleted != 1 {
		t.Fatalf("result = %+v", res)
	}
	// and the predictions worker never deletes label objects
	m2 := newMemArchive(gt(tenantA, "2026-11-30"), archKey(tenantA, "2026-11-30", "a.parquet"))
	withRoot(t, "")
	if _, err := runPurge(context.Background(), staticPolicies{{TenantID: tenantA, RawArchiveDays: 7}}, m2, purgeNow); err != nil {
		t.Fatal(err)
	}
	if got := m2.remaining(); len(got) != 1 || got[0] != gt(tenantA, "2026-11-30") {
		t.Fatalf("remaining = %v", got)
	}
}
