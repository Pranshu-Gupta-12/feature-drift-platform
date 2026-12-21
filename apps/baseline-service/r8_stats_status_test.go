package main

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5"
)

// r8 (migration 0022): the statistics lifecycle is visible in the API and
// is never client-writable.

func TestCreate_StatsFieldsAreServerManaged(t *testing.T) {
	repo := newFakeRepo()
	srv := newTestServer(repo, human(tenantA, "ml_engineer"))
	for _, field := range []string{"stats_status", "stats_error", "stats_skipped"} {
		body := map[string]interface{}{"type": "static", "reference_pointer": pointerA, field: "ready"}
		rec := do(t, srv, http.MethodPost, createPath(modelA, versionA), body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400; body=%s", field, rec.Code, rec.Body.String())
		}
		if errs := fieldErrors(t, rec); !hasField(errs, field, "managed by the server") {
			t.Fatalf("%s: want a server-managed error on the field, got %+v", field, errs)
		}
	}
	if repo.calls != 0 {
		t.Fatal("repository called for a refused body")
	}
}

func TestGet_ShowsStatsStatusErrorAndSkipped(t *testing.T) {
	repo := newFakeRepo()
	srv := newTestServer(repo, human(tenantA, "viewer"))
	msg := "no archive files under reference_pointer"
	repo.baselines[tenantA]["c0000000-0000-4000-8000-0000000000f1"] = &Baseline{
		ID: "c0000000-0000-4000-8000-0000000000f1", ModelVersionID: versionA, Type: "static",
		StatsStatus: "failed", StatsError: &msg,
	}
	repo.baselines[tenantA]["c0000000-0000-4000-8000-0000000000f2"] = &Baseline{
		ID: "c0000000-0000-4000-8000-0000000000f2", ModelVersionID: versionA, Type: "static",
		StatsStatus: "ready", ComputedStats: json.RawMessage(`{"format_version":1,"features":{}}`),
		StatsSkipped: json.RawMessage(`{"embedding":"unsupported type: number-array"}`),
	}
	var failed, ready map[string]interface{}
	rec := do(t, srv, http.MethodGet, getPath(modelA, versionA, "c0000000-0000-4000-8000-0000000000f1"), nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &failed)
	if rec.Code != http.StatusOK || failed["stats_status"] != "failed" || failed["stats_error"] != msg {
		t.Fatalf("failed baseline: %d %s", rec.Code, rec.Body.String())
	}
	if _, ok := failed["stats_skipped"]; ok {
		t.Fatalf("stats_skipped must be omitted when empty: %s", rec.Body.String())
	}
	rec = do(t, srv, http.MethodGet, getPath(modelA, versionA, "c0000000-0000-4000-8000-0000000000f2"), nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &ready)
	skipped, _ := ready["stats_skipped"].(map[string]interface{})
	if rec.Code != http.StatusOK || ready["stats_status"] != "ready" || skipped["embedding"] != "unsupported type: number-array" {
		t.Fatalf("ready baseline: %d %s", rec.Code, rec.Body.String())
	}
	if _, ok := ready["stats_error"]; ok {
		t.Fatalf("stats_error must be omitted when NULL: %s", rec.Body.String())
	}
}

// Real database: a new baseline is pending; once statistics are stored
// (as the stats worker does) the API reports ready.
func TestIntegration_StatsStatusLifecycle(t *testing.T) {
	e := newE2E(t)
	a := seed(t, e.pool)
	tok := e.iss.token(t, e.iss.key, e.iss.claims(a.tenant, "ml_engineer"))
	code, body := e.call(t, http.MethodPost, createPath(a.model, a.version), tok, staticBody(pointerA))
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	var created map[string]interface{}
	_ = json.Unmarshal([]byte(body), &created)
	id, _ := created["id"].(string)
	if created["stats_status"] != "pending" {
		t.Fatalf("new baseline: %s", body)
	}
	if err := tenantTx(t, e.pool, a.tenant, func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(),
			`UPDATE baselines SET computed_stats = '{"format_version":1,"features":{}}' WHERE id = $1::uuid`, id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	code, body = e.call(t, http.MethodGet, getPath(a.model, a.version, id), tok, nil)
	var got map[string]interface{}
	_ = json.Unmarshal([]byte(body), &got)
	if code != http.StatusOK || got["stats_status"] != "ready" || got["computed_stats"] == nil {
		t.Fatalf("after stats: %d %s", code, body)
	}
}
