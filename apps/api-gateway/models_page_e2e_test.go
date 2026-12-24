package main

// The Models page end to end (Task 39E, ADR-0033), as the dashboard does it:
// a signed-in person adds a model and a version, finds them by name, asks for
// a link, sends the file from another origin as a browser would, follows the
// job, and makes the "normal data" baseline from the place the job names.
// Runs in the batch-upload harness, after its own suite (same environment as
// batch_upload_e2e_test.go) and with:
//
//	BATCH_E2E_PAGE_ORIGIN  the page's origin

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func TestModelsPageE2E_NormalDataFromAPerson(t *testing.T) {
	u, origin := os.Getenv("BATCH_E2E_URL"), os.Getenv("BATCH_E2E_PAGE_ORIGIN")
	if u == "" || origin == "" {
		t.Skip("BATCH_E2E_URL or BATCH_E2E_PAGE_ORIGIN not set: the Models page end-to-end suite runs in the harness only")
	}
	t.Setenv("APIKEYS_E2E_URL", u)
	t.Setenv("APIKEYS_E2E_MINT_URL", os.Getenv("BATCH_E2E_MINT_URL"))
	t.Setenv("APIKEYS_E2E_AUD", os.Getenv("BATCH_E2E_AUD"))
	t.Setenv("APIKEYS_E2E_SECRETS_OUT", os.Getenv("BATCH_E2E_SECRETS_OUT"))
	t.Setenv("APIKEYS_E2E_WINDOW", "24h")
	t.Setenv("APIKEYS_E2E_CACHE_TTL", "5m")
	e := setupKeysE2E(t)
	tenant, other := e.tenant(t, "t39e-a"), e.tenant(t, "t39e-b")
	ml, viewer, stranger := e.bearer(t, tenant, "ml_engineer"), e.bearer(t, tenant, "viewer"), e.bearer(t, other, "owner")
	get := func(r keysResp, want int, what string, into any) {
		t.Helper()
		if r.status != want || !r.upstream {
			t.Fatalf("%s: %d upstream %v %s", what, r.status, r.upstream, r.body)
		}
		if into != nil {
			if err := json.Unmarshal([]byte(r.body), into); err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
	}

	// ---- a model and a version, then found by name ----
	var model, version struct {
		ID string `json:"id"`
	}
	get(e.send(t, "POST", "/v1/models", ml, map[string]any{"name": "t39e loan approval"}), 201, "create the model", &model)
	versions := "/v1/models/" + model.ID + "/versions"
	get(e.send(t, "POST", versions, ml, map[string]any{"version_label": "v1", "feature_schema": map[string]string{"age": "number", "city": "string"},
		"prediction_schema": map[string]string{"approved": "boolean"},
		"performance_spec":  map[string]any{"targets": []any{map[string]string{"label": "approved", "task": "binary"}}}}), 201, "create the version", &version)
	var list []struct {
		ID    string `json:"id"`
		Label string `json:"version_label"`
	}
	get(e.send(t, "GET", versions, viewer, nil), 200, "a viewer lists the versions", &list)
	if len(list) != 1 || list[0].ID != version.ID || list[0].Label != "v1" {
		t.Fatalf("versions: %+v", list)
	}
	get(e.send(t, "GET", versions, stranger, nil), 404, "another workspace lists the versions", nil)

	// ---- the file, from the page's origin straight to the storage ----
	const rows = 300
	var csv strings.Builder
	csv.WriteString("features.age,features.city,prediction.approved,ground_truth.approved\n")
	for i := range rows {
		fmt.Fprintf(&csv, "%d,%s,%v,true\n", 20+i%50, []string{"Pune", "Delhi", "Goa"}[i%3], i%2 == 0)
	}
	csv.WriteString("not-a-number,Pune,true,true\n")
	body := csv.String()
	var file batchFile
	get(e.send(t, "POST", batchUploadPath+"/files", ml, map[string]any{"format": "csv", "size_bytes": len(body)}), 201, "ask for a link", &file)
	link, err := url.Parse(file.UploadURL)
	if err != nil || link.Query().Get("X-Amz-Signature") == "" {
		t.Fatal("the upload link is not signed")
	}
	e.secret(link.Query().Get("X-Amz-Signature"))
	store := func(method string, h map[string]string, body io.Reader) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, file.UploadURL, body)
		if err != nil {
			t.Fatal("bad upload link")
		}
		req.Header.Set("Origin", origin)
		for k, v := range h {
			req.Header.Set(k, v)
		}
		resp, err := e.client.Do(req)
		if err != nil {
			t.Fatalf("%s did not reach the storage", method)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if a := resp.Header.Get("Access-Control-Allow-Origin"); resp.StatusCode/100 != 2 || (a != origin && a != "*") {
			t.Fatalf("%s from the page's origin: %d, allowed origin %q: a browser would block it", method, resp.StatusCode, a)
		}
		return resp
	}
	pre := store("OPTIONS", map[string]string{"Access-Control-Request-Method": "PUT"}, nil)
	if m := pre.Header.Get("Access-Control-Allow-Methods"); !strings.Contains(m, "PUT") && m != "*" {
		t.Fatalf("the preflight allows %q, not PUT", m)
	}
	store("PUT", nil, strings.NewReader(body))

	// ---- who may do what ----
	reg := map[string]any{"model_id": model.ID, "model_version_id": version.ID, "pointer": file.Pointer}
	for _, op := range [][2]string{{"POST", batchUploadPath + "/files"}, {"POST", batchUploadPath}} {
		if r := e.send(t, op[0], op[1], viewer, reg); r.status != 403 || r.upstream {
			t.Errorf("a viewer, %s %s: %d upstream %v", op[0], op[1], r.status, r.upstream)
		}
	}
	for _, p := range []string{"/v1/predictions", "/v1/ground-truth"} {
		if r := e.send(t, "POST", p, ml, map[string]any{}); (r.status != 401 && r.status != 403) || r.upstream {
			t.Errorf("a person, POST %s: %d upstream %v; only API keys may", p, r.status, r.upstream)
		}
	}
	if r := e.send(t, "POST", batchUploadPath, stranger, reg); r.status != 400 && r.status != 404 {
		t.Errorf("another workspace registers the file: %d", r.status)
	}

	// ---- the job names where the rows are archived ----
	var accepted struct {
		ID string `json:"batch_job_id"`
	}
	get(e.send(t, "POST", batchUploadPath, ml, reg), 202, "register the file", &accepted)
	get(e.send(t, "GET", batchUploadPath+"/"+accepted.ID, stranger, nil), 404, "another workspace reads the job", nil)
	var job struct {
		Status        string  `json:"status"`
		RowsAccepted  int64   `json:"rows_accepted"`
		RowsRejected  int64   `json:"rows_rejected"`
		ArchivePrefix *string `json:"archive_prefix"`
	}
	if !waitUntil(90*time.Second, func() bool {
		get(e.send(t, "GET", batchUploadPath+"/"+accepted.ID, ml, nil), 200, "read the job", &job)
		return job.Status == "completed" || job.Status == "failed"
	}) || job.Status != "completed" || job.RowsAccepted != rows || job.RowsRejected != 1 {
		t.Fatalf("the job: %+v", job)
	}
	if job.ArchivePrefix == nil || !strings.HasPrefix(*job.ArchivePrefix, "s3://fddp-raw-predictions/tenant_id="+tenant+"/") {
		t.Fatalf("archive_prefix: %v", job.ArchivePrefix)
	}

	// ---- normal data: again until the archive holds every accepted row ----
	path := versions + "/" + version.ID + "/baselines"
	var b struct {
		ID          string `json:"id"`
		StatsStatus string `json:"stats_status"`
		StatsError  string `json:"stats_error"`
		Stats       struct {
			Features map[string]struct {
				Counts any `json:"counts"`
			} `json:"features"`
		} `json:"computed_stats"`
	}
	used := func(feature string) (n int64) {
		switch c := b.Stats.Features[feature].Counts.(type) {
		case []any:
			for _, v := range c {
				n += int64(v.(float64))
			}
		case map[string]any:
			for _, v := range c {
				n += int64(v.(float64))
			}
		}
		return n
	}
	tries := 0
	if !waitUntil(120*time.Second, func() bool {
		tries++
		get(e.send(t, "POST", path, ml, map[string]any{"type": "static", "reference_pointer": *job.ArchivePrefix}), 201, "create the baseline", &b)
		return waitUntil(30*time.Second, func() bool {
			get(e.send(t, "GET", path+"/"+b.ID, ml, nil), 200, "read the baseline", &b)
			return b.StatsStatus != "pending"
		}) && b.StatsStatus == "ready" && used("age") >= rows
	}) {
		t.Fatalf("no baseline of all %d rows after %d tries: %s %q, %d rows", rows, tries, b.StatsStatus, b.StatsError, used("age"))
	}
	if a, c := used("age"), used("city"); a != rows || c != rows {
		t.Fatalf("the baseline holds %d and %d rows; every accepted row has every column, so want %d", a, c, rows)
	}
	t.Logf("baseline of %d rows after %d tries", used("age"), tries)
}
