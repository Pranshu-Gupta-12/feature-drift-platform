package main

// Task 36 (ADR-0026): the audit-log API and the export worker with fakes:
// owner only, OIDC only, filters and paging validated, the export request
// and its defaults, status and download (409, 410, 404), the worker's
// file, paging through rows, expiry; the new settings.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

const (
	r36TenantA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	r36TenantB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
)

type r36Auth struct{}

// Authenticate reads "Bearer <tenant>:<role>"; role "apikey" is an API key.
func (r36Auth) Authenticate(r *http.Request) (*authmiddleware.Principal, error) {
	v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	t, role, ok2 := strings.Cut(v, ":")
	if !ok || !ok2 {
		return nil, errors.New("no token")
	}
	if role == "apikey" {
		return &authmiddleware.Principal{TenantID: t, Subject: "key", AuthMethod: "api_key"}, nil
	}
	return &authmiddleware.Principal{TenantID: t, Role: role, Subject: "sub-" + role, AuthMethod: "oidc"}, nil
}

type r36Repo struct {
	mu      sync.Mutex
	lastF   Filter
	lastPg  [2]int
	jobs    map[string]*ExportJob
	owner   map[string]string
	created []Filter
}

func (f *r36Repo) List(_ context.Context, p *authmiddleware.Principal, flt Filter, page, size int) ([]AuditLogEntry, error) {
	f.lastF, f.lastPg = flt, [2]int{page, size}
	a := "alert_rule.updated"
	return []AuditLogEntry{{ID: "e1", EventRef: "audit/x", Summary: "Alert rule updated", Action: &a, CreatedAt: time.Now()}}, nil
}

func (f *r36Repo) CreateExport(_ context.Context, p *authmiddleware.Principal, flt Filter) (*ExportJob, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, flt)
	return &ExportJob{JobID: "11111111-1111-4111-8111-111111111111", Status: "pending", CreatedAt: time.Now()}, nil
}

func (f *r36Repo) GetExport(_ context.Context, p *authmiddleware.Principal, id string) (*ExportJob, error) {
	j, ok := f.jobs[id]
	if !ok || f.owner[id] != p.TenantID {
		return nil, errExportNotFound
	}
	c := *j
	return &c, nil
}

type r36Files struct {
	mu      sync.Mutex
	objects map[string][]byte
	deleted []string
}

func (f *r36Files) PutFile(_ context.Context, key string, body []byte, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = append([]byte(nil), body...)
	return nil
}

func (f *r36Files) Open(_ context.Context, key string) (io.ReadCloser, int64, bool, error) {
	b, ok := f.objects[key]
	if !ok {
		return nil, 0, false, nil
	}
	return io.NopCloser(bytes.NewReader(b)), int64(len(b)), true, nil
}

func (f *r36Files) Delete(_ context.Context, key string) error {
	delete(f.objects, key)
	f.deleted = append(f.deleted, key)
	return nil
}

type r36Env struct {
	repo  *r36Repo
	files *r36Files
	srv   http.Handler
	now   time.Time
}

func newR36(t *testing.T) *r36Env {
	t.Helper()
	e := &r36Env{repo: &r36Repo{jobs: map[string]*ExportJob{}, owner: map[string]string{}}, files: &r36Files{objects: map[string][]byte{}},
		now: time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)}
	h := newAPIHandlers(e.repo, rbacpolicy.MustLoad(), e.files)
	h.now = func() time.Time { return e.now }
	h.logf = func(string, ...any) {}
	e.srv = newAPIServer(h, r36Auth{})
	return e
}

func (e *r36Env) do(t *testing.T, method, path, auth, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", "Bearer "+auth)
	}
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec
}

func TestR36_OwnerOnly(t *testing.T) {
	e := newR36(t)
	if r := e.do(t, "GET", "/v1/audit-log", r36TenantA+":owner", ""); r.Code != 200 || !strings.Contains(r.Body.String(), "alert_rule.updated") {
		t.Fatalf("owner list: %d %s", r.Code, r.Body.String())
	}
	for _, role := range []string{"admin", "ml_engineer", "viewer", "billing_admin", "apikey"} {
		for _, c := range []struct{ m, p string }{{"GET", "/v1/audit-log"}, {"POST", "/v1/export/audit-log"},
			{"GET", "/v1/export/audit-log/11111111-1111-4111-8111-111111111111"}, {"GET", "/v1/export/audit-log/11111111-1111-4111-8111-111111111111/download"}} {
			if r := e.do(t, c.m, c.p, r36TenantA+":"+role, ""); r.Code != 403 {
				t.Errorf("%s %s %s: %d", role, c.m, c.p, r.Code)
			}
		}
	}
	if r := e.do(t, "GET", "/v1/audit-log", "", ""); r.Code != 401 {
		t.Errorf("no credential: %d", r.Code)
	}
	if len(e.repo.created) != 0 {
		t.Fatal("a refused request created an export")
	}
}

func TestR36_ListFiltersAndPaging(t *testing.T) {
	e := newR36(t)
	r := e.do(t, "GET", "/v1/audit-log?action=api_key.created&resource_type=api_key&resource_id=k1&from=2026-12-01T00:00:00Z&to=2026-12-24T00:00:00Z&page=2&page_size=10", r36TenantA+":owner", "")
	if r.Code != 200 || *e.repo.lastF.Action != "api_key.created" || *e.repo.lastF.ResourceType != "api_key" || e.repo.lastPg != [2]int{2, 10} ||
		!e.repo.lastF.From.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("filters: %d %+v %v", r.Code, e.repo.lastF, e.repo.lastPg)
	}
	for _, q := range []string{"action=DROP%20TABLE", "action=x", "resource_type=Api-Key", "resource_id=a%0Ab", "from=yesterday",
		"from=2026-12-24T00:00:00Z&to=2026-12-01T00:00:00Z", "page=0", "page=x", "page_size=201", "page_size=0", "tenant_id=" + r36TenantB} {
		if r := e.do(t, "GET", "/v1/audit-log?"+q, r36TenantA+":owner", ""); r.Code != 400 {
			t.Errorf("%s: %d", q, r.Code)
		}
	}
}

func TestR36_ExportRequest(t *testing.T) {
	e := newR36(t)
	r := e.do(t, "POST", "/v1/export/audit-log", r36TenantA+":owner", "")
	if r.Code != 202 || !strings.Contains(r.Body.String(), `"status":"pending"`) {
		t.Fatalf("export: %d %s", r.Code, r.Body.String())
	}
	f := e.repo.created[0]
	if !f.To.Equal(e.now) || !f.From.Equal(e.now.Add(-365*24*time.Hour)) {
		t.Fatalf("default range: %v .. %v", f.From, f.To)
	}
	if r := e.do(t, "POST", "/v1/export/audit-log", r36TenantA+":owner", `{"action":"alert_rule.updated","from":"2026-01-01T00:00:00Z"}`); r.Code != 202 || *e.repo.created[1].Action != "alert_rule.updated" {
		t.Fatalf("filtered export: %d %s", r.Code, r.Body.String())
	}
	for name, body := range map[string]string{
		"too long":   `{"from":"2024-01-01T00:00:00Z","to":"2026-01-01T00:00:00Z"}`,
		"reversed":   `{"from":"2026-12-01T00:00:00Z","to":"2026-11-01T00:00:00Z"}`,
		"unknown":    `{"tenant_id":"` + r36TenantB + `"}`,
		"not object": `[]`,
		"number":     `{"action":1}`,
		"bad action": `{"action":"x"}`,
	} {
		if r := e.do(t, "POST", "/v1/export/audit-log", r36TenantA+":owner", body); r.Code != 400 {
			t.Errorf("%s: %d %s", name, r.Code, r.Body.String())
		}
	}
}

func TestR36_StatusAndDownload(t *testing.T) {
	e := newR36(t)
	exp := e.now.Add(7 * 24 * time.Hour)
	past := e.now.Add(-time.Hour)
	n := 2
	for id, j := range map[string]*ExportJob{
		"aaaaaaaa-0000-4000-8000-000000000001": {Status: "completed", RowCount: &n, ExpiresAt: &exp, objectKey: "exports/a/1.jsonl"},
		"aaaaaaaa-0000-4000-8000-000000000002": {Status: "running"},
		"aaaaaaaa-0000-4000-8000-000000000003": {Status: "completed", ExpiresAt: &past, objectKey: "exports/a/3.jsonl"},
		"aaaaaaaa-0000-4000-8000-000000000004": {Status: "failed"},
	} {
		j.JobID = id
		e.repo.jobs[id] = j
		e.repo.owner[id] = r36TenantA
	}
	e.files.objects["exports/a/1.jsonl"] = []byte("{\"id\":\"1\"}\n{\"id\":\"2\"}\n")
	base := "/v1/export/audit-log/"
	if r := e.do(t, "GET", base+"aaaaaaaa-0000-4000-8000-000000000001", r36TenantA+":owner", ""); r.Code != 200 || !strings.Contains(r.Body.String(), `"row_count":2`) {
		t.Fatalf("status: %d %s", r.Code, r.Body.String())
	}
	r := e.do(t, "GET", base+"aaaaaaaa-0000-4000-8000-000000000001/download", r36TenantA+":owner", "")
	if r.Code != 200 || r.Header().Get("Content-Type") != "application/x-ndjson" || strings.Count(r.Body.String(), "\n") != 2 ||
		!strings.Contains(r.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("download: %d %q %q", r.Code, r.Header().Get("Content-Type"), r.Body.String())
	}
	for id, want := range map[string]int{"aaaaaaaa-0000-4000-8000-000000000002": 409, "aaaaaaaa-0000-4000-8000-000000000003": 410,
		"aaaaaaaa-0000-4000-8000-000000000004": 409, "aaaaaaaa-0000-4000-8000-000000000009": 404} {
		if r := e.do(t, "GET", base+id+"/download", r36TenantA+":owner", ""); r.Code != want {
			t.Errorf("download %s: %d, want %d", id, r.Code, want)
		}
	}
	// another tenant: one 404 for status and download
	if r := e.do(t, "GET", base+"aaaaaaaa-0000-4000-8000-000000000001", r36TenantB+":owner", ""); r.Code != 404 {
		t.Fatalf("B status: %d", r.Code)
	}
	if r := e.do(t, "GET", base+"aaaaaaaa-0000-4000-8000-000000000001/download", r36TenantB+":owner", ""); r.Code != 404 {
		t.Fatalf("B download: %d", r.Code)
	}
	if r := e.do(t, "GET", base+"not-a-uuid", r36TenantA+":owner", ""); r.Code != 400 {
		t.Fatalf("bad id: %d", r.Code)
	}
}

// ---- the worker ----

type r36Funcs struct {
	jobs     []string
	rows     []map[string]any
	finished map[string]int
	failed   map[string]string
	expired  [][2]string
	marked   []string
	calls    int
}

func (f *r36Funcs) Claim(context.Context) (string, string, bool, error) {
	if len(f.jobs) == 0 {
		return "", "", false, nil
	}
	j := f.jobs[0]
	f.jobs = f.jobs[1:]
	return j, r36TenantA, true, nil
}

func (f *r36Funcs) Rows(_ context.Context, _ string, afterAt *time.Time, afterID *string, limit int) ([]map[string]any, error) {
	f.calls++
	start := 0
	if afterID != nil {
		for i, r := range f.rows {
			if r["id"] == *afterID {
				start = i + 1
			}
		}
	}
	end := start + limit
	if end > len(f.rows) {
		end = len(f.rows)
	}
	return f.rows[start:end], nil
}

func (f *r36Funcs) Finish(_ context.Context, job string, n int, _ string) error {
	f.finished[job] = n
	return nil
}
func (f *r36Funcs) Fail(_ context.Context, job, code string) error { f.failed[job] = code; return nil }
func (f *r36Funcs) Expired(context.Context, int) ([][2]string, error) {
	e := f.expired
	f.expired = nil
	return e, nil
}
func (f *r36Funcs) MarkExpired(_ context.Context, job string) error {
	f.marked = append(f.marked, job)
	return nil
}

func TestR36_WorkerWritesJSONLinesAndPages(t *testing.T) {
	f := &r36Funcs{jobs: []string{"job-1"}, finished: map[string]int{}, failed: map[string]string{}}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < exportBatch+3; i++ {
		f.rows = append(f.rows, map[string]any{"id": string(rune('A'+i%26)) + "-" + itoa(i), "created_at": base.Add(time.Duration(i) * time.Second), "summary": "s"})
	}
	files := &r36Files{objects: map[string][]byte{}}
	w := &exportWorker{db: f, files: files, logf: func(string, ...any) {}}
	worked, err := w.once(context.Background())
	if err != nil || !worked || f.finished["job-1"] != exportBatch+3 || f.calls != 2 {
		t.Fatalf("worked %v err %v finished %v calls %d", worked, err, f.finished, f.calls)
	}
	body := files.objects["exports/"+r36TenantA+"/job-1.jsonl"]
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	if len(lines) != exportBatch+3 {
		t.Fatalf("lines: %d", len(lines))
	}
	var first map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil || first["summary"] != "s" {
		t.Fatalf("first line: %v %v", first, err)
	}
	if worked, _ := w.once(context.Background()); worked {
		t.Fatal("no job left, but the worker worked")
	}
}

func TestR36_WorkerExpiresFiles(t *testing.T) {
	f := &r36Funcs{finished: map[string]int{}, failed: map[string]string{}, expired: [][2]string{{"old", "exports/a/old.jsonl"}}}
	files := &r36Files{objects: map[string][]byte{"exports/a/old.jsonl": []byte("x\n")}}
	w := &exportWorker{db: f, files: files, logf: func(string, ...any) {}}
	if _, err := w.once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := files.objects["exports/a/old.jsonl"]; ok || len(f.marked) != 1 || f.marked[0] != "old" {
		t.Fatalf("expiry: objects %v marked %v", files.objects, f.marked)
	}
}

func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}

func TestR36_Config(t *testing.T) {
	apiOnly := map[string]string{"AUDIT_RELAY_ENABLED": "false", "AUDIT_SINK_ENABLED": "false", "AUDIT_API_ENABLED": "true",
		"AUDIT_API_POSTGRES_PASSWORD": "r", "OIDC_ISSUER_URL": "http://issuer", "OIDC_CLIENT_ID": "fddp-api",
		"S3_ACCESS_KEY_ID": "a", "S3_SECRET_ACCESS_KEY": "s"}
	c, err := loadConfig(envMap(apiOnly))
	if err != nil || !c.APIEnabled || c.APIDB.User != "fddp_audit_reader" || c.APIPort != "8080" {
		t.Fatalf("API only: %v %+v", err, c.APIDB.User)
	}
	for k := range map[string]bool{"AUDIT_API_POSTGRES_PASSWORD": true, "OIDC_ISSUER_URL": true, "S3_ACCESS_KEY_ID": true} {
		bad := map[string]string{}
		for kk, v := range apiOnly {
			bad[kk] = v
		}
		bad[k] = ""
		if _, err := loadConfig(envMap(bad)); err == nil {
			t.Errorf("API without %s accepted", k)
		}
	}
	exportOnly := map[string]string{"AUDIT_RELAY_ENABLED": "false", "AUDIT_SINK_ENABLED": "false", "AUDIT_EXPORT_ENABLED": "true",
		"AUDIT_EXPORT_POSTGRES_PASSWORD": "x", "S3_ACCESS_KEY_ID": "a", "S3_SECRET_ACCESS_KEY": "s"}
	if c, err := loadConfig(envMap(exportOnly)); err != nil || c.ExporterDB.User != "fddp_audit_exporter" {
		t.Fatalf("export only: %v", err)
	}
	if s := c.summary(); strings.Contains(s, "r") && strings.Contains(s, "password") {
		t.Fatalf("summary: %s", s)
	}
}
