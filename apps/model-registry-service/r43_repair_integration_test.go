package main

// Task 43 (ADR-0035): model repairs on the real database (migration 0042)
// through the service login: the setting, a repair, two approvals at the same
// time, the file, the audit events and another tenant. Skips without PostgreSQL.

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

func TestIntegration_Repair_DecidedOnceAuditedIsolated(t *testing.T) {
	requireTestPool(t)
	owner := adminPool(t)
	ctx := context.Background()
	h := newHandlers(newPgxRepository(servicePool(t)), rbacpolicy.MustLoad())
	tenant, other := uuid.NewString(), uuid.NewString()
	seedTenant(t, ctx, tenant)
	seedTenant(t, ctx, other)
	as := func(tenantID string) http.Handler {
		return newServer(h, &stubAuthenticator{principal: &authmiddleware.Principal{TenantID: tenantID, Subject: "rep-sub", Role: "admin", AuthMethod: "oidc"}})
	}
	srv, srvOther := as(tenant), as(other)

	var m Model
	mustUnmarshal(t, doJSON(t, srv, "POST", "/v1/models", map[string]string{"name": uniqueName("rep")}).Body.Bytes(), &m)
	rec := doJSON(t, srv, "POST", "/v1/models/"+m.ID+"/versions", map[string]any{"version_label": "v1",
		"feature_schema": map[string]string{"x": "number"}, "prediction_schema": map[string]string{"bad": "boolean", "risk": "number"},
		"performance_spec": map[string]any{"targets": []map[string]any{{"label": "bad", "task": "binary", "score": "risk"}}}})
	expectCode(t, "version", rec, 201)
	var v ModelVersion
	mustUnmarshal(t, rec.Body.Bytes(), &v)
	path := "/v1/models/" + m.ID + "/versions/" + v.ID + "/repairs"

	expectCode(t, "off by default", doJSON(t, srv, "POST", path, repairBody()), 409)
	for i := 0; i < 2; i++ { // the second one changes nothing
		expectCode(t, "turn on", doJSON(t, srv, "PATCH", "/v1/training-setting", map[string]bool{"enabled": true}), 200)
	}
	if s := doJSON(t, srvOther, "GET", "/v1/training-setting", nil).Body.String(); s != "{\"enabled\":false}\n" {
		t.Errorf("another tenant's setting: %s", s)
	}
	start := func() Repair {
		rec := doJSON(t, srv, "POST", path, with(repairBody(), "costs", map[string]float64{"missed_yes": 5, "false_yes": 1}))
		expectCode(t, "create", rec, 202)
		var j Repair
		mustUnmarshal(t, rec.Body.Bytes(), &j)
		return j
	}
	finish := func(id string) {
		t.Helper()
		if _, err := owner.Exec(ctx, `UPDATE repair_jobs SET status = 'completed', result = $2::jsonb, finished_at = now(),
			file_expires_at = now() + interval '30 days' WHERE id = $1::uuid`, id, repairResultJSON); err != nil {
			t.Fatal(err)
		}
		if _, err := owner.Exec(ctx, `INSERT INTO repair_model_files (job_id, tenant_id, content) VALUES ($1::uuid, $2::uuid, '\x6f6e6e78')`, id, tenant); err != nil {
			t.Fatal(err)
		}
	}
	job, rejected, waiting := start(), start(), start()
	expectCode(t, "fourth waiting", doJSON(t, srv, "POST", path, repairBody()), 429)
	finish(job.ID)
	finish(rejected.ID)

	// Two people approve at the same moment: one version, one event.
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i, label := range []string{"v2", "v3"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = doJSON(t, srv, "POST", "/v1/repairs/"+job.ID+"/approve", map[string]string{"candidate": "new_model", "version_label": label}).Code
		}()
	}
	wg.Wait()
	if codes[0]+codes[1] != 200+409 {
		t.Fatalf("two approvals: %v", codes)
	}
	var versions int
	var threshold string
	if err := owner.QueryRow(ctx, `SELECT count(*), max(performance_spec #>> '{targets,0,threshold}') FROM model_versions
		WHERE model_id = $1::uuid AND version_label <> 'v1'`, m.ID).Scan(&versions, &threshold); err != nil || versions != 1 || threshold != "0.35" {
		t.Fatalf("created versions: %d, threshold %s, %v", versions, threshold, err)
	}
	expectCode(t, "label taken", doJSON(t, srv, "POST", "/v1/repairs/"+rejected.ID+"/approve", map[string]string{"candidate": "new_model", "version_label": "v1"}), 409)
	expectCode(t, "reject", doJSON(t, srv, "POST", "/v1/repairs/"+rejected.ID+"/reject", nil), 200)
	expectCode(t, "no result yet", doJSON(t, srv, "POST", "/v1/repairs/"+waiting.ID+"/reject", nil), 409)

	if s := doJSON(t, srv, "GET", "/v1/repairs/"+job.ID+"/model", nil).Body.String(); s != "onnx" {
		t.Errorf("file: %q", s)
	}
	var got Repair
	mustUnmarshal(t, doJSON(t, srv, "GET", "/v1/repairs/"+job.ID, nil).Body.Bytes(), &got)
	if got.Decision != decisionApproved || got.Best != "new_model" || len(got.Result) == 0 || got.DecidedAt == nil || time.Since(*got.DecidedAt) > time.Hour {
		t.Errorf("read back: %+v", got)
	}
	var list RepairList
	mustUnmarshal(t, doJSON(t, srv, "GET", path, nil).Body.Bytes(), &list)
	if len(list.Repairs) != 3 || list.Repairs[0].ID != waiting.ID {
		t.Errorf("list: %+v", list)
	}
	for _, p := range []string{path, "/v1/repairs/" + job.ID, "/v1/repairs/" + job.ID + "/model"} {
		expectCode(t, "another tenant "+p, doJSON(t, srvOther, "GET", p, nil), 404)
	}
	if _, err := owner.Exec(ctx, `UPDATE repair_jobs SET file_expires_at = now() WHERE id = $1::uuid`, job.ID); err != nil {
		t.Fatal(err)
	}
	expectCode(t, "expired", doJSON(t, srv, "GET", "/v1/repairs/"+job.ID+"/model", nil), 410)

	want := map[string]int{"training_setting.updated": 1, "repair.created": 3, "repair.approved": 1, "repair.rejected": 1, "model_version.created": 2}
	rows, err := owner.Query(ctx, `SELECT action, count(*) FROM audit_outbox WHERE tenant_id = $1::uuid GROUP BY action`, tenant)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]int{}
	for rows.Next() {
		var a string
		var n int
		if err := rows.Scan(&a, &n); err != nil {
			t.Fatal(err)
		}
		seen[a] = n
	}
	for a, n := range want {
		if seen[a] != n {
			t.Errorf("audit %s: %d events, want %d", a, seen[a], n)
		}
	}
}
