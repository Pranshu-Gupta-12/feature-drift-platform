package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/feature-drift-platform/packages/audit/audittest"
)

// Task 39B (ADR-0030): rolling baselines.

func rollingBody(cfg interface{}) map[string]interface{} {
	return map[string]interface{}{"type": "rolling", "rolling_window_config": cfg}
}

func TestR39B_CreateRolling(t *testing.T) {
	for _, days := range []int{7, 30, 90} {
		repo := newFakeRepo()
		rec := do(t, newTestServer(repo, human(tenantA, "ml_engineer")), http.MethodPost, createPath(modelA, versionA), rollingBody(map[string]int{"days": days}))
		if rec.Code != http.StatusCreated {
			t.Fatalf("days %d: %d %s", days, rec.Code, rec.Body)
		}
		var b Baseline
		if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
			t.Fatal(err)
		}
		if b.Type != "rolling" || b.RollingWindowConfig == nil || b.RollingWindowConfig.Days != days || b.ReferencePointer != nil || b.Window != nil {
			t.Fatalf("created %+v", b)
		}
		if repo.lastTenant != tenantA {
			t.Fatalf("tenant = %s", repo.lastTenant)
		}
	}
}

func TestR39B_RollingValidation(t *testing.T) {
	cases := []struct{ name, body, field, msg string }{
		{"no window", `{"type":"rolling"}`, "rolling_window_config", "required"},
		{"null window", `{"type":"rolling","rolling_window_config":null}`, "rolling_window_config", "7 to 90"},
		{"empty window", `{"type":"rolling","rolling_window_config":{}}`, "rolling_window_config", "7 to 90"},
		{"too short", `{"type":"rolling","rolling_window_config":{"days":6}}`, "rolling_window_config", "7 to 90"},
		{"too long", `{"type":"rolling","rolling_window_config":{"days":91}}`, "rolling_window_config", "7 to 90"},
		{"not whole", `{"type":"rolling","rolling_window_config":{"days":7.5}}`, "rolling_window_config", "7 to 90"},
		{"text", `{"type":"rolling","rolling_window_config":{"days":"30"}}`, "rolling_window_config", "7 to 90"},
		{"another key", `{"type":"rolling","rolling_window_config":{"days":30,"step":1}}`, "rolling_window_config", "7 to 90"},
		{"a list", `{"type":"rolling","rolling_window_config":[30]}`, "rolling_window_config", "7 to 90"},
		{"a pointer", `{"type":"rolling","rolling_window_config":{"days":30},"reference_pointer":"s3://abc/k"}`, "reference_pointer", "only valid"},
		{"a window supplied", `{"type":"rolling","rolling_window_config":{"days":30},"window":{}}`, "window", "managed by the server"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := newFakeRepo()
			rec := do(t, newTestServer(repo, human(tenantA, "owner")), http.MethodPost, createPath(modelA, versionA), c.body)
			if rec.Code != http.StatusBadRequest || !hasField(fieldErrors(t, rec), c.field, c.msg) {
				t.Fatalf("%d %s, want 400 on %s (%s)", rec.Code, rec.Body, c.field, c.msg)
			}
			if repo.calls != 0 {
				t.Fatal("invalid request reached the database")
			}
		})
	}
}

// On the real database: stored with its window's length, listed, audited;
// the window appears once the stats worker has computed it.
func TestIntegration_R39B_RollingBaseline(t *testing.T) {
	e := newE2E(t)
	owner := ownerPool(t)
	a := seed(t, e.pool)
	tok := e.iss.token(t, e.iss.key, e.iss.claims(a.tenant, "ml_engineer"))
	code, body := e.call(t, http.MethodPost, createPath(a.model, a.version), tok, rollingBody(map[string]int{"days": 14}))
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	var b Baseline
	if err := json.Unmarshal([]byte(body), &b); err != nil {
		t.Fatal(err)
	}
	if b.StatsStatus != "pending" || b.RollingWindowConfig == nil || b.RollingWindowConfig.Days != 14 || b.Window != nil {
		t.Fatalf("created %s", body)
	}
	rows, err := audittest.OutboxForResource(context.Background(), owner, a.tenant, "baseline", b.ID)
	if err != nil || len(rows) != 1 || !strings.Contains(string(rows[0].Payload), `"rolling_days"`) {
		t.Fatalf("audit rows %d, err %v", len(rows), err)
	}
	if code, body = e.call(t, http.MethodGet, createPath(a.model, a.version), tok, nil); code != http.StatusOK || !strings.Contains(body, `"rolling_window_config":{"days":14}`) {
		t.Fatalf("list: %d %s", code, body)
	}
	var ok bool
	if err := owner.QueryRow(context.Background(), `SELECT rolling_baseline_done($1::uuid, $2::uuid, (now() AT TIME ZONE 'UTC')::date - 1, 3, '{"format_version":1,"features":{}}', NULL)`,
		a.tenant, b.ID).Scan(&ok); err != nil || !ok {
		t.Fatalf("store statistics: %v %v", ok, err)
	}
	code, body = e.call(t, http.MethodGet, getPath(a.model, a.version, b.ID), tok, nil)
	b = Baseline{}
	if err := json.Unmarshal([]byte(body), &b); err != nil || code != http.StatusOK {
		t.Fatalf("get: %d %s", code, body)
	}
	if b.StatsStatus != "ready" || b.Window == nil || b.Window.DaysWithData != 3 || b.RefreshedAt == nil || b.RefreshError != nil {
		t.Fatalf("ready baseline: %s", body)
	}
}
