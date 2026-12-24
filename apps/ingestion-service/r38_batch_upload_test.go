package main

// Task 38 (ADR-0028): batch upload without external services.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/parquet-go/parquet-go"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/feature-drift-platform/apps/ingestion-service/gen/eventsv1"
)

type fakeStore struct {
	files   map[string][]byte
	etags   map[string]string
	deleted []string
	err     error
	purged  time.Time
}

func newFakeStore() *fakeStore {
	return &fakeStore{files: map[string][]byte{}, etags: map[string]string{}}
}

func (s *fakeStore) put(key string, b []byte) { s.files[key], s.etags[key] = b, `"v1"` }

func (s *fakeStore) UploadLink(_ context.Context, key string, size int64, ttl time.Duration) (string, error) {
	return fmt.Sprintf("https://store.test/%s?size=%d&ttl=%s", key, size, ttl), s.err
}

func (s *fakeStore) Head(_ context.Context, key string) (int64, string, error) {
	if s.err != nil {
		return 0, "", s.err
	}
	b, ok := s.files[key]
	if !ok {
		return 0, "", errFileMissing
	}
	return int64(len(b)), s.etags[key], nil
}

func (s *fakeStore) Download(_ context.Context, key, etag string, w io.Writer) error {
	if s.err != nil {
		return s.err
	}
	b, ok := s.files[key]
	if !ok {
		return errFileMissing
	}
	if s.etags[key] != etag {
		return errFileChanged
	}
	_, err := w.Write(b)
	return err
}

func (s *fakeStore) Delete(_ context.Context, key string) error {
	s.deleted = append(s.deleted, key)
	delete(s.files, key)
	return nil
}

func (s *fakeStore) Purge(_ context.Context, cutoff time.Time) (int, error) {
	s.purged = cutoff
	return 0, nil
}

type fakeBatchRepo struct {
	jobs map[string]*batchJobRow // tenant + "/" + object key
	open int
}

func (f *fakeBatchRepo) JobByKey(_ context.Context, tenantID, key string) (*batchJobRow, error) {
	if j, ok := f.jobs[tenantID+"/"+key]; ok {
		return j, nil
	}
	return nil, ErrNotFound
}

func (f *fakeBatchRepo) JobByID(_ context.Context, tenantID, id string) (*batchJobRow, error) {
	for k, j := range f.jobs {
		if j.ID == id && strings.HasPrefix(k, tenantID+"/") {
			return j, nil
		}
	}
	return nil, ErrNotFound
}

func (f *fakeBatchRepo) CreateJob(_ context.Context, tenantID string, j newBatchJob, maxOpen int) (string, error) {
	if f.open >= maxOpen {
		return "", errTooManyOpenJobs
	}
	f.open++
	id := uuid.NewString()
	f.jobs[tenantID+"/"+j.ObjectKey] = &batchJobRow{ID: id, ModelID: j.ModelID, ModelVersionID: j.ModelVersionID, Status: "pending",
		Errors: json.RawMessage(`[]`), CreatedAt: time.Now()}
	return id, nil
}

func batchTestConfig() batchConfig {
	return batchConfig{IngestAPI: true, API: true, Worker: true, Bucket: "uploads-test", LinkTTL: 15 * time.Minute,
		MaxBytes: 1 << 20, MaxRows: 1000, MaxOpenJobs: 2, Lease: time.Minute, BlockRows: 10, Poll: time.Millisecond}
}

func batchEnv(t *testing.T) (*testEnv, *fakeStore, *fakeBatchRepo) {
	t.Helper()
	env := newTestEnv(t)
	st, repo := newFakeStore(), &fakeBatchRepo{jobs: map[string]*batchJobRow{}}
	env.handlers.batch = &batchAPI{repo: repo, store: st, cfg: batchTestConfig()}
	return env, st, repo
}

func call(t *testing.T, env *testEnv, method, path, key string, body any) (int, map[string]any, string) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	if key != "" {
		req.Header.Set("X-Api-Key", key)
	}
	rec := httptest.NewRecorder()
	env.server.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out, rec.Body.String()
}

const batchPath = "/v1/predictions/batch-upload"

func TestBatchAPI_LinkRegisterStatus(t *testing.T) {
	env, st, repo := batchEnv(t)
	code, out, raw := call(t, env, "POST", batchPath+"/files", rawKeyTenantA, map[string]any{"format": "csv", "size_bytes": 12})
	pointer, _ := out["pointer"].(string)
	if code != 201 || !strings.HasPrefix(pointer, "s3://uploads-test/uploads/"+tenantA+"/") || !strings.HasSuffix(pointer, ".csv") ||
		!strings.Contains(out["upload_url"].(string), "size=12&ttl=15m0s") || out["expires_at"] == nil {
		t.Fatalf("files: %d %s", code, raw)
	}
	reg := map[string]any{"model_id": modelA, "model_version_id": versionA, "pointer": pointer}
	if code, _, raw := call(t, env, "POST", batchPath, rawKeyTenantA, reg); code != 400 || !strings.Contains(raw, "no file has been uploaded") {
		t.Fatalf("before the upload: %d %s", code, raw)
	}
	key := strings.TrimPrefix(pointer, "s3://uploads-test/")
	st.put(key, []byte("features.age"))
	code, out, raw = call(t, env, "POST", batchPath, rawKeyTenantA, reg)
	id, _ := out["batch_job_id"].(string)
	if code != 202 || !isValidUUID(id) {
		t.Fatalf("register: %d %s", code, raw)
	}
	// the same request again: the same job, even once the file is gone
	delete(st.files, key)
	if code, out, raw := call(t, env, "POST", batchPath, rawKeyTenantA, reg); code != 202 || out["batch_job_id"] != id {
		t.Fatalf("again: %d %s", code, raw)
	}
	code, out, raw = call(t, env, "GET", batchPath+"/"+id, rawKeyTenantA, nil)
	if code != 200 || out["status"] != "pending" || out["rows_accepted"] != 0.0 || out["error_code"] != nil || out["model_version_id"] != versionA {
		t.Fatalf("status: %d %s", code, raw)
	}
	// another workspace: neither the job nor the file
	if code, _, _ := call(t, env, "GET", batchPath+"/"+id, rawKeyTenantB, nil); code != 404 {
		t.Fatalf("B reads A's job: %d", code)
	}
	if code, _, raw := call(t, env, "POST", batchPath, rawKeyTenantB, map[string]any{"model_id": modelB, "model_version_id": versionB, "pointer": pointer}); code != 400 || !strings.Contains(raw, badPointerMessage) {
		t.Fatalf("B registers A's file: %d %s", code, raw)
	}
	if code, _, _ := call(t, env, "GET", batchPath+"/files", rawKeyTenantA, nil); code != 404 {
		t.Fatalf("GET files: %d", code)
	}
	if len(repo.jobs) != 1 {
		t.Fatalf("%d jobs", len(repo.jobs))
	}
}

func TestBatchAPI_Refusals(t *testing.T) {
	env, st, repo := batchEnv(t)
	good := "s3://uploads-test/uploads/" + tenantA + "/" + uuid.NewString() + ".csv"
	st.put(strings.TrimPrefix(good, "s3://uploads-test/"), []byte("x"))
	for _, p := range []string{
		"", "uploads/x.csv", "https://example.test/x.csv", "gs://uploads-test/uploads/" + tenantA + "/" + uuid.NewString() + ".csv",
		strings.Replace(good, "uploads-test", "other-bucket", 1), strings.Replace(good, tenantA, tenantB, 1),
		strings.Replace(good, "/uploads/", "/uploads/../uploads/", 1), good + "/../x.csv", strings.Replace(good, ".csv", ".exe", 1),
		"s3://uploads-test/uploads/" + tenantA + "/------------------------------------.csv",
	} {
		if code, _, raw := call(t, env, "POST", batchPath, rawKeyTenantA, map[string]any{"model_id": modelA, "model_version_id": versionA, "pointer": p}); code != 400 || !strings.Contains(raw, badPointerMessage) {
			t.Errorf("pointer %q: %d %s", p, code, raw)
		}
	}
	for name, c := range map[string]struct {
		model, version string
		want           int
	}{"missing version": {modelA, missingV, 404}, "other model": {modelB, versionA, 404}, "other workspace": {modelB, versionB, 404}, "not a UUID": {"x", versionA, 400}} {
		if code, _, raw := call(t, env, "POST", batchPath, rawKeyTenantA, map[string]any{"model_id": c.model, "model_version_id": c.version, "pointer": good}); code != c.want {
			t.Errorf("%s: %d %s", name, code, raw)
		}
	}
	for _, b := range []any{map[string]any{"format": "xlsx", "size_bytes": 1}, map[string]any{"format": "csv", "size_bytes": 0},
		map[string]any{"format": "csv", "size_bytes": 1<<20 + 1}, map[string]any{"format": "csv", "size_bytes": "9"}, []int{1}} {
		if code, _, raw := call(t, env, "POST", batchPath+"/files", rawKeyTenantA, b); code != 400 {
			t.Errorf("files %v: %d %s", b, code, raw)
		}
	}
	env.mr.FlushAll()
	seedAPIKey(t, env.mr, rawKeyTenantA, "key-a", tenantA, false)
	dep := schemaFixture(versionA, modelA)
	dep.Status = statusDeprecated
	env.repo.rows[tenantA+"/"+versionA] = dep
	reg := map[string]any{"model_id": modelA, "model_version_id": versionA, "pointer": good}
	if code, _, raw := call(t, env, "POST", batchPath, rawKeyTenantA, reg); code != 400 || !strings.Contains(raw, "deprecated") {
		t.Errorf("deprecated: %d %s", code, raw)
	}
	env.mr.FlushAll()
	seedAPIKey(t, env.mr, rawKeyTenantA, "key-a", tenantA, false)
	env.repo.rows[tenantA+"/"+versionA] = schemaFixture(versionA, modelA)
	repo.open = 2
	if code, _, _ := call(t, env, "POST", batchPath, rawKeyTenantA, reg); code != 429 {
		t.Errorf("too many open jobs: %d", code)
	}
	repo.open = 0
	st.put(strings.TrimPrefix(good, "s3://uploads-test/"), make([]byte, 1<<20+1))
	if code, _, _ := call(t, env, "POST", batchPath, rawKeyTenantA, reg); code != 400 {
		t.Errorf("oversized file: %d", code)
	}
	st.err = errBoom
	if code, _, raw := call(t, env, "POST", batchPath, rawKeyTenantA, reg); code != 503 || strings.Contains(raw, "boom") {
		t.Errorf("store down: %d %s", code, raw)
	}
	repo.jobs[tenantA+"/"+strings.TrimPrefix(good, "s3://uploads-test/")] = &batchJobRow{ID: uuid.NewString(), ModelVersionID: missingV}
	if code, _, _ := call(t, env, "POST", batchPath, rawKeyTenantA, reg); code != 409 {
		t.Errorf("registered for another version: %d", code)
	}
}

func TestBatchAPI_KeyScopeAndSwitch(t *testing.T) {
	env, _, _ := batchEnv(t)
	const query = "fddp_test_query_only_key_0000000000000038"
	val, _ := json.Marshal(map[string]any{"id": "key-q", "tenant_id": tenantA, "scopes": []string{"query:read"}, "revoked": false})
	seed := func() {
		if err := env.mr.Set("apikey:"+hashForTest(query), string(val)); err != nil {
			t.Fatal(err)
		}
	}
	seed()
	ops := [][2]string{{"POST", batchPath + "/files"}, {"POST", batchPath}, {"GET", batchPath + "/" + uuid.NewString()}}
	for _, op := range ops {
		if code, _, _ := call(t, env, op[0], op[1], query, nil); code != 403 {
			t.Errorf("%v with query:read: %d", op, code)
		}
		if code, _, _ := call(t, env, op[0], op[1], "", nil); code != 401 {
			t.Errorf("%v without a key: %d", op, code)
		}
	}
	env.handlers.batch = nil
	for _, op := range ops {
		if code, _, _ := call(t, env, op[0], op[1], rawKeyTenantA, nil); code != 503 {
			t.Errorf("%v while not enabled: %d", op, code)
		}
	}
}

// ---- the worker ----

// fakeBatchFuncs keeps migration 0038's rules for one job in memory.
type fakeBatchFuncs struct {
	job                *claimedJob
	status, code       string
	attempt            int
	done               int64
	accepted, rejected int64
	errs               []storedError
	recordErr          func(next int64) error
	released           int
}

func (f *fakeBatchFuncs) Claim(context.Context, time.Duration) (*claimedJob, error) {
	if f.status != "pending" {
		return nil, nil
	}
	f.status = "running"
	f.attempt++
	j := *f.job
	j.Attempt, j.RowsDone = f.attempt, f.done
	return &j, nil
}

func (f *fakeBatchFuncs) Record(_ context.Context, j *claimedJob, from, next, accepted, rejected int64, errs []storedError) (bool, error) {
	if f.recordErr != nil {
		if err := f.recordErr(next); err != nil {
			return false, err
		}
	}
	if f.status != "running" || j.Attempt != f.attempt || f.done != from || accepted+rejected != next-from {
		return false, nil
	}
	f.done, f.accepted, f.rejected = next, f.accepted+accepted, f.rejected+rejected
	f.errs = append(f.errs, errs...)
	return true, nil
}

func (f *fakeBatchFuncs) Finish(_ context.Context, j *claimedJob, code string, errs []storedError) (bool, error) {
	if f.status != "running" || j.Attempt != f.attempt {
		return false, nil
	}
	f.status, f.code = "completed", code
	if code != "" {
		f.status = "failed"
	}
	f.errs = append(f.errs, errs...)
	return true, nil
}

func (f *fakeBatchFuncs) Release(context.Context, *claimedJob) error {
	f.released++
	f.status = "pending"
	return nil
}

type fakeBlocks struct {
	keys   [][]byte
	events []*eventsv1.PredictionEvent
	blocks []int
	err    error
}

func (p *fakeBlocks) PublishBlock(_ context.Context, key []byte, values [][]byte, headers map[string]string) error {
	if p.err != nil {
		return p.err
	}
	p.blocks = append(p.blocks, len(values))
	for _, v := range values {
		var e eventsv1.PredictionEvent
		if err := proto.Unmarshal(v, &e); err != nil {
			return err
		}
		if headers["trace_id"] != e.Metadata.TraceId {
			return errors.New("trace_id header")
		}
		p.keys, p.events = append(p.keys, key), append(p.events, &e)
	}
	return nil
}

type workerTest struct {
	w   *batchWorker
	db  *fakeBatchFuncs
	st  *fakeStore
	pub *fakeBlocks
}

func newWorkerTest(ext string, file []byte) *workerTest {
	key := uploadPrefix + tenantA + "/" + uuid.NewString() + "." + ext
	st := newFakeStore()
	st.put(key, file)
	db := &fakeBatchFuncs{status: "pending", job: &claimedJob{ID: uuid.NewString(), TenantID: tenantA, ObjectKey: key, ETag: `"v1"`,
		SizeBytes: int64(len(file)), Found: true, Schema: *schemaFixture(versionA, modelA)}}
	db.job.Schema.Status = "active"
	pub := &fakeBlocks{}
	return &workerTest{db: db, st: st, pub: pub,
		w: &batchWorker{db: db, store: st, publisher: pub, cfg: batchTestConfig(), now: time.Now}}
}

func (x *workerTest) once(t *testing.T) error {
	t.Helper()
	worked, err := x.w.once(context.Background())
	if !worked {
		t.Fatalf("no job was claimed (%v)", err)
	}
	return err
}

const csvHeader = "features.age,features.country,features.is_member,features.embedding,prediction.score,prediction.label,ground_truth.label\n"

func TestBatchWorker_CSVGoodAndBadRows(t *testing.T) {
	x := newWorkerTest("csv", []byte("\ufeff"+csvHeader+
		`42,IN,True,"[0.1, 0.2]",0.87,approve,approve`+"\n"+ // 1 good
		`-1.5e2,"a,""b""",false,[3],0,x,`+"\n"+ // 2 good, no label
		`forty,IN,true,[1],0.5,approve,`+"\n"+ // 3 not a number
		`42,IN,true,[1],0.5,approve`+"\n"+ // 4 a column short
		`,IN,true,[1],0.5,approve,`+"\n"+ // 5 missing required
		`42,IN,1,[1],0.5,approve,`+"\n"+ // 6 a number for a boolean
		`42,IN,true,"[1,null]",0.5,approve,`+"\n"+ // 7 null in the array
		"42,\xff,true,[1],0.5,approve,\n"+ // 8 not UTF-8
		`0x10,IN,true,[1],0.5,approve,`+"\n"+ // 9 not a JSON number
		`7,007,true,[1],1,yes,no`+"\n")) // 10 good: declared string stays text
	if err := x.once(t); err != nil {
		t.Fatal(err)
	}
	if x.db.status != "completed" || x.db.accepted != 3 || x.db.rejected != 7 || len(x.pub.events) != 3 {
		t.Fatalf("%s: accepted %d, rejected %d, events %d, errors %+v", x.db.status, x.db.accepted, x.db.rejected, len(x.pub.events), x.db.errs)
	}
	var rows []string
	for _, e := range x.db.errs {
		rows = append(rows, fmt.Sprintf("%d %s: %s", *e.Row, e.Field, e.Message))
	}
	want := []string{
		"3 features.age: expected number",
		"4 row: the row does not have the same number of columns as the header",
		"5 features.age: is required by the model version's schema",
		"6 features.is_member: expected boolean, got number",
		"7 features.embedding: number-array element 1: value must be a number",
		"8 features.country: is not UTF-8 text",
		"9 features.age: expected number",
	}
	if strings.Join(rows, "\n") != strings.Join(want, "\n") {
		t.Fatalf("errors:\n%s\nwant:\n%s", strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}
	a, b, c := x.pub.events[0], x.pub.events[1], x.pub.events[2]
	if a.Metadata.TenantId != tenantA || a.ModelVersionId != versionA || a.ModelId != modelA || a.Features["age"].GetNumericValue() != 42 ||
		!a.Features["is_member"].GetBooleanValue() || len(a.Features["embedding"].GetEmbeddingValue().Values) != 2 || a.GroundTruth.Labels["label"].GetCategoricalValue() != "approve" {
		t.Fatalf("event 1: %v", a)
	}
	if b.Features["age"].GetNumericValue() != -150 || b.Features["country"].GetCategoricalValue() != `a,"b"` || b.GroundTruth != nil {
		t.Fatalf("event 2: %v", b)
	}
	if c.Features["country"].GetCategoricalValue() != "007" || c.Metadata.EventId != batchEventID(x.db.job.ID, 10) {
		t.Fatalf("event 3: %v", c)
	}
	if string(x.pub.keys[0]) != string(partitionKey(tenantA, modelA)) {
		t.Fatal("not the predictions' partition key")
	}
	if len(x.st.deleted) != 1 || x.st.deleted[0] != x.db.job.ObjectKey {
		t.Fatalf("deleted %v", x.st.deleted)
	}
}

func parquetFile(t *testing.T, rows any) []byte {
	t.Helper()
	var buf bytes.Buffer
	var err error
	switch r := rows.(type) {
	case []pqRow:
		err = parquet.Write(&buf, r)
	case []pqNested:
		err = parquet.Write(&buf, r)
	case []pqTime:
		err = parquet.Write(&buf, r)
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type pqRow struct {
	Age       *float64  `parquet:"features.age,optional"`
	Country   string    `parquet:"features.country,dict"`
	Member    bool      `parquet:"features.is_member"`
	Embedding []float32 `parquet:"features.embedding,list"`
	Score     int64     `parquet:"prediction.score"`
	Label     string    `parquet:"prediction.label"`
	Truth     *string   `parquet:"ground_truth.label,optional"`
}

type pqNested struct {
	Features struct {
		Age       uint32    `parquet:"age"`
		Country   string    `parquet:"country"`
		Member    bool      `parquet:"is_member"`
		Embedding []float64 `parquet:"embedding"`
	} `parquet:"features"`
	Prediction struct {
		Score float64 `parquet:"score"`
		Label string  `parquet:"label"`
	} `parquet:"prediction"`
}

type pqTime struct {
	Age       time.Time `parquet:"features.age,timestamp"`
	Country   string    `parquet:"features.country"`
	Member    bool      `parquet:"features.is_member"`
	Embedding []float64 `parquet:"features.embedding"`
	Score     float64   `parquet:"prediction.score"`
	Label     string    `parquet:"prediction.label"`
}

func TestBatchWorker_Parquet(t *testing.T) {
	age, truth := 41.5, "approve"
	rows := make([]pqRow, 150)
	for i := range rows {
		rows[i] = pqRow{Age: &age, Country: "IN", Member: i%2 == 0, Embedding: []float32{0.5, float32(i)}, Score: int64(i), Label: "approve"}
	}
	rows[1].Truth = &truth
	rows[70].Age = nil       // missing
	rows[71].Embedding = nil // missing
	x := newWorkerTest("parquet", parquetFile(t, rows))
	if err := x.once(t); err != nil {
		t.Fatal(err)
	}
	if x.db.status != "completed" || x.db.accepted != 148 || x.db.rejected != 2 || *x.db.errs[0].Row != 71 || x.db.errs[0].Field != "features.age" || x.db.errs[1].Field != "features.embedding" {
		t.Fatalf("%s %s: accepted %d, rejected %d, errors %+v", x.db.status, x.db.code, x.db.accepted, x.db.rejected, x.db.errs)
	}
	e := x.pub.events[1]
	if e.Features["age"].GetNumericValue() != 41.5 || e.Features["country"].GetCategoricalValue() != "IN" || e.Features["is_member"].GetBooleanValue() ||
		e.Features["embedding"].GetEmbeddingValue().Values[1] != 1 || e.Prediction["score"].GetNumericValue() != 1 || e.GroundTruth.Labels["label"].GetCategoricalValue() != "approve" {
		t.Fatalf("event 2: %v", e)
	}

	var n pqNested
	n.Features.Age, n.Features.Country, n.Features.Embedding, n.Prediction.Label = 4_000_000_000, "IN", []float64{1}, "x"
	x = newWorkerTest("parquet", parquetFile(t, []pqNested{n}))
	if err := x.once(t); err != nil || x.db.accepted != 1 || x.pub.events[0].Features["age"].GetNumericValue() != 4_000_000_000 {
		t.Fatalf("nested groups: %v %s %+v", err, x.db.code, x.db.errs)
	}
}

func TestBatchWorker_FileRefusedBeforeAnyRow(t *testing.T) {
	row := "1,IN,true,[1],0.5,approve,\n"
	good := parquetFile(t, []pqTime{{}})
	cases := []struct {
		name, ext, file, code, field string
	}{
		{"empty", "csv", "", "unreadable_file", "file"},
		{"unknown column", "csv", strings.Replace(csvHeader, "features.age", "age", 1) + row, "invalid_columns", "age"},
		{"undeclared column", "csv", strings.Replace(csvHeader, "features.age", "features.agee", 1) + row, "invalid_columns", "features.agee"},
		{"missing column", "csv", "features.age,prediction.score,prediction.label\n1,1,x\n", "invalid_columns", "features.country"},
		{"column twice", "csv", strings.Replace(csvHeader, "features.country", "features.age", 1) + row, "invalid_columns", "features.age"},
		{"too many rows", "csv", csvHeader + strings.Repeat(row, 1001), "too_many_rows", "file"},
		{"not Parquet", "parquet", csvHeader + row, "unreadable_file", "file"},
		{"truncated Parquet", "parquet", string(good[:len(good)/2]), "unreadable_file", "file"},
		{"timestamp column", "parquet", string(good), "invalid_columns", "features.age"},
	}
	for _, c := range cases {
		x := newWorkerTest(c.ext, []byte(c.file))
		if err := x.once(t); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		if x.db.status != "failed" || x.db.code != c.code || len(x.db.errs) == 0 || x.db.errs[0].Field != c.field || x.db.errs[0].Row != nil || len(x.pub.events) != 0 || len(x.st.deleted) != 1 {
			t.Errorf("%s: %s %s %+v, events %d, deleted %v", c.name, x.db.status, x.db.code, x.db.errs, len(x.pub.events), x.st.deleted)
		}
	}
	for code, change := range map[string]func(*workerTest){
		"file_missing":              func(x *workerTest) { x.st.files = map[string][]byte{} },
		"file_changed":              func(x *workerTest) { x.st.etags[x.db.job.ObjectKey] = `"v2"` },
		"model_version_unavailable": func(x *workerTest) { x.db.job.Schema.Status = statusDeprecated },
	} {
		x := newWorkerTest("csv", []byte(csvHeader+row))
		change(x)
		if err := x.once(t); err != nil || x.db.status != "failed" || x.db.code != code || len(x.pub.events) != 0 {
			t.Errorf("%s: %v %s %s", code, err, x.db.status, x.db.code)
		}
	}
}

// Damaged Parquet bytes never crash the worker, whatever they decode to.
func TestBatchWorker_DamagedParquetNeverPanics(t *testing.T) {
	rows := make([]pqRow, 40)
	for i := range rows {
		rows[i] = pqRow{Country: "IN", Embedding: []float32{1, 2}, Label: "x"}
	}
	good := parquetFile(t, rows)
	for i := 0; i < len(good); i += 7 {
		bad := bytes.Clone(good)
		bad[i] ^= 0xff
		x := newWorkerTest("parquet", bad)
		if err := x.once(t); err != nil {
			t.Fatalf("byte %d: %v", i, err)
		}
		if x.db.status != "completed" && x.db.status != "failed" {
			t.Fatalf("byte %d: %s", i, x.db.status)
		}
	}
}

func csvRowsFile(n int) []byte {
	var b strings.Builder
	b.WriteString(csvHeader)
	for i := range n {
		fmt.Fprintf(&b, "%d,IN,true,[1],0.5,approve,\n", i)
	}
	return []byte(b.String())
}

// A crash after a block reached Kafka but before its progress was saved
// sends that block again, with the same event ids, and nothing else.
func TestBatchWorker_CrashResendsOneBlock(t *testing.T) {
	x := newWorkerTest("csv", csvRowsFile(35))
	x.db.recordErr = func(next int64) error {
		if next == 20 {
			return errBoom
		}
		return nil
	}
	if err := x.once(t); !errors.Is(err, errBoom) || x.db.released != 1 || x.db.done != 10 || len(x.st.deleted) != 0 {
		t.Fatalf("crash: %v, released %d, done %d", err, x.db.released, x.db.done)
	}
	x.db.recordErr = nil
	if err := x.once(t); err != nil || x.db.status != "completed" || x.db.accepted != 35 || x.db.rejected != 0 {
		t.Fatalf("resumed: %v %s %d", err, x.db.status, x.db.accepted)
	}
	seen := map[string]int{}
	for _, e := range x.pub.events {
		seen[e.Metadata.EventId]++
	}
	twice := 0
	for i := int64(1); i <= 35; i++ {
		switch n := seen[batchEventID(x.db.job.ID, i)]; {
		case n == 2 && i > 10 && i <= 20:
			twice++
		case n != 1:
			t.Errorf("row %d sent %d times", i, n)
		}
	}
	if twice != 10 || len(seen) != 35 {
		t.Fatalf("%d rows twice, %d distinct", twice, len(seen))
	}
}

func TestBatchWorker_OutagesAndTakeover(t *testing.T) {
	x := newWorkerTest("csv", csvRowsFile(5))
	x.pub.err = errBoom
	if err := x.once(t); !errors.Is(err, errBoom) || x.db.released != 1 || x.db.accepted != 0 {
		t.Fatalf("Kafka down: %v", err)
	}
	x.pub.err = nil
	x.st.err = errBoom
	if err := x.once(t); !errors.Is(err, errBoom) || x.db.released != 2 {
		t.Fatalf("store down: %v", err)
	}
	x.st.err = nil
	// another worker claims the job while this one is busy: this one stops
	x.db.recordErr = func(next int64) error {
		if next == 5 {
			x.db.attempt++
		}
		return nil
	}
	if err := x.once(t); err != nil || x.db.status != "running" || x.db.accepted != 0 || len(x.st.deleted) != 0 {
		t.Fatalf("taken over: %v %s", err, x.db.status)
	}
	if x.w.now().Sub(x.st.purged) < 7*24*time.Hour-time.Minute {
		t.Fatalf("cleanup cutoff %s", x.st.purged)
	}
}

type slowStore struct {
	*fakeStore
	delay time.Duration
}

func (s slowStore) Download(ctx context.Context, key, etag string, w io.Writer) error {
	time.Sleep(s.delay)
	return s.fakeStore.Download(ctx, key, etag, w)
}

func TestBatchWorker_SlowDownloadStaysAliveAndLargeRowsAreBounded(t *testing.T) {
	x := newWorkerTest("csv", csvRowsFile(3))
	x.w.store, x.w.cfg.Lease = slowStore{x.st, 200 * time.Millisecond}, 40*time.Millisecond
	beats := 0
	x.db.recordErr = func(next int64) error {
		if next == 0 {
			beats++
		}
		return nil
	}
	if err := x.once(t); err != nil || x.db.accepted != 3 || beats < 3 {
		t.Fatalf("%v, accepted %d, %d heartbeats", err, x.db.accepted, beats)
	}

	var b strings.Builder
	b.WriteString(csvHeader)
	for range 20 {
		b.WriteString("1," + strings.Repeat("x", 800_000) + ",true,[1],0.5,approve,\n")
	}
	b.WriteString("1," + strings.Repeat("x", maxEventBytes) + ",true,[1],0.5,approve,\n")
	x = newWorkerTest("csv", []byte(b.String()))
	x.w.cfg.BlockRows = 500
	if err := x.once(t); err != nil || x.db.accepted != 20 || x.db.rejected != 1 || x.db.errs[0].Field != "row" || len(x.pub.blocks) != 2 || x.pub.blocks[0] != 11 {
		t.Fatalf("%v, accepted %d, rejected %d, blocks %v", err, x.db.accepted, x.db.rejected, x.pub.blocks)
	}
}

func TestBatchWorker_ErrorsAreBoundedAndNameNoValue(t *testing.T) {
	logs := captureLogs(t)
	x := newWorkerTest("csv", []byte(csvHeader+strings.Repeat("s3cr3t-value,IN,true,[1],0.5,approve,\n", 60)))
	if err := x.once(t); err != nil || x.db.rejected != 60 {
		t.Fatalf("%v, rejected %d", err, x.db.rejected)
	}
	b, _ := json.Marshal(x.db.errs)
	if strings.Contains(string(b), "s3cr3t") || strings.Contains(logs.String(), "s3cr3t") {
		t.Fatal("a value reached the errors or the log")
	}
	if got := printable("a\x00b\u202e" + strings.Repeat("é", 300)); strings.ContainsAny(got, "\x00\u202e") || len([]rune(got)) != 201 {
		t.Fatalf("printable: %q", got)
	}
	// no prediction schema: the cells decide the type
	for cell, want := range map[string]valueKind{"1.5": kindNumber, "TRUE": kindBoolean, "[1,2]": kindNumberArray, "abc": kindString, `{"a":1}`: kindString, "null": kindString} {
		if v, msg := parseCell(cell, 0); msg != "" || v.kind != want {
			t.Errorf("%s: %v %s", cell, v.kind, msg)
		}
	}
}

// ---- store and settings ----

func TestBatchStore_LinkIsSignedForOneFile(t *testing.T) {
	c := batchTestConfig()
	c.S3Endpoint, c.S3PublicEndpoint, c.S3Region, c.ForcePathStyle = "http://minio:9000", "https://files.example.test", "us-east-1", true
	c.AccessKeyID, c.SecretAccessKey = "id", "very-secret"
	link, err := newS3Store(c).UploadLink(context.Background(), "uploads/t/f.csv", 1234, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || u.Host != "files.example.test" || u.Path != "/uploads-test/uploads/t/f.csv" {
		t.Fatalf("link %s (%v)", link, err)
	}
	q := u.Query()
	if q.Get("X-Amz-Expires") != "900" || q.Get("X-Amz-SignedHeaders") != "content-length;host" || strings.Contains(link, "very-secret") {
		t.Fatalf("expires %q, signed headers %q", q.Get("X-Amz-Expires"), q.Get("X-Amz-SignedHeaders"))
	}
}

func TestBatchStore_DownloadHeadPurge(t *testing.T) {
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete:
			deleted = append(deleted, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Query().Get("list-type") == "2":
			fmt.Fprint(w, `<ListBucketResult><IsTruncated>false</IsTruncated>
				<Contents><Key>uploads/t/old.csv</Key><LastModified>2026-01-01T00:00:00Z</LastModified></Contents>
				<Contents><Key>uploads/t/new.csv</Key><LastModified>2026-12-20T00:00:00Z</LastModified></Contents></ListBucketResult>`)
		case strings.HasSuffix(r.URL.Path, "missing.csv"):
			w.WriteHeader(http.StatusNotFound)
		case r.Header.Get("If-Match") != "" && r.Header.Get("If-Match") != `"v1"`:
			w.WriteHeader(http.StatusPreconditionFailed)
		default:
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Content-Length", "3")
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, "abc")
			}
		}
	}))
	defer srv.Close()
	c := batchTestConfig()
	c.S3Endpoint, c.S3PublicEndpoint, c.S3Region, c.ForcePathStyle, c.AccessKeyID, c.SecretAccessKey = srv.URL, srv.URL, "us-east-1", true, "id", "s"
	st, ctx := newS3Store(c), context.Background()
	if n, etag, err := st.Head(ctx, "uploads/t/a.csv"); n != 3 || etag != `"v1"` || err != nil {
		t.Fatalf("head: %d %s %v", n, etag, err)
	}
	if _, _, err := st.Head(ctx, "uploads/t/missing.csv"); !errors.Is(err, errFileMissing) {
		t.Fatalf("head missing: %v", err)
	}
	var b bytes.Buffer
	if err := st.Download(ctx, "uploads/t/a.csv", `"v1"`, &b); err != nil || b.String() != "abc" {
		t.Fatalf("download: %q %v", b.String(), err)
	}
	if err := st.Download(ctx, "uploads/t/a.csv", `"v0"`, io.Discard); !errors.Is(err, errFileChanged) {
		t.Fatalf("changed: %v", err)
	}
	if err := st.Download(ctx, "uploads/t/missing.csv", `"v1"`, io.Discard); !errors.Is(err, errFileMissing) {
		t.Fatalf("missing: %v", err)
	}
	if n, err := st.Purge(ctx, time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)); n != 1 || err != nil || len(deleted) != 1 || !strings.HasSuffix(deleted[0], "old.csv") {
		t.Fatalf("purge: %d %v %v", n, err, deleted)
	}
}

func TestBatchConfig(t *testing.T) {
	env := func(kv ...string) func(string) string {
		m := map[string]string{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return func(k string) string { return m[k] }
	}
	c, err := batchConfigFromEnv(env())
	if err != nil || !c.IngestAPI || c.API || c.Worker {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	c, err = batchConfigFromEnv(env("BATCH_UPLOAD_ENABLED", "true", "BATCH_UPLOAD_WORKER_ENABLED", "true", "S3_ENDPOINT", "http://localhost:9000/",
		"S3_ACCESS_KEY_ID", "id", "S3_SECRET_ACCESS_KEY", "s", "BATCH_UPLOAD_POSTGRES_PASSWORD", "p"))
	if err != nil || c.S3PublicEndpoint != "http://localhost:9000" || !c.ForcePathStyle || c.LinkTTL != 15*time.Minute || c.MaxBytes != 100<<20 ||
		c.WorkerDB.User != "fddp_batch_upload" || c.ArchiveBucket != "fddp-raw-predictions" || c.Lease != 2*time.Minute || c.BlockRows != 500 || c.MaxRows != 1_000_000 {
		t.Fatalf("enabled: %v", err)
	}
	_, err = batchConfigFromEnv(env("BATCH_UPLOAD_ENABLED", "true", "BATCH_UPLOAD_WORKER_ENABLED", "true", "S3_ACCESS_KEY_ID", "hunter2", "S3_ENDPOINT", "http://hunter2@x",
		"BATCH_UPLOAD_BUCKET", "No", "ARCHIVE_BUCKET", "No", "BATCH_UPLOAD_LINK_TTL", "2h", "BATCH_UPLOAD_MAX_BYTES", "0", "BATCH_UPLOAD_BLOCK_ROWS", "9999", "BATCH_UPLOAD_LEASE", "1s"))
	for _, k := range []string{"S3_SECRET_ACCESS_KEY", "S3_ENDPOINT", "BATCH_UPLOAD_BUCKET", "ARCHIVE_BUCKET", "BATCH_UPLOAD_LINK_TTL", "BATCH_UPLOAD_MAX_BYTES", "BATCH_UPLOAD_BLOCK_ROWS", "BATCH_UPLOAD_LEASE"} {
		if err == nil || !strings.Contains(err.Error(), k) {
			t.Errorf("no problem reported for %s: %v", k, err)
		}
	}
	if err != nil && strings.Contains(err.Error(), "hunter2") {
		t.Error("a credential in the message")
	}
	for _, kv := range [][]string{{"INGEST_API_ENABLED", "false"}, {"INGEST_API_ENABLED", "false", "BATCH_UPLOAD_ENABLED", "true", "BATCH_UPLOAD_WORKER_ENABLED", "true"}} {
		if _, err := batchConfigFromEnv(env(kv...)); err == nil {
			t.Errorf("%v accepted", kv)
		}
	}
}
