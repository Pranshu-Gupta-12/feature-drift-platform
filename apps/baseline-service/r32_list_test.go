package main

// Task 32 (ADR-0022): GET /v1/models/{id}/versions/{version_id}/baselines.
// Unit tests run against the fake repository; TestIntegration_R32_* runs
// against the real database and skips without one.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func listPath(model, version string, q url.Values) string {
	p := createPath(model, version)
	if len(q) > 0 {
		p += "?" + q.Encode()
	}
	return p
}

func decodeList(t *testing.T, body string) BaselineList {
	t.Helper()
	var out BaselineList
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("decode list: %v: %s", err, body)
	}
	return out
}

func TestR32_ListNewestFirstAndPaging(t *testing.T) {
	repo := newFakeRepo()
	srv := newTestServer(repo, human(tenantA, "ml_engineer"))
	var created []string
	for i := 0; i < 5; i++ {
		rec := do(t, srv, http.MethodPost, createPath(modelA, versionA), staticBody(pointerA))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %d: %d %s", i, rec.Code, rec.Body)
		}
		var b Baseline
		_ = json.Unmarshal(rec.Body.Bytes(), &b)
		created = append(created, b.ID)
	}
	var seen []string
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 5 {
			t.Fatal("paging did not end")
		}
		q := url.Values{"limit": {"2"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		rec := do(t, srv, http.MethodGet, listPath(modelA, versionA, q), nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("list: %d %s", rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), "computed_stats") || strings.Contains(rec.Body.String(), "reference_pointer") {
			t.Fatalf("list exposes more than the summary: %s", rec.Body)
		}
		page := decodeList(t, rec.Body.String())
		if len(page.Baselines) > 2 {
			t.Fatalf("page of %d", len(page.Baselines))
		}
		for _, b := range page.Baselines {
			if b.StatsStatus != "pending" || b.Type != "static" || b.ModelVersionID != versionA || b.CreatedAt.IsZero() {
				t.Fatalf("summary: %+v", b)
			}
			seen = append(seen, b.ID)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if len(seen) != len(created) {
		t.Fatalf("listed %d, created %d", len(seen), len(created))
	}
	for i := range seen {
		if seen[i] != created[len(created)-1-i] {
			t.Fatalf("order: listed %v, created %v (want newest first)", seen, created)
		}
	}
}

func TestR32_ListEmptyIsAnEmptyArray(t *testing.T) {
	srv := newTestServer(newFakeRepo(), human(tenantA, "viewer"))
	rec := do(t, srv, http.MethodGet, listPath(modelA, versionA, nil), nil)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"baselines":[]}` {
		t.Fatalf("empty list: %d %s", rec.Code, rec.Body)
	}
}

func TestR32_ListValidation(t *testing.T) {
	srv := newTestServer(newFakeRepo(), human(tenantA, "owner"))
	for _, c := range []struct {
		q     string
		field string
	}{
		{"limit=0", "limit"}, {"limit=101", "limit"}, {"limit=abc", "limit"}, {"limit=", "limit"},
		{"limit=5&limit=6", "limit"}, {"cursor=%25%25", "cursor"}, {"cursor=bm90LWEtY3Vyc29y", "cursor"},
		{"cursor=" + strings.Repeat("A", 129), "cursor"},
	} {
		rec := do(t, srv, http.MethodGet, createPath(modelA, versionA)+"?"+c.q, nil)
		if rec.Code != http.StatusBadRequest || !hasField(fieldErrors(t, rec), c.field, "") {
			t.Fatalf("%s: %d %s", c.q, rec.Code, rec.Body)
		}
	}
	if rec := do(t, srv, http.MethodGet, listPath("not-a-uuid", versionA, nil), nil); rec.Code != http.StatusBadRequest || !hasField(fieldErrors(t, rec), "id", "UUID") {
		t.Fatalf("bad model uuid: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, srv, http.MethodGet, listPath(modelA, versionA, url.Values{"limit": {"100"}}), nil); rec.Code != http.StatusOK {
		t.Fatalf("limit 100: %d %s", rec.Code, rec.Body)
	}
}

// Another tenant's version, a wrong parent model and a missing version
// give the same 404 body, so the list never reveals cross-tenant existence.
func TestR32_ListNotFoundIsUniform(t *testing.T) {
	repo := newFakeRepo()
	srvA := newTestServer(repo, human(tenantA, "owner"))
	if rec := do(t, srvA, http.MethodPost, createPath(modelA, versionA), staticBody(pointerA)); rec.Code != http.StatusCreated {
		t.Fatalf("seed: %d", rec.Code)
	}
	srvB := newTestServer(repo, human(tenantB, "owner"))
	var bodies []string
	for _, c := range []struct {
		srv            http.Handler
		model, version string
	}{
		{srvB, modelA, versionA}, // tenant A's version, asked by tenant B
		{srvA, modelB, versionA}, // wrong parent model
		{srvA, modelA, missing},  // missing version
		{srvA, modelB, versionB}, // tenant B's version, asked by tenant A
	} {
		rec := do(t, c.srv, http.MethodGet, listPath(c.model, c.version, nil), nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s/%s: %d %s", c.model, c.version, rec.Code, rec.Body)
		}
		bodies = append(bodies, rec.Body.String())
	}
	for _, b := range bodies {
		if b != bodies[0] {
			t.Fatalf("404 bodies differ: %v", bodies)
		}
	}
	if repo.lastTenant != tenantA {
		t.Fatalf("repository called with tenant %q", repo.lastTenant)
	}
}

func TestR32_ListRBAC(t *testing.T) {
	for _, c := range []struct {
		role string
		want int
	}{
		{"owner", http.StatusOK}, {"admin", http.StatusOK}, {"ml_engineer", http.StatusOK}, {"viewer", http.StatusOK},
		{"", http.StatusForbidden}, {"auditor", http.StatusForbidden},
	} {
		repo := newFakeRepo()
		rec := do(t, newTestServer(repo, human(tenantA, c.role)), http.MethodGet, listPath(modelA, versionA, nil), nil)
		if rec.Code != c.want {
			t.Fatalf("role %q: %d %s, want %d", c.role, rec.Code, rec.Body, c.want)
		}
		if c.want == http.StatusForbidden && repo.calls != 0 {
			t.Fatalf("role %q reached the repository", c.role)
		}
	}
	if rec := do(t, newTestServer(newFakeRepo(), nil), http.MethodGet, listPath(modelA, versionA, nil), nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no credentials: %d", rec.Code)
	}
}

func TestR32_CursorRoundTrip(t *testing.T) {
	if c, ok := decodeBaselineCursor(""); !ok || c != nil {
		t.Fatal("empty cursor")
	}
	in := baselineCursor{CreatedAt: mustTime(t, "2026-12-20T10:11:12.123456Z"), ID: versionA}
	out, ok := decodeBaselineCursor(in.encode())
	if !ok || !out.CreatedAt.Equal(in.CreatedAt) || out.ID != in.ID {
		t.Fatalf("round trip: %+v %v", out, ok)
	}
}

// ---- real database ----

func TestIntegration_R32_ListBaselines(t *testing.T) {
	e := newE2E(t)
	a, b := seed(t, e.pool), seed(t, e.pool)
	tokA := e.iss.token(t, e.iss.key, e.iss.claims(a.tenant, "ml_engineer"))
	tokB := e.iss.token(t, e.iss.key, e.iss.claims(b.tenant, "owner"))
	var ids []string
	for i := 0; i < 3; i++ {
		code, body := e.call(t, http.MethodPost, createPath(a.model, a.version), tokA, staticBody(pointerA))
		if code != http.StatusCreated {
			t.Fatalf("create: %d %s", code, body)
		}
		var bl Baseline
		_ = json.Unmarshal([]byte(body), &bl)
		ids = append(ids, bl.ID)
	}
	if code, body := e.call(t, http.MethodPost, createPath(b.model, b.version), tokB, staticBody("s3://tenant-b/baselines/b.parquet")); code != http.StatusCreated {
		t.Fatalf("create B: %d %s", code, body)
	}

	// Tenant A, two pages of two: exactly its three baselines, newest first.
	var seen []string
	cursor := ""
	for pages := 0; pages < 3; pages++ {
		q := url.Values{"limit": {"2"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		code, body := e.call(t, http.MethodGet, listPath(a.model, a.version, q), tokA, nil)
		if code != http.StatusOK {
			t.Fatalf("list A: %d %s", code, body)
		}
		page := decodeList(t, body)
		for _, s := range page.Baselines {
			if s.ModelVersionID != a.version || s.StatsStatus != "pending" {
				t.Fatalf("summary: %+v", s)
			}
			seen = append(seen, s.ID)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if strings.Join(seen, ",") != strings.Join([]string{ids[2], ids[1], ids[0]}, ",") {
		t.Fatalf("listed %v, created %v (want exactly these, newest first)", seen, ids)
	}

	// Tenant B: its own one only; tenant A's version is a 404, like a
	// guessed or missing one, with the same body.
	code, body := e.call(t, http.MethodGet, listPath(b.model, b.version, nil), tokB, nil)
	if code != http.StatusOK || len(decodeList(t, body).Baselines) != 1 {
		t.Fatalf("list B: %d %s", code, body)
	}
	var bodies []string
	for _, p := range []struct{ path, tok string }{
		{listPath(a.model, a.version, nil), tokB},
		{listPath(b.model, b.version, nil), tokA},
		{listPath(a.model, newUUID(t), nil), tokA},
		{listPath(newUUID(t), a.version, nil), tokA},
	} {
		code, body := e.call(t, http.MethodGet, p.path, p.tok, nil)
		if code != http.StatusNotFound {
			t.Fatalf("%s: %d %s, want 404", p.path, code, body)
		}
		bodies = append(bodies, body)
	}
	for _, x := range bodies {
		if x != bodies[0] {
			t.Fatalf("404 bodies differ: %v", bodies)
		}
	}

	// Repository level, as the service's own login: tenant B lists nothing
	// of tenant A's version even with the right hierarchy.
	if _, _, err := newPgxRepository(servicePool(t)).ListBaselines(context.Background(), b.tenant, a.model, a.version, 100, nil); err != ErrNotFound {
		t.Fatalf("RLS list under tenant B: err = %v, want ErrNotFound", err)
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
