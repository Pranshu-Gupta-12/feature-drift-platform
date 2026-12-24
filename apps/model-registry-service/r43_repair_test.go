package main

// Task 43 (ADR-0035): model repairs: validation, status codes, roles, other
// workspaces and what an approval creates, with the fake repository.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

const (
	repairSpec = `{"targets":[{"label":"bad","task":"binary","score":"risk","positive":true,"threshold":0.5}]}`
	// The worker's result, shortened: the new model is better, the quick fix is not.
	repairResultJSON = `{"best":"new_model","candidates":[{"name":"current"},{"name":"quick_fix","better":false,"cut_off":0.4},
		{"name":"new_model","better":true,"cut_off":0.35},{"name":"simple_guess"}]}`
)

type repairFixture struct {
	repo               *fakeRepository
	modelID, versionID string
}

func newRepairFixture(t *testing.T) repairFixture {
	t.Helper()
	repo := newFakeRepository()
	m, _ := repo.CreateModel(nil, testTenantA, "m", "", "")
	v, err := repo.CreateModelVersion(nil, testTenantA, m.ID, "v1", json.RawMessage(`{"x":"number"}`),
		json.RawMessage(`{"bad":"boolean","risk":"number"}`), json.RawMessage(repairSpec))
	if err != nil {
		t.Fatal(err)
	}
	repo.repairs().on[testTenantA] = true
	return repairFixture{repo: repo, modelID: m.ID, versionID: v.ID}
}

func (f repairFixture) as(role, tenant string) http.Handler {
	// The real policy: the training setting is a resource of its own.
	return newServer(newHandlers(f.repo, rbacpolicy.MustLoad()), &stubAuthenticator{
		principal: &authmiddleware.Principal{TenantID: tenant, Subject: "s", Role: role, AuthMethod: "oidc"}})
}

func (f repairFixture) path() string {
	return "/v1/models/" + f.modelID + "/versions/" + f.versionID + "/repairs"
}

func repairBody() map[string]any {
	day := func(back int) string { return time.Now().UTC().AddDate(0, 0, -back).Format(dayLayout) }
	return map[string]any{"from": day(30), "to": day(0)}
}

func with(body map[string]any, k string, v any) map[string]any {
	body[k] = v
	return body
}

func (f repairFixture) start(t *testing.T) Repair {
	t.Helper()
	rec := doJSON(t, f.as("ml_engineer", testTenantA), "POST", f.path(), repairBody())
	if rec.Code != http.StatusAccepted {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var j Repair
	mustUnmarshal(t, rec.Body.Bytes(), &j)
	return j
}

func expectCode(t *testing.T, what string, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Errorf("%s: got %d, want %d (%s)", what, rec.Code, want, rec.Body.String())
	}
}

func TestRepair_CreateValidation(t *testing.T) {
	f := newRepairFixture(t)
	srv := f.as("owner", testTenantA)
	long := time.Now().UTC().AddDate(0, 0, -92).Format(dayLayout)
	for name, c := range map[string]struct {
		body map[string]any
		want string
	}{
		"no from":          {map[string]any{"to": "2026-12-01"}, "from"},
		"bad to":           {with(repairBody(), "to", "12/01/2026"), "to"},
		"future":           {with(repairBody(), "to", time.Now().UTC().AddDate(0, 0, 2).Format(dayLayout)), "to"},
		"turned round":     {map[string]any{"from": "2026-12-02", "to": "2026-12-01"}, "to"},
		"93 days":          {with(repairBody(), "from", long), "to"},
		"unknown target":   {with(repairBody(), "target", "other"), "target"},
		"empty target":     {with(repairBody(), "target", ""), "target"},
		"one cost missing": {with(repairBody(), "costs", map[string]float64{"missed_yes": 1}), "costs"},
		"other cost":       {with(repairBody(), "costs", map[string]float64{"missed_yes": 1, "wrong": 1}), "costs"},
		"negative cost":    {with(repairBody(), "costs", map[string]float64{"missed_yes": 1, "false_yes": -1}), "costs"},
		"all costs 0":      {with(repairBody(), "costs", map[string]float64{"missed_yes": 0, "false_yes": 0}), "costs"},
	} {
		rec := doJSON(t, srv, "POST", f.path(), c.body)
		expectCode(t, name, rec, http.StatusBadRequest)
		if !strings.Contains(rec.Body.String(), `"field":"`+c.want+`"`) {
			t.Errorf("%s: %s does not name %s", name, rec.Body.String(), c.want)
		}
	}
	rec := doJSON(t, srv, "POST", f.path(), with(with(repairBody(), "costs", map[string]float64{"missed_yes": 100, "false_yes": 0}), "target", "bad"))
	expectCode(t, "valid", rec, http.StatusAccepted)
	if s := rec.Body.String(); !strings.Contains(s, `"missed_yes":100`) || !strings.Contains(s, `"target":"bad"`) {
		t.Errorf("created: %s", s)
	}
}

func TestRepair_ATargetIsNeededWhenThereAreTwo(t *testing.T) {
	two := []byte(`{"targets":[{"label":"a","task":"multiclass"},{"label":"b","task":"regression"}]}`)
	if _, errs, _ := resolveRepair(two, repairInput{}); len(errs) != 1 || errs[0].Field != "target" {
		t.Fatalf("no target: %v", errs)
	}
	for target, costs := range map[string]map[string]float64{"a": {"wrong": 2}, "b": {"per_unit_off": 0.1}} {
		got, errs, err := resolveRepair(two, repairInput{Target: target, Costs: costs})
		if got.Label != target || len(errs) > 0 || err != nil {
			t.Errorf("%s: %+v %v %v", target, got, errs, err)
		}
	}
}

func TestRepair_CreateConflicts(t *testing.T) {
	f := newRepairFixture(t)
	srv := f.as("ml_engineer", testTenantA)
	f.repo.repairs().on[testTenantA] = false
	expectCode(t, "switch off", doJSON(t, srv, "POST", f.path(), repairBody()), http.StatusConflict)
	f.repo.repairs().on[testTenantA] = true
	bare, _ := f.repo.CreateModelVersion(nil, testTenantA, f.modelID, "bare", json.RawMessage(`{"x":"number"}`), nil, nil)
	expectCode(t, "no performance_spec", doJSON(t, srv, "POST", "/v1/models/"+f.modelID+"/versions/"+bare.ID+"/repairs", repairBody()), http.StatusConflict)
	for i := 0; i < 3; i++ {
		f.start(t)
	}
	expectCode(t, "fourth waiting", doJSON(t, srv, "POST", f.path(), repairBody()), http.StatusTooManyRequests)
	f.repo.repairs().failWith = errInvalidTenantID
	rec := doJSON(t, srv, "POST", f.path(), repairBody())
	expectCode(t, "database error", rec, http.StatusInternalServerError)
	if strings.Contains(rec.Body.String(), "UUID") {
		t.Errorf("an internal error is shown: %s", rec.Body.String())
	}
}

func TestRepair_ApproveAddsTheNextVersion(t *testing.T) {
	f := newRepairFixture(t)
	srv := f.as("ml_engineer", testTenantA)
	j := f.start(t)
	approve := func(candidate, label string) *httptest.ResponseRecorder {
		return doJSON(t, srv, "POST", "/v1/repairs/"+j.ID+"/approve", map[string]string{"candidate": candidate, "version_label": label})
	}
	expectCode(t, "not finished", approve("new_model", "v2"), http.StatusConflict)
	f.repo.repairs().finish(j.ID, jobCompleted, repairResultJSON, []byte("onnx-bytes"))
	expectCode(t, "download before approval", doJSON(t, srv, "GET", "/v1/repairs/"+j.ID+"/model", nil), http.StatusConflict)
	expectCode(t, "unknown candidate", approve("current", "v2"), http.StatusBadRequest)
	expectCode(t, "no label", approve("new_model", "  "), http.StatusBadRequest)
	expectCode(t, "not better", approve("quick_fix", "v2"), http.StatusConflict)
	expectCode(t, "label taken", approve("new_model", "v1"), http.StatusConflict)
	rec := approve("new_model", "v2")
	expectCode(t, "approve", rec, http.StatusOK)
	var done Repair
	mustUnmarshal(t, rec.Body.Bytes(), &done)
	v := f.repo.versions[done.CreatedVersionID]
	if v.VersionLabel != "v2" || v.ModelID != f.modelID || string(v.FeatureSchema) != `{"x":"number"}` ||
		!strings.Contains(string(v.PerformanceSpec), `"threshold":0.35`) {
		t.Fatalf("created version: %+v %s", v, v.PerformanceSpec)
	}
	expectCode(t, "approve twice", approve("new_model", "v3"), http.StatusConflict)
	expectCode(t, "reject after approve", doJSON(t, srv, "POST", "/v1/repairs/"+j.ID+"/reject", nil), http.StatusConflict)

	rec = doJSON(t, srv, "GET", "/v1/repairs/"+j.ID+"/model", nil)
	expectCode(t, "download", rec, http.StatusOK)
	if rec.Body.String() != "onnx-bytes" || rec.Header().Get("Content-Type") != "application/octet-stream" ||
		rec.Header().Get("Content-Disposition") != `attachment; filename="model-`+j.ID+`.onnx"` ||
		rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("Content-Length") != "10" {
		t.Errorf("download: %v %q", rec.Header(), rec.Body.String())
	}
	f.repo.repairs().expired[j.ID] = true
	expectCode(t, "expired", doJSON(t, srv, "GET", "/v1/repairs/"+j.ID+"/model", nil), http.StatusGone)
}

func TestRepair_RejectAndNoBetterModel(t *testing.T) {
	f := newRepairFixture(t)
	srv := f.as("admin", testTenantA)
	j := f.start(t)
	f.repo.repairs().finish(j.ID, jobCompleted, `{"best":null,"candidates":[{"name":"new_model","better":false,"cut_off":0.5}]}`, nil)
	expectCode(t, "approve what is not better", doJSON(t, srv, "POST", "/v1/repairs/"+j.ID+"/approve",
		map[string]string{"candidate": "new_model", "version_label": "v2"}), http.StatusConflict)
	rec := doJSON(t, srv, "POST", "/v1/repairs/"+j.ID+"/reject", nil)
	expectCode(t, "reject", rec, http.StatusOK)
	if !strings.Contains(rec.Body.String(), `"decision":"rejected"`) || len(f.repo.versions) != 1 {
		t.Errorf("rejected: %s, versions %d", rec.Body.String(), len(f.repo.versions))
	}
	expectCode(t, "download rejected", doJSON(t, srv, "GET", "/v1/repairs/"+j.ID+"/model", nil), http.StatusConflict)
	failed := f.start(t)
	f.repo.repairs().finish(failed.ID, jobFailed, "", nil)
	expectCode(t, "reject a failed one", doJSON(t, srv, "POST", "/v1/repairs/"+failed.ID+"/reject", nil), http.StatusConflict)
}

func TestApprovedSpec(t *testing.T) {
	quick := []byte(`{"candidates":[{"name":"quick_fix","better":true,"cut_off":0.2}]}`)
	got, err := approvedSpec(quick, []byte(repairSpec), "bad", candidateQuickFix)
	if err != nil || !strings.Contains(string(got), `"threshold":0.2`) {
		t.Fatalf("%s %v", got, err)
	}
	// Without a score FDDP judges the stored answer: nothing to change.
	plain := `{"targets":[{"label":"bad","task":"binary","positive":true,"threshold":0.5}]}`
	if got, _ := approvedSpec(quick, []byte(plain), "bad", candidateQuickFix); string(got) != plain {
		t.Fatalf("without a score: %s", got)
	}
	if _, err := approvedSpec(quick, []byte(repairSpec), "bad", candidateNewModel); err != errCandidateNotBetter {
		t.Fatalf("a candidate that is not there: %v", err)
	}
}

func TestRepair_RolesAndOtherWorkspaces(t *testing.T) {
	f := newRepairFixture(t)
	j := f.start(t)
	f.repo.repairs().finish(j.ID, jobCompleted, repairResultJSON, []byte("x"))
	one := "/v1/repairs/" + j.ID
	calls := []struct {
		method, path string
		body         any
		read         bool
	}{
		{"POST", f.path(), repairBody(), false}, {"GET", f.path(), nil, true}, {"GET", one, nil, true},
		{"POST", one + "/approve", map[string]string{"candidate": "new_model", "version_label": "v9"}, false},
		{"POST", one + "/reject", nil, false}, {"GET", one + "/model", nil, false},
	}
	for _, c := range calls {
		viewer := http.StatusForbidden
		if c.read {
			viewer = http.StatusOK
		}
		expectCode(t, "viewer "+c.method+" "+c.path, doJSON(t, f.as("viewer", testTenantA), c.method, c.path, c.body), viewer)
		expectCode(t, "billing "+c.method+" "+c.path, doJSON(t, f.as("billing_admin", testTenantA), c.method, c.path, c.body), http.StatusForbidden)
		expectCode(t, "other workspace "+c.method+" "+c.path, doJSON(t, f.as("owner", testTenantB), c.method, c.path, c.body), http.StatusNotFound)
	}
	expectCode(t, "bad id", doJSON(t, f.as("owner", testTenantA), "GET", "/v1/repairs/x", nil), http.StatusBadRequest)
}

func TestRepair_ListPagesNewestFirstWithoutResults(t *testing.T) {
	f := newRepairFixture(t)
	srv := f.as("viewer", testTenantA)
	for i := 0; i < 21; i++ {
		f.repo.repairs().finish(f.start(t).ID, jobCompleted, repairResultJSON, nil)
	}
	var first, second RepairList
	rec := doJSON(t, srv, "GET", f.path(), nil)
	mustUnmarshal(t, rec.Body.Bytes(), &first)
	mustUnmarshal(t, doJSON(t, srv, "GET", f.path()+"?cursor="+first.NextCursor, nil).Body.Bytes(), &second)
	if len(first.Repairs) != 20 || len(second.Repairs) != 1 || second.NextCursor != "" ||
		!first.Repairs[0].CreatedAt.After(first.Repairs[1].CreatedAt) || strings.Contains(rec.Body.String(), "candidates") {
		t.Fatalf("pages: %d and %d", len(first.Repairs), len(second.Repairs))
	}
	expectCode(t, "bad cursor", doJSON(t, srv, "GET", f.path()+"?cursor=%25", nil), http.StatusBadRequest)
}

func TestTrainingSetting(t *testing.T) {
	f := newRepairFixture(t)
	f.repo.repairs().on[testTenantA] = false
	const p = "/v1/training-setting"
	for role, codes := range map[string][2]int{"owner": {200, 200}, "admin": {200, 200}, "ml_engineer": {200, 403}, "viewer": {200, 403}, "billing_admin": {403, 403}} {
		expectCode(t, role+" reads", doJSON(t, f.as(role, testTenantA), "GET", p, nil), codes[0])
		expectCode(t, role+" changes", doJSON(t, f.as(role, testTenantA), "PATCH", p, map[string]bool{"enabled": true}), codes[1])
	}
	if s := doJSON(t, f.as("viewer", testTenantA), "GET", p, nil).Body.String(); !strings.Contains(s, `"enabled":true`) {
		t.Errorf("after the change: %s", s)
	}
	if s := doJSON(t, f.as("viewer", testTenantB), "GET", p, nil).Body.String(); !strings.Contains(s, `"enabled":false`) {
		t.Errorf("another workspace: %s", s)
	}
	expectCode(t, "no value", doJSON(t, f.as("owner", testTenantA), "PATCH", p, map[string]any{}), http.StatusBadRequest)
}

func TestRepair_LimitsFromEnv(t *testing.T) {
	t.Setenv("REPAIR_MAX_DAYS", "30")
	t.Setenv("REPAIR_MAX_WAITING", "1")
	if l, err := repairLimitsFromEnv(); err != nil || l != (repairLimits{MaxDays: 30, MaxWaiting: 1}) {
		t.Fatalf("%+v %v", l, err)
	}
	t.Setenv("REPAIR_MAX_DAYS", "4")
	if _, err := repairLimitsFromEnv(); err == nil {
		t.Fatal("REPAIR_MAX_DAYS=4 accepted")
	}
}
