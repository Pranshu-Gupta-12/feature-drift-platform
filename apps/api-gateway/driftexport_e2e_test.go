package main

// Drift results export end-to-end suite (Task 39C, ADR-0031): real Envoy,
// this auth service, the query service, the export worker with its own two
// logins, PostgreSQL, TimescaleDB and MinIO. The suite starts, kills and
// restarts the worker itself (same binary, its environment in
// DRIFTEXPORT_E2E_WORKER_ENV). Runs only in the harness. Environment:
//
//	DRIFTEXPORT_E2E_URL         Envoy's listener
//	DRIFTEXPORT_E2E_MINT_URL    the OIDC stub's /mint; DRIFTEXPORT_E2E_AUD the audience
//	DRIFTEXPORT_E2E_WORKER_BIN  the query service; _WORKER_ENV one KEY=VALUE per line; _WORKER_LOG its log
//	DRIFTEXPORT_E2E_TSDB_DSN    the metrics database as its owner
//	DRIFTEXPORT_E2E_KEYS_OUT    written: "kept <key>" and "gone <key>" lines, checked in the store afterwards
//	TEST_POSTGRES_OWNER_DSN     fixtures (as the table owner)
//
// The worker runs with DRIFT_EXPORT_MAX_ROWS=2000 and DRIFT_EXPORT_LEASE=10s.

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The file gives times in Indian Standard Time.
var ist = time.FixedZone("IST", 5*3600+30*60)

type driftExportE2E struct {
	*keysE2E
	tsdb   *pgxpool.Pool
	worker *exec.Cmd
	log    *os.File
}

func (e *driftExportE2E) startWorker(t *testing.T) {
	t.Helper()
	c := exec.Command(os.Getenv("DRIFTEXPORT_E2E_WORKER_BIN"))
	c.Env = append(os.Environ(), strings.Split(strings.TrimSpace(os.Getenv("DRIFTEXPORT_E2E_WORKER_ENV")), "\n")...)
	c.Stdout, c.Stderr = e.log, e.log
	if err := c.Start(); err != nil {
		t.Fatalf("start the worker: %v", err)
	}
	e.worker = c
}

// killWorker is SIGKILL: no handler of the worker runs.
func (e *driftExportE2E) killWorker() {
	if e.worker != nil {
		_ = e.worker.Process.Kill()
		_ = e.worker.Wait()
		e.worker = nil
	}
}

func (e *driftExportE2E) status(t *testing.T, h map[string]string, id string) exportJob {
	t.Helper()
	r := e.send(t, http.MethodGet, "/v1/export/drift/"+id, h, nil)
	var j exportJob
	if err := json.Unmarshal([]byte(r.body), &j); r.status != 200 || err != nil {
		t.Fatalf("status: %d %s", r.status, r.body)
	}
	return j
}

func (e *driftExportE2E) create(t *testing.T, h map[string]string, body map[string]any) string {
	t.Helper()
	r := e.send(t, http.MethodPost, "/v1/export/drift", h, body)
	var j exportJob
	_ = json.Unmarshal([]byte(r.body), &j)
	if r.status != 202 || !r.upstream || j.Status != "pending" {
		t.Fatalf("create: %d %s", r.status, r.body)
	}
	return j.JobID
}

func (e *driftExportE2E) wait(t *testing.T, h map[string]string, id, want string) exportJob {
	t.Helper()
	var j exportJob
	waitUntil(90*time.Second, func() bool {
		j = e.status(t, h, id)
		return j.Status != "pending" && j.Status != "running" || j.Status == want
	})
	if j.Status != want {
		t.Fatalf("job is %+v, want %s", j, want)
	}
	return j
}

// file downloads a completed export and compares it, line by line, with the
// tenant's rows in the metrics database.
func (e *driftExportE2E) file(t *testing.T, h map[string]string, j exportJob, tenant, version, res string, from, to time.Time) [][]string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, e.url+"/v1/export/drift/"+j.JobID+"/download", nil)
	for k, v := range h {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/csv; charset=utf-8" {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("download: %d %q %s", resp.StatusCode, resp.Header.Get("Content-Type"), b)
	}
	got, err := csv.NewReader(resp.Body).ReadAll()
	if err != nil || len(got) == 0 {
		t.Fatalf("the file is not CSV: %v", err)
	}
	if strings.Join(got[0], ",") != "model_version_id,resolution,window_start,window_end,feature_name,metric_type,value,sample_count" {
		t.Fatalf("header: %v", got[0])
	}
	got = got[1:]
	rows, err := e.tsdb.Query(context.Background(), `SELECT window_start, window_end, feature_name, metric_type, value, sample_count
		FROM drift_metrics_rollups WHERE tenant_id = $1::uuid AND model_version_id = $2::uuid AND resolution = $3 AND window_start >= $4 AND window_start < $5
		ORDER BY window_start, feature_name COLLATE "C", metric_type COLLATE "C"`, tenant, version, res, from, to.AddDate(0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var a, b time.Time
		var f, m string
		var v float64
		var c int64
		if err := rows.Scan(&a, &b, &f, &m, &v, &c); err != nil {
			t.Fatal(err)
		}
		if f == "=1+1" {
			f = "'=1+1"
		}
		if n >= len(got) {
			t.Fatalf("the file ends after %d rows", n)
		}
		g := got[n]
		gv, err := strconv.ParseFloat(g[6], 64)
		if err != nil || gv != v || strings.Join(g[:6], "|") != strings.Join([]string{version, res, a.In(ist).Format(time.RFC3339), b.In(ist).Format(time.RFC3339), f, m}, "|") ||
			g[7] != strconv.FormatInt(c, 10) {
			t.Fatalf("row %d: %v, want %s %s %s %v", n+1, g, a, f, m, v)
		}
		n++
	}
	if rows.Err() != nil || n != len(got) || j.RowCount == nil || *j.RowCount != n {
		t.Fatalf("file %d rows, database %d, row_count %v (%v)", len(got), n, j.RowCount, rows.Err())
	}
	return got
}

func TestDriftExportE2E_RequestDownloadKillExpire(t *testing.T) {
	u := os.Getenv("DRIFTEXPORT_E2E_URL")
	if u == "" {
		t.Skip("DRIFTEXPORT_E2E_URL not set: the drift export end-to-end suite runs in the harness only")
	}
	t.Setenv("APIKEYS_E2E_URL", u)
	t.Setenv("APIKEYS_E2E_MINT_URL", os.Getenv("DRIFTEXPORT_E2E_MINT_URL"))
	t.Setenv("APIKEYS_E2E_AUD", os.Getenv("DRIFTEXPORT_E2E_AUD"))
	t.Setenv("APIKEYS_E2E_WINDOW", "24h")
	t.Setenv("APIKEYS_E2E_CACHE_TTL", "5m")
	e := &driftExportE2E{keysE2E: setupKeysE2E(t)}
	ctx := context.Background()
	var err error
	if e.tsdb, err = pgxpool.New(ctx, os.Getenv("DRIFTEXPORT_E2E_TSDB_DSN")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.tsdb.Close)
	if e.log, err = os.OpenFile(os.Getenv("DRIFTEXPORT_E2E_WORKER_LOG"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.killWorker(); e.log.Close() })
	keys, err := os.Create(os.Getenv("DRIFTEXPORT_E2E_KEYS_OUT"))
	if err != nil {
		t.Fatal(err)
	}
	defer keys.Close()

	// A: one model, version v with 400 days of results, version big with too many. B: another workspace,
	// with rows under A's version id that must never appear.
	a, b := e.tenant(t, "t39c-a"), e.tenant(t, "t39c-b")
	var model, v, big string
	if err := e.db.QueryRow(ctx, `INSERT INTO models (tenant_id, name) VALUES ($1::uuid, 't39c') RETURNING id::text`, a).Scan(&model); err != nil {
		t.Fatal(err)
	}
	for label, dst := range map[string]*string{"v1": &v, "v2": &big} {
		if err := e.db.QueryRow(ctx, `INSERT INTO model_versions (model_id, tenant_id, version_label, feature_schema, status)
			VALUES ($1::uuid, $2::uuid, $3, '{"age":"number"}', 'active') RETURNING id::text`, model, a, label).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	seed := `INSERT INTO drift_metrics_rollups (tenant_id, model_version_id, feature_name, metric_type, resolution, window_start, window_end, value, sample_count)
		SELECT $1::uuid, $2::uuid, s.f, s.m, '1d', d, d + interval '1 day', extract(epoch FROM d) / 1e9 + length(s.f) / 7.0, 100 + length(s.m)
		  FROM generate_series($3::timestamptz - make_interval(days => $4), $3::timestamptz, interval '1 day') d,
		       unnest($5::text[], $6::text[]) s(f, m)`
	f, m := []string{"age", "=1+1", "price", "price"}, []string{"psi", "ks", "rmse", "bias"}
	for _, s := range []struct {
		tenant, version string
		days            int
		f, m            []string
	}{{a, v, 400, f, m}, {b, v, 20, f, m}, {a, big, 300, []string{"a", "b", "c", "d", "e", "f", "g"}, []string{"psi", "psi", "psi", "psi", "psi", "psi", "psi"}}} {
		if _, err := e.tsdb.Exec(ctx, seed, s.tenant, s.version, today, s.days, s.f, s.m); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	if _, err := e.tsdb.Exec(ctx, `INSERT INTO drift_metrics_rollups (tenant_id, model_version_id, feature_name, metric_type, resolution, window_start, window_end, value, sample_count)
		SELECT $1::uuid, $2::uuid, 'age', 'psi', '1h', h, h + interval '1 hour', 0.25, 10
		  FROM generate_series($3::timestamptz - interval '3 days', $3::timestamptz, interval '1 hour') h`, a, v, today); err != nil {
		t.Fatalf("seed hours: %v", err)
	}
	t.Cleanup(func() {
		_, _ = e.tsdb.Exec(context.Background(), `DELETE FROM drift_metrics_rollups WHERE model_version_id IN ($1::uuid, $2::uuid)`, v, big)
	})

	// Who may: a viewer may; a billing admin, an API key and another workspace may not.
	viewer, viewerB := e.bearer(t, a, "viewer"), e.bearer(t, b, "viewer")
	req := map[string]any{"model_version_id": v}
	if r := e.send(t, http.MethodPost, "/v1/export/drift", e.bearer(t, a, "billing_admin"), req); r.status != 403 || r.upstream {
		t.Fatalf("billing admin: %d", r.status)
	}
	if r := e.send(t, http.MethodPost, "/v1/export/drift", map[string]string{"X-Api-Key": "not-a-key"}, req); r.status != 401 || r.upstream {
		t.Fatalf("API key: %d", r.status)
	}
	if r := e.send(t, http.MethodPost, "/v1/export/drift", viewerB, req); r.status != 404 {
		t.Fatalf("B exports A's version: %d", r.status)
	}
	if r := e.send(t, http.MethodPost, "/v1/export/drift", viewer, map[string]any{"model_version_id": v, "raw": true}); r.status != 400 {
		t.Fatalf("unknown field: %d", r.status)
	}

	// Three may wait, a fourth may not; nothing can be downloaded yet.
	from := today.AddDate(0, 0, -364)
	daily := e.create(t, viewer, req)
	hourly := e.create(t, viewer, map[string]any{"model_version_id": v, "resolution": "1h", "from": today.AddDate(0, 0, -2).Format("2006-01-02")})
	filtered := e.create(t, viewer, map[string]any{"model_version_id": v, "feature_names": []string{"=1+1"}, "metric_types": []string{"ks"}})
	if r := e.send(t, http.MethodPost, "/v1/export/drift", viewer, req); r.status != 429 {
		t.Fatalf("a fourth export: %d", r.status)
	}
	if r := e.send(t, http.MethodGet, "/v1/export/drift/"+daily+"/download", viewer, nil); r.status != 409 {
		t.Fatalf("download before the worker ran: %d", r.status)
	}
	e.startWorker(t)
	j := e.wait(t, viewer, daily, "completed")
	if got := e.file(t, viewer, j, a, v, "1d", from, today); len(got) != 365*4 {
		t.Fatalf("daily: %d rows, want %d", len(got), 365*4)
	}
	if got := e.file(t, viewer, e.wait(t, viewer, hourly, "completed"), a, v, "1h", today.AddDate(0, 0, -2), today); len(got) != 49 {
		t.Fatalf("hourly: %d rows, want 49", len(got))
	}
	if j := e.wait(t, viewer, filtered, "completed"); j.RowCount == nil || *j.RowCount != 365 {
		t.Fatalf("filtered: %+v", j)
	}
	for _, p := range []string{daily, daily + "/download"} {
		if r := e.send(t, http.MethodGet, "/v1/export/drift/"+p, viewerB, nil); r.status != 404 {
			t.Fatalf("B reads A's export: %d", r.status)
		}
	}
	// Too many rows: failed with the reason, never a cut file.
	tooMany := e.create(t, viewer, map[string]any{"model_version_id": big})
	e.wait(t, viewer, tooMany, "failed")
	if r := e.send(t, http.MethodGet, "/v1/export/drift/"+tooMany, viewer, nil); !strings.Contains(r.body, `"error":"too_many_rows"`) {
		t.Fatalf("too many rows: %s", r.body)
	}

	// The worker is killed while it reads (the results are locked, so it is certainly in the middle).
	lock, err := e.tsdb.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(ctx) }()
	if _, err := lock.Exec(ctx, `LOCK TABLE drift_metrics_rollups IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	killed := e.create(t, viewer, req)
	if !waitUntil(60*time.Second, func() bool {
		var n int
		err := e.tsdb.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE usename = 'fddp_metrics_exporter' AND wait_event_type = 'Lock'`).Scan(&n)
		return err == nil && n > 0
	}) {
		t.Fatal("the worker never started reading")
	}
	e.killWorker()
	if err := lock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if j := e.status(t, viewer, killed); j.Status != "running" {
		t.Fatalf("after the kill: %+v", j)
	}
	if r := e.send(t, http.MethodGet, "/v1/export/drift/"+killed+"/download", viewer, nil); r.status != 409 {
		t.Fatalf("download after the kill: %d", r.status)
	}
	e.startWorker(t)
	e.file(t, viewer, e.wait(t, viewer, killed, "completed"), a, v, "1d", from, today)
	var attempt int
	var kept string
	if err := e.db.QueryRow(ctx, `SELECT attempt, object_key FROM drift_exports WHERE id = $1::uuid`, killed).Scan(&attempt, &kept); err != nil || attempt != 2 {
		t.Fatalf("attempt %d (%v), want 2", attempt, err)
	}

	// Expiry: the file is deleted and the job says so.
	var gone string
	if err := e.db.QueryRow(ctx, `UPDATE drift_exports SET expires_at = now() - interval '1 second' WHERE id = $1::uuid RETURNING object_key`, daily).Scan(&gone); err != nil {
		t.Fatal(err)
	}
	if r := e.send(t, http.MethodGet, "/v1/export/drift/"+daily+"/download", viewer, nil); r.status != 410 {
		t.Fatalf("download after expiry: %d", r.status)
	}
	if !waitUntil(60*time.Second, func() bool { return e.status(t, viewer, daily).Status == "expired" }) {
		t.Fatal("the job did not expire")
	}
	fmt.Fprintf(keys, "kept %s\ngone %s\n", kept, gone)

	// Every accepted request is audited, with the person and without a feature name.
	var n int
	var leaked bool
	if err := e.db.QueryRow(ctx, `SELECT count(*), coalesce(bool_or(position('=1+1' in convert_from(payload, 'UTF8')) > 0), false) FROM audit_outbox
		WHERE tenant_id = $1::uuid AND action = 'drift_export.created' AND actor_subject = 't35-viewer'`, a).Scan(&n, &leaked); err != nil || n != 5 || leaked {
		t.Fatalf("audit: %d events (want 5), feature name in payload %v (%v)", n, leaked, err)
	}
}
