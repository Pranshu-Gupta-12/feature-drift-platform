package main

// Task 39C (ADR-0031): the export operations, the worker and the file, with
// fakes; the real databases are in r39c_export_integration_test.go.

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

const exportID = "e1e1e1e1-e1e1-4e1e-8e1e-e1e1e1e1e1e1"

type memFiles struct {
	m   map[string][]byte
	err error
}

func (f *memFiles) Put(_ context.Context, k string, b []byte) error {
	if f.err != nil {
		return f.err
	}
	f.m[k] = b
	return nil
}
func (f *memFiles) Open(_ context.Context, k string) (io.ReadCloser, int64, bool, error) {
	b, ok := f.m[k]
	if !ok || f.err != nil {
		return nil, 0, false, f.err
	}
	return io.NopCloser(bytes.NewReader(b)), int64(len(b)), true, nil
}
func (f *memFiles) Delete(_ context.Context, k string) error { delete(f.m, k); return f.err }

type fakeExports struct {
	reqs []exportRequest
	job  *exportJob
	err  error
}

func (f *fakeExports) Create(_ context.Context, _ *authmiddleware.Principal, r exportRequest) (*exportJob, error) {
	f.reqs = append(f.reqs, r)
	return f.job, f.err
}
func (f *fakeExports) Get(_ context.Context, tenantID, id string) (*exportJob, error) {
	if f.err != nil {
		return nil, f.err
	}
	if tenantID != tenantA || id != exportID {
		return nil, errExportNotFound
	}
	return f.job, nil
}

func exportServer(t *testing.T, p *authmiddleware.Principal, repo exportRepository, files fileStore) string {
	t.Helper()
	hd := newHandlers(&fakeVersions{}, &fakeMetrics{}, policyForTests())
	hd.now = func() time.Time { return fixedNow }
	if repo != nil {
		hd.exports = &exportAPI{repo: repo, files: files}
	}
	srv := httptest.NewServer(newServer(hd, stubAuth{p}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func postExport(t *testing.T, url, body string) (int, string) {
	t.Helper()
	resp, err := testClient.Post(url+"/v1/export/drift", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestR39C_ParseExportRequest(t *testing.T) {
	today := time.Date(2026, 10, 7, 0, 0, 0, 0, time.UTC)
	v := `"model_version_id":"` + versionA + `"`
	q, errs := parseExportRequest([]byte(`{`+v+`}`), today)
	if errs != nil || q.Resolution != "1d" || q.VersionID != versionA || !q.To.Equal(today) ||
		q.From.Format(dayFormat) != "2025-10-08" || q.Features != nil || q.Metrics != nil {
		t.Fatalf("defaults: %+v %v", q, errs)
	}
	q, errs = parseExportRequest([]byte(`{`+v+`,"resolution":"1h","from":"2026-10-01","to":"2026-10-02","feature_names":["b","a","b"],"metric_types":["psi"]}`), today)
	if errs != nil || q.Resolution != "1h" || strings.Join(q.Features, ",") != "b,a" || strings.Join(q.Metrics, ",") != "psi" {
		t.Fatalf("all fields: %+v %v", q, errs)
	}
	// 366 days are the most, both ends included.
	if _, errs := parseExportRequest([]byte(`{`+v+`,"from":"2025-10-07","to":"2026-10-07"}`), today); errs != nil {
		t.Fatalf("366 days: %v", errs)
	}
	if _, errs := parseExportRequest([]byte(`{`+v+`,"metric_types":["accuracy","rmse","cusum_mae"]}`), today); errs != nil {
		t.Fatalf("daily metrics: %v", errs)
	}
	for body, field := range map[string]string{
		``:                              "body",
		`[]`:                            "body",
		`{` + v + `} {}`:                "body",
		`{` + v + `,"raw":1}`:           "body",
		`{}`:                            "model_version_id",
		`{"model_version_id":"x"}`:      "model_version_id",
		`{` + v + `,"resolution":"5m"}`: "resolution",
		`{` + v + `,"from":"2026-10-07T00:00:00Z"}`:                "from",
		`{` + v + `,"to":"yesterday"}`:                             "to",
		`{` + v + `,"to":"2026-10-08"}`:                            "to",
		`{` + v + `,"from":"2026-10-06","to":"2026-10-05"}`:        "from",
		`{` + v + `,"from":"2025-10-06","to":"2026-10-07"}`:        "from",
		`{` + v + `,"feature_names":[]}`:                           "feature_names",
		`{` + v + `,"feature_names":[""]}`:                         "feature_names",
		`{` + v + `,"metric_types":[]}`:                            "metric_types",
		`{` + v + `,"metric_types":["raw"]}`:                       "metric_types",
		`{` + v + `,"resolution":"1h","metric_types":["rmse"]}`:    "metric_types",
		`{` + v + `,"resolution":"1h","metric_types":["psi","x"]}`: "metric_types",
	} {
		if _, errs := parseExportRequest([]byte(body), today); len(errs) != 1 || errs[0].Field != field {
			t.Errorf("%s: %v, want one error on %s", body, errs, field)
		}
	}
	many, _ := json.Marshal(func() (s []string) {
		for i := 0; i < 51; i++ {
			s = append(s, "f"+strings.Repeat("x", i))
		}
		return
	}())
	if _, errs := parseExportRequest([]byte(`{`+v+`,"feature_names":`+string(many)+`}`), today); len(errs) != 1 {
		t.Fatalf("51 names: %v", errs)
	}
}

func TestR39C_ExportWhoMay(t *testing.T) {
	ok := &fakeExports{job: &exportJob{JobID: exportID, Status: "pending"}}
	body := `{"model_version_id":"` + versionA + `"}`
	for role, want := range map[string]int{"owner": 202, "admin": 202, "ml_engineer": 202, "viewer": 202, "billing_admin": 403, "": 403} {
		if code, b := postExport(t, exportServer(t, oidcPrincipal(role), ok, nil), body); code != want {
			t.Errorf("%q: %d %s, want %d", role, code, b, want)
		}
	}
	n := len(ok.reqs)
	if code, _ := postExport(t, exportServer(t, keyPrincipal(queryReadScope), ok, nil), body); code != 401 || len(ok.reqs) != n {
		t.Fatalf("API key: %d", code)
	}
	if code, _ := postExport(t, exportServer(t, nil, ok, nil), body); code != 401 {
		t.Fatalf("no credential: %d", code)
	}
	if code, b := postExport(t, exportServer(t, oidcPrincipal("viewer"), nil, nil), body); code != 503 || !strings.Contains(b, msgExportsOff) {
		t.Fatalf("off: %d %s", code, b)
	}
}

func TestR39C_ExportErrors(t *testing.T) {
	body := `{"model_version_id":"` + versionA + `"}`
	for err, want := range map[error]int{errVersionNotFound: 404, errTooManyExports: 429, errors.New("db host secret"): 500} {
		code, b := postExport(t, exportServer(t, oidcPrincipal("viewer"), &fakeExports{err: err}, nil), body)
		if code != want || strings.Contains(b, "secret") {
			t.Errorf("%v: %d %s", err, code, b)
		}
	}
	repo := &fakeExports{}
	if code, _ := postExport(t, exportServer(t, oidcPrincipal("viewer"), repo, nil), `{"model_version_id":"`+strings.Repeat("x", maxExportBody)+`"}`); code != 400 || len(repo.reqs) != 0 {
		t.Fatalf("large body: %d", code)
	}
}

func TestR39C_StatusAndDownload(t *testing.T) {
	later, before := fixedNow.Add(time.Hour), fixedNow.Add(-time.Hour)
	code5 := "too_many_rows"
	files := &memFiles{m: map[string][]byte{"k": []byte("a,b\n")}}
	path := "/v1/export/drift/" + exportID
	for name, c := range map[string]struct {
		job  exportJob
		want int
	}{
		"pending":   {exportJob{Status: "pending"}, 409},
		"running":   {exportJob{Status: "running"}, 409},
		"failed":    {exportJob{Status: "failed", Error: &code5}, 409},
		"completed": {exportJob{Status: "completed", ExpiresAt: &later, objectKey: "k"}, 200},
		"past":      {exportJob{Status: "completed", ExpiresAt: &before, objectKey: "k"}, 410},
		"gone":      {exportJob{Status: "completed", ExpiresAt: &later, objectKey: "other"}, 410},
		"expired":   {exportJob{Status: "expired", ExpiresAt: &before}, 410},
	} {
		j := c.job
		j.JobID = exportID
		url := exportServer(t, oidcPrincipal("viewer"), &fakeExports{job: &j}, files)
		code, _, b := do(t, url, http.MethodGet, path, nil)
		if code != 200 || !strings.Contains(b, `"status":"`+j.Status+`"`) || strings.Contains(b, "object") {
			t.Errorf("%s status: %d %s", name, code, b)
		}
		code, h, b := do(t, url, http.MethodGet, path+"/download", nil)
		if code != c.want {
			t.Errorf("%s download: %d %s, want %d", name, code, b, c.want)
		}
		if code == 200 && (b != "a,b\n" || h.Get("Content-Type") != csvContentType || h.Get("Cache-Control") != "no-store" ||
			h.Get("Content-Disposition") != `attachment; filename="drift-`+exportID+`.csv"`) {
			t.Errorf("file: %q %v", b, h)
		}
	}
	url := exportServer(t, oidcPrincipal("viewer"), &fakeExports{job: &exportJob{}}, files)
	if code, _, _ := do(t, url, http.MethodGet, "/v1/export/drift/x", nil); code != 400 {
		t.Fatalf("bad id: %d", code)
	}
	for _, p := range []string{"", "/download"} {
		if code, _, _ := do(t, url, http.MethodGet, "/v1/export/drift/"+modelA+p, nil); code != 404 {
			t.Fatalf("unknown job%s: %d", p, code)
		}
	}
}

// ---- the worker ----

type fakeQueue struct {
	task     *exportTask
	finished []string // "rows key"
	failed   []string
	lost     bool // Finish finds another attempt
	expired  [][2]string
	marked   []string
}

func (q *fakeQueue) Claim(context.Context, time.Duration) (*exportTask, error) {
	t := q.task
	q.task = nil
	return t, nil
}
func (q *fakeQueue) Finish(_ context.Context, _ *exportTask, rows int, key string) (bool, error) {
	if q.lost {
		return false, nil
	}
	q.finished = append(q.finished, key)
	return true, nil
}
func (q *fakeQueue) Fail(_ context.Context, _ *exportTask, code string) error {
	q.failed = append(q.failed, code)
	return nil
}
func (q *fakeQueue) Expired(context.Context, int) ([][2]string, error) { return q.expired, nil }
func (q *fakeQueue) MarkExpired(_ context.Context, id string) error {
	q.marked = append(q.marked, id)
	return nil
}

type fakeResults struct {
	rows []metricRow
	err  error
}

func (r *fakeResults) Read(_ context.Context, _ *exportTask, fn func(metricRow) error) error {
	for _, m := range r.rows {
		if err := fn(m); err != nil {
			return err
		}
	}
	return r.err
}

func task(attempt int) *exportTask {
	return &exportTask{ID: exportID, TenantID: tenantA, VersionID: versionA, Resolution: "1d", Attempt: attempt}
}

func TestR39C_WorkerWritesTheWholeFile(t *testing.T) {
	day := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	r := func(f, m string, v float64) metricRow {
		return metricRow{ModelVersionID: versionA, FeatureName: f, MetricType: m, WindowStart: day, WindowEnd: day.AddDate(0, 0, 1), Value: v, SampleCount: 7}
	}
	q := &fakeQueue{task: task(2), expired: [][2]string{{"old", "drift/old"}}}
	files := &memFiles{m: map[string][]byte{exportKey(task(1), 1): []byte("half"), "drift/old": []byte("x")}}
	w := &exportWorker{queue: q, files: files, cfg: exportConfig{MaxRows: 5, Lease: time.Minute},
		results: &fakeResults{rows: []metricRow{r("=1+1", "psi", 0.1), r(`a,"b"`, "ks", 1e-7), r("price", "bias", -2.5)}}}
	if worked, err := w.once(context.Background()); !worked || err != nil {
		t.Fatalf("once: %v %v", worked, err)
	}
	if len(q.finished) != 1 || len(files.m) != 1 || len(q.marked) != 1 {
		t.Fatalf("finished %v, files %d, expired %v: want one file, the lost attempt's and the expired one deleted", q.finished, len(files.m), q.marked)
	}
	got, err := csv.NewReader(bytes.NewReader(files.m[q.finished[0]])).ReadAll()
	if err != nil || len(got) != 4 {
		t.Fatalf("csv: %v %v", got, err)
	}
	if strings.Join(got[0], ",") != "model_version_id,resolution,window_start,window_end,feature_name,metric_type,value,sample_count" {
		t.Fatalf("header: %v", got[0])
	}
	if s := strings.Join(got[1], "|"); s != versionA+"|1d|2026-10-01T05:30:00+05:30|2026-10-02T05:30:00+05:30|'=1+1|psi|0.1|7" {
		t.Fatalf("row: %s", s)
	}
	if got[2][4] != `a,"b"` || got[2][6] != "1e-07" || got[3][6] != "-2.5" {
		t.Fatalf("rows: %v", got[2:])
	}
}

func TestR39C_WorkerNeverStoresAPartialFile(t *testing.T) {
	rows := []metricRow{{FeatureName: "a"}, {FeatureName: "b"}, {FeatureName: "c"}}
	run := func(q *fakeQueue, res *fakeResults, files *memFiles) error {
		w := &exportWorker{queue: q, results: res, files: files, cfg: exportConfig{MaxRows: 2, Lease: time.Minute}}
		_, err := w.once(context.Background())
		return err
	}
	q, files := &fakeQueue{task: task(1)}, &memFiles{m: map[string][]byte{}}
	if err := run(q, &fakeResults{rows: rows}, files); err != nil || len(q.failed) != 1 || q.failed[0] != "too_many_rows" || len(files.m) != 0 {
		t.Fatalf("too many rows: %v %v %d", err, q.failed, len(files.m))
	}
	q = &fakeQueue{task: task(1)}
	if err := run(q, &fakeResults{rows: rows[:1], err: errors.New("connection lost")}, files); err == nil || len(q.failed)+len(q.finished)+len(files.m) != 0 {
		t.Fatalf("read error: %v %+v", err, q)
	}
	q = &fakeQueue{task: task(1), lost: true}
	if err := run(q, &fakeResults{rows: rows[:2]}, files); err != nil || len(files.m) != 0 {
		t.Fatalf("a lost attempt kept its file: %v %d", err, len(files.m))
	}
}

func TestR39C_SpreadsheetText(t *testing.T) {
	for in, want := range map[string]string{"age": "age", "": "", "=A1": "'=A1", "+1": "'+1", "-x": "'-x", "@SUM": "'@SUM", "\tx": "'\tx", "a=b": "a=b", "é": "é"} {
		if got := spreadsheetText(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestR39C_ConfigDefaultsAndErrors(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	c, err := exportConfigFromEnv(env(nil))
	if err != nil || !c.QueryAPI || c.API || c.Worker {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	c, err = exportConfigFromEnv(env(map[string]string{"QUERY_API_ENABLED": "false", "DRIFT_EXPORT_WORKER_ENABLED": "true",
		"S3_ENDPOINT": "http://localhost:9000/", "S3_ACCESS_KEY_ID": "a", "S3_SECRET_ACCESS_KEY": "b"}))
	if err != nil || c.Bucket != "fddp-exports" || c.MaxRows != 250000 || c.Lease != 10*time.Minute || !c.ForcePathStyle ||
		c.WorkerDB.User != "fddp_drift_exporter" || c.WorkerTSDB.User != "fddp_metrics_exporter" || c.S3Endpoint != "http://localhost:9000" {
		t.Fatalf("worker: %+v %v", c, err)
	}
	for _, m := range []map[string]string{
		{"QUERY_API_ENABLED": "false"},
		{"DRIFT_EXPORT_ENABLED": "true"},
		{"DRIFT_EXPORT_ENABLED": "maybe"},
		{"DRIFT_EXPORT_WORKER_ENABLED": "true", "S3_ACCESS_KEY_ID": "a", "S3_SECRET_ACCESS_KEY": "b", "DRIFT_EXPORT_LEASE": "10"},
		{"DRIFT_EXPORT_WORKER_ENABLED": "true", "S3_ACCESS_KEY_ID": "a", "S3_SECRET_ACCESS_KEY": "b", "DRIFT_EXPORT_MAX_ROWS": "0"},
		{"DRIFT_EXPORT_ENABLED": "true", "S3_ACCESS_KEY_ID": "a", "S3_SECRET_ACCESS_KEY": "topsecret", "S3_ENDPOINT": "localhost:9000"},
	} {
		if _, err := exportConfigFromEnv(env(m)); err == nil || strings.Contains(err.Error(), "topsecret") {
			t.Errorf("%v: %v", m, err)
		}
	}
}

func envOrSkip(t *testing.T, k string) string {
	t.Helper()
	v := os.Getenv(k)
	if v == "" {
		t.Skipf("skipping: %s not set", k)
	}
	return v
}
