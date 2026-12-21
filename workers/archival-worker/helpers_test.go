package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/feature-drift-platform/workers/archival-worker/gen/eventsv1"
)

const (
	tenantA = "11111111-1111-4111-8111-111111111111"
	tenantB = "22222222-2222-4222-8222-222222222222"
	modelA  = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	verA    = "a1a1a1a1-a1a1-4a1a-8a1a-a1a1a1a1a1a1"

	// Obviously-fake test credentials (never real secrets).
	testAccessKey = "AKIDTESTONLYNOTREAL0001"
	testSecretKey = "test-only-secret-NOT-REAL-0123456789abcdef"
)

var day1 = time.Date(2026, 10, 4, 13, 14, 15, 123456789, time.UTC)

func fnum(v float64) *eventsv1.FeatureValue {
	return &eventsv1.FeatureValue{Kind: &eventsv1.FeatureValue_NumericValue{NumericValue: v}}
}
func fcat(v string) *eventsv1.FeatureValue {
	return &eventsv1.FeatureValue{Kind: &eventsv1.FeatureValue_CategoricalValue{CategoricalValue: v}}
}
func fbool(v bool) *eventsv1.FeatureValue {
	return &eventsv1.FeatureValue{Kind: &eventsv1.FeatureValue_BooleanValue{BooleanValue: v}}
}
func femb(v ...float64) *eventsv1.FeatureValue {
	return &eventsv1.FeatureValue{Kind: &eventsv1.FeatureValue_EmbeddingValue{EmbeddingValue: &eventsv1.EmbeddingValue{Values: v}}}
}

// fullEvent exercises every FeatureValue variant plus ground truth.
func fullEvent(tenant string, occurred time.Time, id string) *eventsv1.PredictionEvent {
	return &eventsv1.PredictionEvent{
		Metadata: &eventsv1.EventMetadata{
			EventId: id, TenantId: tenant, TraceId: "4bf92f3577b34da6a3ce929d0e0e4736",
			OccurredAt: timestamppb.New(occurred),
		},
		ModelId: modelA, ModelVersionId: verA,
		Features: map[string]*eventsv1.FeatureValue{
			"age": fnum(42.5), "country": fcat("IN"), "is_member": fbool(false), "embedding": femb(0.1, -2, 3e10),
		},
		Prediction: map[string]*eventsv1.FeatureValue{"score": fnum(0.87), "label": fcat("approve")},
		GroundTruth: &eventsv1.GroundTruth{
			Labels:     map[string]*eventsv1.FeatureValue{"label": fcat("deny")},
			ObservedAt: timestamppb.New(occurred.Add(time.Hour)),
		},
	}
}

func mustMarshal(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func rec(t *testing.T, partition int32, offset int64, ev *eventsv1.PredictionEvent) *kgo.Record {
	return &kgo.Record{Topic: PredictionsRawTopic, Partition: partition, Offset: offset, Value: mustMarshal(t, ev)}
}

// ---- fake object store ----

type memStore struct {
	mu       sync.Mutex
	objects  map[string][]byte
	puts     []string
	failures int // fail this many Puts before succeeding; -1 = always fail
	onPut    func(key string)
}

func newMemStore() *memStore { return &memStore{objects: map[string][]byte{}} }

func (m *memStore) Put(_ context.Context, key string, body []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.onPut != nil {
		m.onPut(key)
	}
	m.puts = append(m.puts, key)
	if m.failures != 0 {
		if m.failures > 0 {
			m.failures--
		}
		return errors.New("simulated object storage outage")
	}
	m.objects[key] = append([]byte(nil), body...)
	return nil
}

func (m *memStore) keys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ks []string
	for k := range m.objects {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// ---- fake committer ----

type memCommitter struct {
	mu      sync.Mutex
	commits []map[int32]int64
	latest  map[int32]int64
	err     error
}

func (c *memCommitter) Commit(_ context.Context, offs map[int32]int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	cp := map[int32]int64{}
	for p, o := range offs {
		cp[p] = o
	}
	c.commits = append(c.commits, cp)
	if c.latest == nil {
		c.latest = map[int32]int64{}
	}
	for p, o := range offs {
		c.latest[p] = o
	}
	return nil
}

func (c *memCommitter) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.commits)
}

func (c *memCommitter) at(p int32) (int64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	o, ok := c.latest[p]
	return o, ok
}

type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) logf(format string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(&l.b, format+"\n", args...)
}
func (l *logBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// testWorker builds a worker with fakes and an injectable clock; sleep
// is instant so retry tests run fast.
func testWorker(t *testing.T, maxEvents int, interval time.Duration) (*worker, *memStore, *memCommitter, *logBuf, *time.Time) {
	t.Helper()
	cfg := config{FlushMaxEvents: maxEvents, FlushInterval: interval, KafkaOperationTimeout: time.Second, UploadTimeout: time.Second}
	st, cm, lb := newMemStore(), &memCommitter{}, &logBuf{}
	w := newWorker(cfg, st, cm)
	now := day1
	w.now = func() time.Time { return now }
	w.sleep = func(ctx context.Context, d time.Duration) error { return ctx.Err() }
	w.logf = lb.logf
	return w, st, cm, lb, &now
}

func readObject(t *testing.T, body []byte) []archiveRow {
	t.Helper()
	rows, err := decodeParquet(body)
	if err != nil {
		t.Fatalf("read parquet: %v", err)
	}
	return rows
}

// ---- in-process S3-compatible fake (SIMULATED object storage) ----
//
// Implements the path-style subset of the S3 REST API the worker uses
// (HeadBucket, CreateBucket, PutObject, GetObject). It does not verify
// SigV4 signatures; it only records that an Authorization header was
// sent. It is a stand-in for MinIO, not a substitute for it.

type fakeS3 struct {
	mu          sync.Mutex
	buckets     map[string]map[string][]byte
	failPuts    int // -1 = always fail
	authHeaders int
	putCount    int // successful object PUTs
	srv         *httptest.Server

	// r8: ListObjectsV2 pages served and keys deleted, in order.
	listCalls int
	deletes   []string
}

func newFakeS3(t *testing.T) *fakeS3 {
	f := &fakeS3{buckets: map[string]map[string][]byte{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func s3Err(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, code)
}

func (f *fakeS3) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256") {
		f.authHeaders++
	}
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)
	bucket := parts[0]
	key := ""
	if len(parts) == 2 {
		key = parts[1]
	}
	objs, exists := f.buckets[bucket]
	switch {
	case key == "" && r.Method == http.MethodHead:
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	case key == "" && r.Method == http.MethodPut:
		if exists {
			s3Err(w, http.StatusConflict, "BucketAlreadyOwnedByYou")
			return
		}
		f.buckets[bucket] = map[string][]byte{}
		w.WriteHeader(http.StatusOK)
	case key != "" && r.Method == http.MethodPut:
		if !exists {
			s3Err(w, http.StatusNotFound, "NoSuchBucket")
			return
		}
		if f.failPuts != 0 {
			if f.failPuts > 0 {
				f.failPuts--
			}
			s3Err(w, http.StatusServiceUnavailable, "ServiceUnavailable")
			return
		}
		body, _ := io.ReadAll(r.Body)
		objs[key] = body
		f.putCount++
		w.Header().Set("ETag", `"fake"`)
		w.WriteHeader(http.StatusOK)
	case key != "" && r.Method == http.MethodGet:
		b, ok := objs[key]
		if !ok {
			s3Err(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		w.Write(b)
	case key == "" && r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
		// r8: ListObjectsV2, two keys per page so pagination is exercised.
		if !exists {
			s3Err(w, http.StatusNotFound, "NoSuchBucket")
			return
		}
		f.listCalls++
		prefix := r.URL.Query().Get("prefix")
		var keys []string
		for k := range objs {
			if strings.HasPrefix(k, prefix) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		start := 0
		if tok := r.URL.Query().Get("continuation-token"); tok != "" {
			start, _ = strconv.Atoi(tok)
		}
		end := start + 2
		if end > len(keys) {
			end = len(keys)
		}
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>%s</Name><Prefix>%s</Prefix><KeyCount>%d</KeyCount><MaxKeys>2</MaxKeys>`,
			bucket, html.EscapeString(prefix), end-start)
		if end < len(keys) {
			fmt.Fprintf(w, `<IsTruncated>true</IsTruncated><NextContinuationToken>%d</NextContinuationToken>`, end)
		} else {
			fmt.Fprint(w, `<IsTruncated>false</IsTruncated>`)
		}
		for _, k := range keys[start:end] {
			fmt.Fprintf(w, `<Contents><Key>%s</Key><Size>%d</Size></Contents>`, html.EscapeString(k), len(objs[k]))
		}
		fmt.Fprint(w, `</ListBucketResult>`)
	case key != "" && r.Method == http.MethodDelete:
		// r8: DeleteObject (missing keys are not an error, as in S3).
		delete(objs, key)
		f.deletes = append(f.deletes, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		s3Err(w, http.StatusNotImplemented, "NotImplemented")
	}
}

func (f *fakeS3) objects(bucket string) map[string][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string][]byte{}
	for k, v := range f.buckets[bucket] {
		out[k] = v
	}
	return out
}

func fakeS3Config(f *fakeS3) config {
	return config{
		S3Endpoint: f.srv.URL, S3Region: "us-east-1", Bucket: "fddp-raw-predictions",
		AccessKeyID: testAccessKey, SecretAccessKey: testSecretKey, ForcePathStyle: true,
		FlushMaxEvents: 100, FlushInterval: time.Minute, KafkaOperationTimeout: 5 * time.Second, UploadTimeout: 5 * time.Second,
	}
}

func (f *fakeS3) puts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.putCount
}
