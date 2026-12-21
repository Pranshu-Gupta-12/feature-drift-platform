package main

// Task 28 (ADR-0018): reprocess jobs on the real database (migration 0029)
// through the service login: created with an audit event, listed, read,
// cancelled (pending at once, running by request), refused for a baseline
// without statistics, for days outside the tenant's raw-archive retention
// and beyond the waiting cap, and invisible to another tenant. Skips
// without PostgreSQL.

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

func TestIntegration_Reprocess_JobsStoredAuditedIsolated(t *testing.T) {
	requireTestPool(t)
	owner := adminPool(t)
	ctx := context.Background()
	h := newHandlers(newPgxRepository(servicePool(t)), rbacpolicy.MustLoad())
	tenant, other := uuid.NewString(), uuid.NewString()
	seedTenant(t, ctx, tenant)
	seedTenant(t, ctx, other)
	srv := newServer(h, &stubAuthenticator{principal: &authmiddleware.Principal{TenantID: tenant, Subject: "rp-sub", Role: "ml_engineer", AuthMethod: "oidc"}})
	srvOther := newServer(h, &stubAuthenticator{principal: &authmiddleware.Principal{TenantID: other, Subject: "rp-other", Role: "owner", AuthMethod: "oidc"}})

	rec := doJSON(t, srv, "POST", "/v1/models", map[string]string{"name": uniqueName("rp")})
	var m Model
	mustUnmarshal(t, rec.Body.Bytes(), &m)
	rec = doJSON(t, srv, "POST", "/v1/models/"+m.ID+"/versions", map[string]interface{}{"version_label": "v1", "feature_schema": map[string]string{"age": "number"}})
	if rec.Code != 201 {
		t.Fatalf("version: %d %s", rec.Code, rec.Body.String())
	}
	var v ModelVersion
	mustUnmarshal(t, rec.Body.Bytes(), &v)
	var ready, pending string
	if err := owner.QueryRow(ctx, `INSERT INTO baselines (model_version_id, tenant_id, type, computed_stats, stats_status)
		VALUES ($1, $2, 'static', '{"features":{}}', 'ready') RETURNING id::text`, v.ID, tenant).Scan(&ready); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `INSERT INTO baselines (model_version_id, tenant_id, type) VALUES ($1, $2, 'static') RETURNING id::text`,
		v.ID, tenant).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	day := func(back int) string { return time.Now().UTC().AddDate(0, 0, -back).Format(dayLayout) }
	trigger := func(s http.Handler, baseline, from, to string) (int, ReprocessJob) {
		r := doJSON(t, s, "POST", "/v1/models/"+m.ID+"/versions/"+v.ID+"/reprocess", map[string]string{"baseline_id": baseline, "from": from, "to": to})
		var j ReprocessJob
		if r.Code == 202 {
			mustUnmarshal(t, r.Body.Bytes(), &j)
		}
		return r.Code, j
	}

	code, job := trigger(srv, ready, day(3), day(1))
	if code != 202 || job.Status != jobPending || job.DaysTotal != 3 || job.From != day(3) {
		t.Fatalf("create: %d %+v", code, job)
	}
	if c, _ := trigger(srv, pending, day(1), day(1)); c != 409 {
		t.Fatalf("baseline without statistics: %d", c)
	}
	if c, _ := trigger(srvOther, ready, day(1), day(1)); c != 404 {
		t.Fatalf("another tenant's version: %d", c)
	}
	if _, err := owner.Exec(ctx, `UPDATE tenants SET retention_policy = '{"version":1,"raw_archive_days":7}' WHERE id = $1`, tenant); err != nil {
		t.Fatal(err)
	}
	if c, _ := trigger(srv, ready, day(30), day(29)); c != 400 {
		t.Fatalf("outside retention: %d", c)
	}
	trigger(srv, ready, day(1), day(1))
	trigger(srv, ready, day(1), day(1))
	if c, _ := trigger(srv, ready, day(1), day(1)); c != 429 {
		t.Fatalf("fourth waiting job: %d", c)
	}

	if r := doJSON(t, srv, "GET", "/v1/reprocess-jobs/"+job.ID, nil); r.Code != 200 || !strings.Contains(r.Body.String(), `"days_total":3`) {
		t.Fatalf("get: %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(t, srvOther, "GET", "/v1/reprocess-jobs/"+job.ID, nil); r.Code != 404 {
		t.Fatalf("other tenant get: %d", r.Code)
	}
	var list ReprocessJobList
	r := doJSON(t, srv, "GET", "/v1/models/"+m.ID+"/versions/"+v.ID+"/reprocess-jobs?limit=2", nil)
	mustUnmarshal(t, r.Body.Bytes(), &list)
	if r.Code != 200 || len(list.Jobs) != 2 || list.NextCursor == "" {
		t.Fatalf("list: %d %s", r.Code, r.Body.String())
	}
	r = doJSON(t, srv, "GET", "/v1/models/"+m.ID+"/versions/"+v.ID+"/reprocess-jobs?limit=2&cursor="+list.NextCursor, nil)
	list = ReprocessJobList{}
	mustUnmarshal(t, r.Body.Bytes(), &list)
	if r.Code != 200 || len(list.Jobs) != 1 || list.Jobs[0].ID != job.ID {
		t.Fatalf("list page 2: %d %s", r.Code, r.Body.String())
	}

	// cancel: pending at once; running by request (the worker would stop)
	if r := doJSON(t, srv, "POST", "/v1/reprocess-jobs/"+job.ID+"/cancel", nil); r.Code != 202 || !strings.Contains(r.Body.String(), `"status":"cancelled"`) {
		t.Fatalf("cancel pending: %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(t, srv, "POST", "/v1/reprocess-jobs/"+job.ID+"/cancel", nil); r.Code != 409 {
		t.Fatalf("cancel finished: %d", r.Code)
	}
	r = doJSON(t, srv, "GET", "/v1/models/"+m.ID+"/versions/"+v.ID+"/reprocess-jobs", nil)
	list = ReprocessJobList{}
	mustUnmarshal(t, r.Body.Bytes(), &list)
	running := list.Jobs[0].ID
	if _, err := owner.Exec(ctx, `UPDATE reprocess_jobs SET status = 'running', started_at = now() WHERE id = $1`, running); err != nil {
		t.Fatal(err)
	}
	if r := doJSON(t, srvOther, "POST", "/v1/reprocess-jobs/"+running+"/cancel", nil); r.Code != 404 {
		t.Fatalf("other tenant cancel: %d", r.Code)
	}
	if r := doJSON(t, srv, "POST", "/v1/reprocess-jobs/"+running+"/cancel", nil); r.Code != 202 || !strings.Contains(r.Body.String(), `"cancel_requested":true`) {
		t.Fatalf("cancel running: %d %s", r.Code, r.Body.String())
	}

	var created, cancelled int
	for _, o := range outboxRows(t, owner, tenant) {
		switch o.Action {
		case "reprocess_job.created":
			created++
		case "reprocess_job.cancelled":
			cancelled++
		}
	}
	if created != 3 || cancelled != 2 {
		t.Fatalf("audit rows: created %d (want 3), cancelled %d (want 2)", created, cancelled)
	}
	// the service login cannot change what the worker owns
	if _, err := servicePool(t).Exec(ctx, `UPDATE reprocess_jobs SET days_done = 1 WHERE id = $1`, running); err == nil {
		t.Fatal("the registry login changed days_done")
	}
}
