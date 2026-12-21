package main

// Task 28 (ADR-0018): reprocess job validation (F1, F5), the four
// endpoints' status codes and RBAC (F3, F6) with the fake repository, the
// cursor, and the audit payloads against the real allowlist (run #33's
// lesson: fakes write no audit).

import (
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/feature-drift-platform/packages/audit"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

func strp(s string) *string { return &s }

var testToday = time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)

func TestReprocess_Validate(t *testing.T) {
	base := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	lim := defaultReprocessLimits()
	cases := []struct {
		name  string
		req   reprocessRequest
		field string // "" = valid
	}{
		{"ok", reprocessRequest{BaselineID: strp(base), From: strp("2026-11-01"), To: strp("2026-11-30")}, ""},
		{"ok one day today", reprocessRequest{BaselineID: strp(base), From: strp("2026-12-19"), To: strp("2026-12-19")}, ""},
		{"ok 92 days", reprocessRequest{BaselineID: strp(base), From: strp("2026-09-19"), To: strp("2026-12-19")}, ""},
		{"ok detector", reprocessRequest{BaselineID: strp(base), From: strp("2026-11-01"), To: strp("2026-11-01"), DetectorVersion: strp(currentDetectorVersion)}, ""},
		{"no baseline", reprocessRequest{From: strp("2026-11-01"), To: strp("2026-11-01")}, "baseline_id"},
		{"bad baseline", reprocessRequest{BaselineID: strp("x"), From: strp("2026-11-01"), To: strp("2026-11-01")}, "baseline_id"},
		{"no from", reprocessRequest{BaselineID: strp(base), To: strp("2026-11-01")}, "from"},
		{"bad to", reprocessRequest{BaselineID: strp(base), From: strp("2026-11-01"), To: strp("2026-11-1")}, "to"},
		{"datetime", reprocessRequest{BaselineID: strp(base), From: strp("2026-11-01T00:00:00Z"), To: strp("2026-11-01")}, "from"},
		{"to before from", reprocessRequest{BaselineID: strp(base), From: strp("2026-11-02"), To: strp("2026-11-01")}, "to"},
		{"future", reprocessRequest{BaselineID: strp(base), From: strp("2026-12-19"), To: strp("2026-12-20")}, "to"},
		{"93 days", reprocessRequest{BaselineID: strp(base), From: strp("2026-09-18"), To: strp("2026-12-19")}, "to"},
		{"other detector", reprocessRequest{BaselineID: strp(base), From: strp("2026-11-01"), To: strp("2026-11-01"), DetectorVersion: strp("2.0")}, "detector_version"},
	}
	for _, c := range cases {
		in, errs := c.req.validate(lim, testToday)
		if c.field == "" {
			if len(errs) != 0 {
				t.Errorf("%s: errors %v", c.name, errs)
			}
			continue
		}
		found := false
		for _, e := range errs {
			found = found || e.Field == c.field
		}
		if !found {
			t.Errorf("%s: want an error on %s, got %v", c.name, c.field, errs)
		}
		_ = in
	}
	in, _ := reprocessRequest{BaselineID: strp(strings.ToUpper(base)), From: strp("2026-09-19"), To: strp("2026-12-19")}.validate(lim, testToday)
	if in.Days != 92 || in.BaselineID != base || in.MaxWaiting != 3 {
		t.Fatalf("input = %+v", in)
	}
}

// detector_version names the drift engine's version (owner decision F1).
func TestReprocess_DetectorVersionIsTheDriftEngines(t *testing.T) {
	b, err := os.ReadFile("../../packages/drift-engine/pyproject.toml")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^version = "([^"]+)"`).FindSubmatch(b)
	if m == nil || string(m[1]) != currentDetectorVersion {
		t.Fatalf("drift-engine version %q, registry accepts %q", m, currentDetectorVersion)
	}
}

func TestReprocess_LimitsFromEnv(t *testing.T) {
	t.Setenv("REPROCESS_MAX_DAYS", "")
	t.Setenv("REPROCESS_MAX_WAITING", "")
	if l, err := reprocessLimitsFromEnv(); err != nil || l != defaultReprocessLimits() {
		t.Fatalf("defaults: %+v %v", l, err)
	}
	t.Setenv("REPROCESS_MAX_DAYS", "366")
	t.Setenv("REPROCESS_MAX_WAITING", "1")
	if l, err := reprocessLimitsFromEnv(); err != nil || l.MaxDays != 366 || l.MaxWaiting != 1 {
		t.Fatalf("set: %+v %v", l, err)
	}
	for _, bad := range []string{"0", "367", "x"} {
		t.Setenv("REPROCESS_MAX_DAYS", bad)
		if _, err := reprocessLimitsFromEnv(); err == nil {
			t.Fatalf("REPROCESS_MAX_DAYS=%s accepted", bad)
		}
	}
}

func TestReprocess_Cursor(t *testing.T) {
	c := jobCursor{CreatedAt: time.Date(2026, 12, 19, 1, 2, 3, 456789000, time.UTC), ID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}
	got, ok := decodeJobCursor(c.encode())
	if !ok || !got.CreatedAt.Equal(c.CreatedAt) || got.ID != c.ID {
		t.Fatalf("round trip: %+v %v", got, ok)
	}
	for _, bad := range []string{"%%", "bm90LWEtY3Vyc29y", strings.Repeat("a", 200)} {
		if _, ok := decodeJobCursor(bad); ok {
			t.Fatalf("cursor %q accepted", bad)
		}
	}
}

// reprocessFixture: a model, a version, a ready and a pending baseline.
type reprocessFixture struct {
	srv                       http.Handler
	repo                      *fakeRepository
	modelID, versionID        string
	readyBaseline, notReadyID string
}

func newReprocessFixture(t *testing.T, principal *authmiddleware.Principal, opts ...testServerOpt) reprocessFixture {
	t.Helper()
	repo := newFakeRepository()
	m, _ := repo.CreateModel(nil, principal.TenantID, "m", "", "")
	v, _ := repo.CreateModelVersion(nil, principal.TenantID, m.ID, "v1", json.RawMessage(`{"age":"number"}`), nil, nil)
	f := reprocessFixture{repo: repo, modelID: m.ID, versionID: v.ID,
		readyBaseline: repo.seedBaseline(principal.TenantID, v.ID, true), notReadyID: repo.seedBaseline(principal.TenantID, v.ID, false)}
	f.srv = newTestServer(principal, append([]testServerOpt{withRepository(repo)}, opts...)...)
	return f
}

func (f reprocessFixture) trigger(t *testing.T, body interface{}) (int, ReprocessJob) {
	t.Helper()
	rec := doJSON(t, f.srv, http.MethodPost, "/v1/models/"+f.modelID+"/versions/"+f.versionID+"/reprocess", body)
	var j ReprocessJob
	if rec.Code == http.StatusAccepted {
		mustUnmarshal(t, rec.Body.Bytes(), &j)
	}
	return rec.Code, j
}

func TestReprocess_Endpoints(t *testing.T) {
	f := newReprocessFixture(t, ownerPrincipal(testTenantA))
	yesterday := time.Now().UTC().AddDate(0, 0, -1).Format(dayLayout)
	body := map[string]string{"baseline_id": f.readyBaseline, "from": yesterday, "to": yesterday}

	code, job := f.trigger(t, body)
	if code != http.StatusAccepted || job.Status != jobPending || job.DaysTotal != 1 || job.BaselineID != f.readyBaseline {
		t.Fatalf("trigger: %d %+v", code, job)
	}
	if c, _ := f.trigger(t, map[string]string{"baseline_id": f.notReadyID, "from": yesterday, "to": yesterday}); c != http.StatusConflict {
		t.Fatalf("not ready: %d", c)
	}
	if c, _ := f.trigger(t, map[string]string{"baseline_id": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "from": yesterday, "to": yesterday}); c != http.StatusNotFound {
		t.Fatalf("unknown baseline: %d", c)
	}
	if c, _ := f.trigger(t, map[string]string{"baseline_id": f.readyBaseline}); c != http.StatusBadRequest {
		t.Fatalf("no range: %d", c)
	}
	other := doJSON(t, f.srv, http.MethodPost, "/v1/models/"+f.modelID+"/versions/aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa/reprocess", body)
	if other.Code != http.StatusNotFound {
		t.Fatalf("unknown version: %d", other.Code)
	}
	// waiting cap: three waiting, the fourth is 429
	f.trigger(t, body)
	f.trigger(t, body)
	if c, _ := f.trigger(t, body); c != http.StatusTooManyRequests {
		t.Fatalf("fourth waiting job: %d", c)
	}

	get := doJSON(t, f.srv, http.MethodGet, "/v1/reprocess-jobs/"+job.ID, nil)
	if get.Code != http.StatusOK || !strings.Contains(get.Body.String(), `"status":"pending"`) {
		t.Fatalf("get: %d %s", get.Code, get.Body.String())
	}
	if r := doJSON(t, f.srv, http.MethodGet, "/v1/reprocess-jobs/not-a-uuid", nil); r.Code != http.StatusBadRequest {
		t.Fatalf("get malformed: %d", r.Code)
	}

	// list: newest first, two pages of two and one
	path := "/v1/models/" + f.modelID + "/versions/" + f.versionID + "/reprocess-jobs"
	var page ReprocessJobList
	rec := doJSON(t, f.srv, http.MethodGet, path+"?limit=2", nil)
	mustUnmarshal(t, rec.Body.Bytes(), &page)
	if rec.Code != 200 || len(page.Jobs) != 2 || page.NextCursor == "" || page.Jobs[1].ID == job.ID {
		t.Fatalf("page 1: %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, f.srv, http.MethodGet, path+"?limit=2&cursor="+page.NextCursor, nil)
	page = ReprocessJobList{}
	mustUnmarshal(t, rec.Body.Bytes(), &page)
	if rec.Code != 200 || len(page.Jobs) != 1 || page.Jobs[0].ID != job.ID || page.NextCursor != "" {
		t.Fatalf("page 2: %d %s", rec.Code, rec.Body.String())
	}
	for _, q := range []string{"?limit=0", "?limit=101", "?limit=x", "?cursor=bad!", "?limit=1&limit=2"} {
		if r := doJSON(t, f.srv, http.MethodGet, path+q, nil); r.Code != http.StatusBadRequest {
			t.Fatalf("list %s: %d", q, r.Code)
		}
	}

	// cancel: pending → cancelled; again → 409; running → cancel requested
	rec = doJSON(t, f.srv, http.MethodPost, "/v1/reprocess-jobs/"+job.ID+"/cancel", nil)
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"status":"cancelled"`) {
		t.Fatalf("cancel pending: %d %s", rec.Code, rec.Body.String())
	}
	if r := doJSON(t, f.srv, http.MethodPost, "/v1/reprocess-jobs/"+job.ID+"/cancel", nil); r.Code != http.StatusConflict {
		t.Fatalf("cancel finished: %d", r.Code)
	}
	_, running := f.trigger(t, body)
	f.repo.setJobStatus(running.ID, jobRunning)
	rec = doJSON(t, f.srv, http.MethodPost, "/v1/reprocess-jobs/"+running.ID+"/cancel", nil)
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"cancel_requested":true`) || !strings.Contains(rec.Body.String(), `"status":"running"`) {
		t.Fatalf("cancel running: %d %s", rec.Code, rec.Body.String())
	}

	// another tenant sees nothing
	srvB := newTestServer(ownerPrincipal(testTenantB), withRepository(f.repo))
	if r := doJSON(t, srvB, http.MethodGet, "/v1/reprocess-jobs/"+job.ID, nil); r.Code != http.StatusNotFound {
		t.Fatalf("tenant B get: %d", r.Code)
	}
	if r := doJSON(t, srvB, http.MethodPost, "/v1/reprocess-jobs/"+running.ID+"/cancel", nil); r.Code != http.StatusNotFound {
		t.Fatalf("tenant B cancel: %d", r.Code)
	}
	if r := doJSON(t, srvB, http.MethodGet, path, nil); r.Code != http.StatusNotFound {
		t.Fatalf("tenant B list: %d", r.Code)
	}
}

// create and cancel need update; get and list need read (viewer).
func TestReprocess_RBAC(t *testing.T) {
	viewer := &authmiddleware.Principal{TenantID: testTenantA, Subject: "v", Role: "viewer", AuthMethod: "stub"}
	f := newReprocessFixture(t, viewer, withAuthorizer(fullRBACForRole("viewer", actionRead)))
	yesterday := time.Now().UTC().AddDate(0, 0, -1).Format(dayLayout)
	if c, _ := f.trigger(t, map[string]string{"baseline_id": f.readyBaseline, "from": yesterday, "to": yesterday}); c != http.StatusForbidden {
		t.Fatalf("viewer trigger: %d", c)
	}
	if r := doJSON(t, f.srv, http.MethodPost, "/v1/reprocess-jobs/aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa/cancel", nil); r.Code != http.StatusForbidden {
		t.Fatalf("viewer cancel: %d", r.Code)
	}
	if r := doJSON(t, f.srv, http.MethodGet, "/v1/models/"+f.modelID+"/versions/"+f.versionID+"/reprocess-jobs", nil); r.Code != http.StatusOK {
		t.Fatalf("viewer list: %d", r.Code)
	}
	if r := doJSON(t, f.srv, http.MethodGet, "/v1/reprocess-jobs/aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", nil); r.Code != http.StatusNotFound {
		t.Fatalf("viewer get: %d", r.Code)
	}
}

// The payloads repository_reprocess_pgx.go writes pass the real allowlist.
func TestReprocess_AuditPayloadsAccepted(t *testing.T) {
	p := audit.Principal{TenantID: testTenantA, Subject: "s", AuthMethod: "oidc"}
	id := "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	for _, det := range []*string{nil, strp(currentDetectorVersion)} {
		after, _ := marshalAudit(reprocessJobAudit{ID: id, ModelVersionID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
			BaselineID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", From: "2026-11-01", To: "2026-11-30", DetectorVersion: det, Status: jobPending})
		if err := audit.ValidateEvent(p, audit.Event{Action: "reprocess_job.created", ResourceType: "reprocess_job", ResourceID: id,
			Summary: "Reprocess job created", After: after}); err != nil {
			t.Fatalf("created (detector %v): %v", det, err)
		}
	}
	for _, c := range [][2]string{{jobPending, jobCancelled}, {jobRunning, "cancelling"}} {
		b, _ := marshalAudit(reprocessJobStatusAudit{Status: c[0]})
		a, _ := marshalAudit(reprocessJobStatusAudit{Status: c[1]})
		if err := audit.ValidateEvent(p, audit.Event{Action: "reprocess_job.cancelled", ResourceType: "reprocess_job", ResourceID: id,
			Summary: "Reprocess job cancelled", Before: b, After: a}); err != nil {
			t.Fatalf("cancelled %v: %v", c, err)
		}
	}
}
