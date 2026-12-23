package main

// Audit-log end-to-end suite (Task 36, ADR-0026): real Envoy, this auth
// service, the RBAC service (to make changes), and the audit service with
// all four loops (relay → Kafka → sink → audit_log_pointers; the API; the
// export worker writing to MinIO), on the real database. People are tokens
// minted by the harness's OIDC stub. Runs only when the harness has started
// everything (AUDITLOG_E2E_URL set). Environment:
//
//	AUDITLOG_E2E_URL         Envoy's listener
//	AUDITLOG_E2E_MINT_URL    the OIDC stub's /mint; AUDITLOG_E2E_AUD the audience
//	AUDITLOG_E2E_SECRETS_OUT file the suite lists every API key in
//	TEST_POSTGRES_OWNER_DSN  fixtures (as the table owner)

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

type auditEntry struct {
	ID           string  `json:"id"`
	Action       *string `json:"action"`
	ResourceType *string `json:"resource_type"`
	ResourceID   *string `json:"resource_id"`
	Summary      string  `json:"summary"`
	ActorType    *string `json:"actor_type"`
	EventRef     string  `json:"event_ref"`
}

type exportJob struct {
	JobID    string `json:"job_id"`
	Status   string `json:"status"`
	RowCount *int   `json:"row_count"`
}

func (e *keysE2E) entries(t *testing.T, h map[string]string, query string) []auditEntry {
	t.Helper()
	r := e.send(t, http.MethodGet, "/v1/audit-log?"+query, h, nil)
	if r.status != 200 || !r.upstream {
		t.Fatalf("list %q: %d %s", query, r.status, r.body)
	}
	var out []auditEntry
	if err := json.Unmarshal([]byte(r.body), &out); err != nil {
		t.Fatalf("list body: %v", err)
	}
	return out
}

func actions(es []auditEntry) map[string]int {
	m := map[string]int{}
	for _, x := range es {
		if x.Action != nil {
			m[*x.Action]++
		}
	}
	return m
}

// T36: changes reach the audit log; filters, isolation, owner only; an
// export finishes and downloads.
func TestAuditLogE2E_ListFilterExportDownload(t *testing.T) {
	u := os.Getenv("AUDITLOG_E2E_URL")
	if u == "" {
		t.Skip("AUDITLOG_E2E_URL not set: the audit-log end-to-end suite runs in the harness only")
	}
	t.Setenv("APIKEYS_E2E_URL", u)
	t.Setenv("APIKEYS_E2E_MINT_URL", os.Getenv("AUDITLOG_E2E_MINT_URL"))
	t.Setenv("APIKEYS_E2E_AUD", os.Getenv("AUDITLOG_E2E_AUD"))
	t.Setenv("APIKEYS_E2E_SECRETS_OUT", os.Getenv("AUDITLOG_E2E_SECRETS_OUT"))
	t.Setenv("APIKEYS_E2E_WINDOW", "24h")
	t.Setenv("APIKEYS_E2E_CACHE_TTL", "5m")
	e := setupKeysE2E(t)
	a, b := e.tenant(t, "t36-a"), e.tenant(t, "t36-b")
	owner, admin, ownerB := e.bearer(t, a, "owner"), e.bearer(t, a, "admin"), e.bearer(t, b, "owner")

	// Changes in A (settings, a key) and in B (settings), through the gateway.
	if r := e.send(t, http.MethodPatch, "/v1/tenant", owner, map[string]any{"name": "T36 team"}); r.status != 200 {
		t.Fatalf("A settings: %d %s", r.status, r.body)
	}
	r := e.send(t, http.MethodPost, "/v1/api-keys", owner, map[string]any{"scopes": []string{"ingest"}})
	var k createdKey
	_ = json.Unmarshal([]byte(r.body), &k)
	e.secret(k.Key)
	if r.status != 201 {
		t.Fatalf("A key: %d %s", r.status, r.body)
	}
	if r := e.send(t, http.MethodPatch, "/v1/tenant", ownerB, map[string]any{"name": "T36 B"}); r.status != 200 {
		t.Fatalf("B settings: %d", r.status)
	}

	// They reach A's list through the real relay, Kafka and sink.
	var list []auditEntry
	if !waitUntil(90*time.Second, func() bool {
		list = e.entries(t, owner, "")
		m := actions(list)
		return m["tenant.updated"] >= 1 && m["api_key.created"] >= 1
	}) {
		t.Fatalf("A's changes did not reach the audit log: %v", actions(list))
	}
	for _, x := range list {
		if x.ResourceID != nil && *x.ResourceID == b {
			t.Fatal("A's list holds B's entry")
		}
		if x.ActorType == nil || *x.ActorType != "oidc" || x.EventRef == "" || x.Summary == "" {
			t.Fatalf("entry without actor type, object key or summary: %+v", x)
		}
	}
	// Filters and paging.
	if f := e.entries(t, owner, "action=api_key.created"); len(f) != 1 || *f[0].ResourceID != k.ID {
		t.Fatalf("action filter: %+v", f)
	}
	if f := e.entries(t, owner, "resource_type=tenant&resource_id="+a); len(f) != 1 {
		t.Fatalf("resource filter: %+v", f)
	}
	if f := e.entries(t, owner, "page_size=1"); len(f) != 1 {
		t.Fatalf("page_size: %d", len(f))
	}
	if f := e.entries(t, owner, "to="+url.QueryEscape("2000-01-01T00:00:00Z")); len(f) != 0 {
		t.Fatalf("time filter: %d", len(f))
	}
	if r := e.send(t, http.MethodGet, "/v1/audit-log?page_size=999", owner, nil); r.status != 400 {
		t.Fatalf("bad page_size: %d", r.status)
	}
	// Owner only; B never sees A.
	if r := e.send(t, http.MethodGet, "/v1/audit-log", admin, nil); r.status != 403 || r.upstream {
		t.Fatalf("admin reads the audit log: %d upstream %v", r.status, r.upstream)
	}
	for _, x := range e.entries(t, ownerB, "") {
		if x.ResourceID != nil && (*x.ResourceID == a || *x.ResourceID == k.ID) {
			t.Fatal("B's list holds A's entry")
		}
	}

	// Export: requested, finished by the worker, downloaded as JSON Lines.
	r = e.send(t, http.MethodPost, "/v1/export/audit-log", owner, map[string]any{})
	var job exportJob
	_ = json.Unmarshal([]byte(r.body), &job)
	if r.status != 202 || job.JobID == "" || job.Status != "pending" {
		t.Fatalf("export: %d %s", r.status, r.body)
	}
	if r := e.send(t, http.MethodPost, "/v1/export/audit-log", admin, map[string]any{}); r.status != 403 {
		t.Fatalf("admin exports: %d", r.status)
	}
	if !waitUntil(90*time.Second, func() bool {
		r := e.send(t, http.MethodGet, "/v1/export/audit-log/"+job.JobID, owner, nil)
		_ = json.Unmarshal([]byte(r.body), &job)
		return job.Status == "completed" || job.Status == "failed"
	}) || job.Status != "completed" || job.RowCount == nil || *job.RowCount < 2 {
		t.Fatalf("export did not complete: %+v", job)
	}
	req, _ := http.NewRequest(http.MethodGet, e.url+"/v1/export/audit-log/"+job.JobID+"/download", nil)
	for kk, v := range owner {
		req.Header.Set(kk, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/x-ndjson" {
		t.Fatalf("download: %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	n, seen := 0, map[string]bool{}
	var all strings.Builder
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		all.Write(sc.Bytes())
		var x auditEntry
		if err := json.Unmarshal(sc.Bytes(), &x); err != nil {
			t.Fatalf("line %d is not JSON: %v", n+1, err)
		}
		if x.ResourceID != nil && *x.ResourceID == b {
			t.Fatal("A's export holds B's entry")
		}
		if x.Action != nil {
			seen[*x.Action] = true
		}
		n++
	}
	if n != *job.RowCount || !seen["tenant.updated"] || !seen["api_key.created"] {
		t.Fatalf("download: %d lines for row_count %d, actions %v", n, *job.RowCount, seen)
	}
	if strings.Contains(all.String(), k.Key) {
		t.Fatal("the export holds an API key")
	}
	// Another tenant: one 404 for status and download.
	for _, p := range []string{"/v1/export/audit-log/" + job.JobID, "/v1/export/audit-log/" + job.JobID + "/download"} {
		if r := e.send(t, http.MethodGet, p, ownerB, nil); r.status != 404 {
			t.Fatalf("B %s: %d", p, r.status)
		}
	}
	// The export request itself is audited.
	if !waitUntil(60*time.Second, func() bool {
		return actions(e.entries(t, owner, "action=audit_export.created"))["audit_export.created"] == 1
	}) {
		t.Fatal("the export request was not audited")
	}
}
