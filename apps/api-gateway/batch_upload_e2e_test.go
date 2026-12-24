package main

// Batch-upload end-to-end suite (Task 38, ADR-0028): files uploaded to the
// real object store with links from the real gateway, processed by the real
// worker into Kafka, counted by the billing service. The harness kills the
// worker in the middle of a file when the suite asks for it. Runs only when
// the harness has started everything (BATCH_E2E_URL set). Environment:
//
//	BATCH_E2E_URL         Envoy's listener
//	BATCH_E2E_MINT_URL    the OIDC stub's /mint; BATCH_E2E_AUD the audience
//	BATCH_E2E_SECRETS_OUT file the suite lists keys, link signatures and a data value in
//	BATCH_E2E_DIR         signal files, and good.parquet (written by pyarrow: 1200 rows, 12 bad)
//	BATCH_E2E_BLOCK       the worker's BATCH_UPLOAD_BLOCK_ROWS
//	TEST_POSTGRES_OWNER_DSN  fixtures (as the table owner)

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type batchFile struct {
	Pointer   string    `json:"pointer"`
	UploadURL string    `json:"upload_url"`
	ExpiresAt time.Time `json:"expires_at"`
}

type batchJob struct {
	Status       string  `json:"status"`
	RowsAccepted int64   `json:"rows_accepted"`
	RowsRejected int64   `json:"rows_rejected"`
	ErrorCode    *string `json:"error_code"`
	Errors       []struct {
		Row     *int64 `json:"row"`
		Field   string `json:"field"`
		Message string `json:"message"`
	} `json:"errors"`
}

const batchUploadPath = "/v1/predictions/batch-upload"

func (e *keysE2E) batchLink(t *testing.T, s sender, format string, size int) batchFile {
	t.Helper()
	r := e.send(t, http.MethodPost, batchUploadPath+"/files", map[string]string{"X-Api-Key": s.key}, map[string]any{"format": format, "size_bytes": size})
	var f batchFile
	if err := json.Unmarshal([]byte(r.body), &f); r.status != 201 || err != nil {
		t.Fatalf("upload link: %d", r.status)
	}
	u, err := url.Parse(f.UploadURL)
	if err != nil || u.Query().Get("X-Amz-Signature") == "" {
		t.Fatal("the upload link is not signed")
	}
	e.secret(u.Query().Get("X-Amz-Signature"))
	return f
}

// put uploads body with nothing but the link and returns the store's status.
func (e *keysE2E) put(t *testing.T, link string, body []byte) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, link, bytes.NewReader(body))
	if err != nil {
		t.Fatal("bad upload link")
	}
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		t.Fatal("the upload did not reach the store")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func (e *keysE2E) register(t *testing.T, s sender, pointer string) keysResp {
	t.Helper()
	return e.send(t, http.MethodPost, batchUploadPath, map[string]string{"X-Api-Key": s.key},
		map[string]any{"model_id": s.model, "model_version_id": s.version, "pointer": pointer})
}

// upload sends one file through the three steps and returns the job's id.
func (e *keysE2E) upload(t *testing.T, s sender, format string, body []byte) (id, pointer string) {
	t.Helper()
	f := e.batchLink(t, s, format, len(body))
	if code := e.put(t, f.UploadURL, body); code != 200 {
		t.Fatalf("upload: the store answered %d", code)
	}
	r := e.register(t, s, f.Pointer)
	var out struct {
		ID string `json:"batch_job_id"`
	}
	if err := json.Unmarshal([]byte(r.body), &out); r.status != 202 || !r.upstream || err != nil || out.ID == "" {
		t.Fatalf("register: %d %s", r.status, r.body)
	}
	return out.ID, f.Pointer
}

func (e *keysE2E) job(t *testing.T, s sender, id string) batchJob {
	t.Helper()
	r := e.send(t, http.MethodGet, batchUploadPath+"/"+id, map[string]string{"X-Api-Key": s.key}, nil)
	var j batchJob
	if err := json.Unmarshal([]byte(r.body), &j); r.status != 200 || err != nil {
		t.Fatalf("job: %d %s", r.status, r.body)
	}
	return j
}

func (e *keysE2E) finished(t *testing.T, s sender, id string, d time.Duration) batchJob {
	t.Helper()
	var j batchJob
	if !waitUntil(d, func() bool { j = e.job(t, s, id); return j.Status == "completed" || j.Status == "failed" }) {
		t.Fatalf("job %s did not finish: %+v", id, j)
	}
	return j
}

// T38: both formats, exact counts, a worker killed in the middle of a file,
// another workspace, wrong credentials, wrong size, an expired link.
func TestBatchUploadE2E_FilesCrashAndIsolation(t *testing.T) {
	u := os.Getenv("BATCH_E2E_URL")
	if u == "" {
		t.Skip("BATCH_E2E_URL not set: the batch-upload end-to-end suite runs in the harness only")
	}
	t.Setenv("APIKEYS_E2E_URL", u)
	t.Setenv("APIKEYS_E2E_MINT_URL", os.Getenv("BATCH_E2E_MINT_URL"))
	t.Setenv("APIKEYS_E2E_AUD", os.Getenv("BATCH_E2E_AUD"))
	t.Setenv("APIKEYS_E2E_SECRETS_OUT", os.Getenv("BATCH_E2E_SECRETS_OUT"))
	t.Setenv("APIKEYS_E2E_WINDOW", "24h")
	t.Setenv("APIKEYS_E2E_CACHE_TTL", "5m")
	e := setupKeysE2E(t)
	dir := os.Getenv("BATCH_E2E_DIR")
	block, err := strconv.ParseInt(os.Getenv("BATCH_E2E_BLOCK"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	signal := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	signalled := func(name string) func() bool {
		return func() bool { _, err := os.Stat(filepath.Join(dir, name)); return err == nil }
	}
	a, b, c := e.sender(t, "t38-a"), e.sender(t, "t38-b"), e.sender(t, "t38-c")
	owner := map[string]map[string]string{a.tenant: e.bearer(t, a.tenant, "owner"), b.tenant: e.bearer(t, b.tenant, "owner"), c.tenant: e.bearer(t, c.tenant, "owner")}
	count := func(s sender) int64 { return e.usage(t, owner[s.tenant]).PredictionsIngested }

	// used at the end, once it has expired
	late := []byte("features.x,prediction.score\n1,1\n")
	expired := e.batchLink(t, a, "csv", len(late))

	// ---- CSV: 1000 rows, 30 bad (every bad value is a marker no log or answer may show) ----
	const marker = "zz-marker-value-of-a-customer-38"
	e.secret(marker)
	var csv strings.Builder
	csv.WriteString("features.x,prediction.score,prediction.label\n")
	for i := 1; i <= 1000; i++ {
		x := strconv.Itoa(i)
		if i%33 == 0 { // 33, 66, ..., 990
			x = marker
		}
		fmt.Fprintf(&csv, "%s,0.5,approve\n", x)
	}
	id, pointer := e.upload(t, a, "csv", []byte(csv.String()))
	j := e.finished(t, a, id, 90*time.Second)
	if j.Status != "completed" || j.RowsAccepted != 970 || j.RowsRejected != 30 || len(j.Errors) != 20 ||
		*j.Errors[0].Row != 33 || j.Errors[0].Field != "features.x" || strings.Contains(fmt.Sprint(j), marker) {
		t.Fatalf("CSV: %s, accepted %d of 970, rejected %d of 30, %d errors", j.Status, j.RowsAccepted, j.RowsRejected, len(j.Errors))
	}
	// the same file again: the same job, nothing sent twice
	if r := e.register(t, a, pointer); r.status != 202 || !strings.Contains(r.body, id) {
		t.Fatalf("registered again: %d %s", r.status, r.body)
	}

	// ---- Parquet, as pandas / pyarrow writes it ----
	pq, err := os.ReadFile(filepath.Join(dir, "good.parquet"))
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := e.upload(t, b, "parquet", pq)
	if j := e.finished(t, b, pid, 90*time.Second); j.Status != "completed" || j.RowsAccepted != 1188 || j.RowsRejected != 12 {
		t.Fatalf("Parquet: %+v", j)
	}

	// ---- a file that cannot be used sends nothing ----
	bad := []byte("features.y,prediction.score\n1,1\n")
	bid, _ := e.upload(t, b, "csv", bad)
	if j := e.finished(t, b, bid, 60*time.Second); j.Status != "failed" || j.ErrorCode == nil || *j.ErrorCode != "invalid_columns" || j.RowsAccepted != 0 {
		t.Fatalf("wrong columns: %+v", j)
	}

	// ---- another workspace, wrong credentials, wrong size, nothing uploaded ----
	if r := e.send(t, http.MethodGet, batchUploadPath+"/"+id, map[string]string{"X-Api-Key": b.key}, nil); r.status != 404 {
		t.Errorf("B reads A's job: %d", r.status)
	}
	if r := e.register(t, b, pointer); r.status != 400 || strings.Contains(r.body, id) {
		t.Errorf("B registers A's file: %d", r.status)
	}
	reader := "f38-read-only-" + hex.EncodeToString([]byte(a.tenant[:18]))
	e.secret(reader)
	hash := sha256.Sum256([]byte(reader))
	if _, err := e.db.Exec(context.Background(), `INSERT INTO api_keys (tenant_id, hashed_key, scopes) VALUES ($1::uuid, $2, '{query:read}')`, a.tenant, hex.EncodeToString(hash[:])); err != nil {
		t.Fatal(err)
	}
	for who, h := range map[string]map[string]string{"read-only key": {"X-Api-Key": reader}, "a viewer": e.bearer(t, a.tenant, "viewer"), "nobody": nil} {
		for _, op := range [][2]string{{"POST", batchUploadPath + "/files"}, {"POST", batchUploadPath}, {"GET", batchUploadPath + "/" + id}} {
			if r := e.send(t, op[0], op[1], h, nil); (r.status != 401 && r.status != 403) || r.upstream {
				t.Errorf("%s, %s %s: %d upstream %v", who, op[0], op[1], r.status, r.upstream)
			}
		}
	}
	wrong := e.batchLink(t, a, "csv", len(late)+5)
	if code := e.put(t, wrong.UploadURL, late); code != 403 {
		t.Errorf("a file of another size than announced: the store answered %d", code)
	}
	if r := e.register(t, a, wrong.Pointer); r.status != 400 {
		t.Errorf("nothing uploaded: %d %s", r.status, r.body)
	}

	// ---- exact counts so far ----
	if !waitUntil(90*time.Second, func() bool { return count(a) == 970 && count(b) == 1188 }) {
		t.Fatalf("counted A %d of 970, B %d of 1188", count(a), count(b))
	}

	// ---- the worker is killed in the middle of a file ----
	const rows = 200_000
	var big strings.Builder
	big.WriteString("features.x,prediction.score\n")
	for i := range rows {
		fmt.Fprintf(&big, "%d,0.5\n", i)
	}
	cid, _ := e.upload(t, c, "csv", []byte(big.String()))
	deadline := time.Now().Add(60 * time.Second)
	for e.job(t, c, cid).RowsAccepted == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the big file was not started")
		}
		time.Sleep(100 * time.Millisecond)
	}
	signal("crash", "")
	if !waitUntil(30*time.Second, signalled("down")) {
		t.Fatal("the harness did not kill the worker")
	}
	down := e.job(t, c, cid)
	if down.Status != "running" || down.RowsAccepted == 0 || down.RowsAccepted >= rows {
		t.Fatalf("the kill did not hit the middle of the file: %+v", down)
	}
	signal("restart", "")
	j = e.finished(t, c, cid, 240*time.Second)
	if j.Status != "completed" || j.RowsAccepted != rows || j.RowsRejected != 0 {
		t.Fatalf("after the crash: %+v", j)
	}
	if !waitUntil(120*time.Second, func() bool { return count(c) >= rows }) {
		t.Fatalf("counted C %d of %d", count(c), rows)
	}
	time.Sleep(5 * time.Second)
	if n := count(c); n > rows+block {
		t.Fatalf("%d events were sent for %d rows: more than one block of %d twice", n, rows, block)
	}
	if x, y := count(a), count(b); x != 970 || y != 1188 {
		t.Fatalf("A %d of 970, B %d of 1188 after the crash", x, y)
	}
	t.Logf("killed after %d of %d rows; %d sent twice (at most %d)", down.RowsAccepted, rows, count(c)-rows, block)

	// ---- the expired link ----
	if wait := time.Until(expired.ExpiresAt.Add(5 * time.Second)); wait > 0 {
		time.Sleep(wait)
	}
	if code := e.put(t, expired.UploadURL, late); code != 403 {
		t.Errorf("an expired link: the store answered %d", code)
	}
	signal("tenants", a.tenant+" "+b.tenant+" "+c.tenant+"\n")
}
