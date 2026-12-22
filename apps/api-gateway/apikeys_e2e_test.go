package main

// API-key and workspace-settings end-to-end suite (Task 35, ADR-0025): real
// Envoy, this auth service (API keys cached in Redis), the RBAC service and
// the ingestion service on the real database; people are tokens minted by
// the harness's OIDC stub. A key is created through the gateway and used to
// send predictions; rotated (both keys work until the window ends, then only
// the new one); revoked (refused within the cache lifetime). It runs only
// when the harness has started everything (APIKEYS_E2E_URL set). Environment:
//
//	APIKEYS_E2E_URL        Envoy's listener
//	APIKEYS_E2E_MINT_URL   the OIDC stub's /mint; APIKEYS_E2E_AUD the audience
//	APIKEYS_E2E_WINDOW     the RBAC service's API_KEY_ROTATION_WINDOW
//	APIKEYS_E2E_CACHE_TTL  the auth service's API_KEY_CACHE_TTL
//	APIKEYS_E2E_SECRETS_OUT  file the suite lists every key in (no log may hold one)
//	TEST_POSTGRES_OWNER_DSN  fixtures and audit checks (as the table owner)

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type keysE2E struct {
	url, mint, aud, secrets string
	window, ttl             time.Duration
	db                      *pgxpool.Pool
	client                  *http.Client
}

func setupKeysE2E(t *testing.T) *keysE2E {
	t.Helper()
	u := os.Getenv("APIKEYS_E2E_URL")
	if u == "" {
		t.Skip("APIKEYS_E2E_URL not set: the API-key end-to-end suite runs in the harness only")
	}
	e := &keysE2E{url: strings.TrimRight(u, "/"), mint: os.Getenv("APIKEYS_E2E_MINT_URL"), aud: os.Getenv("APIKEYS_E2E_AUD"),
		secrets: os.Getenv("APIKEYS_E2E_SECRETS_OUT"), client: &http.Client{Timeout: 20 * time.Second}}
	var err error
	if e.window, err = time.ParseDuration(os.Getenv("APIKEYS_E2E_WINDOW")); err != nil {
		t.Fatalf("APIKEYS_E2E_WINDOW: %v", err)
	}
	if e.ttl, err = time.ParseDuration(os.Getenv("APIKEYS_E2E_CACHE_TTL")); err != nil {
		t.Fatalf("APIKEYS_E2E_CACHE_TTL: %v", err)
	}
	if e.db, err = pgxpool.New(context.Background(), os.Getenv("TEST_POSTGRES_OWNER_DSN")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.db.Close)
	return e
}

func (e *keysE2E) tenant(t *testing.T, name string) string {
	t.Helper()
	var id string
	if err := e.db.QueryRow(context.Background(), `INSERT INTO tenants (name, tier, region, status) VALUES ($1, 'free', 'eu', 'active') RETURNING id::text`, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (e *keysE2E) bearer(t *testing.T, tenant, role string) map[string]string {
	t.Helper()
	claims, _ := json.Marshal(map[string]any{"sub": "t35-" + role, "tenant_id": tenant, "role": role, "scope": "", "aud": []string{e.aud}})
	resp, err := e.client.Post(e.mint, "application/json", bytes.NewReader(claims))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("mint: %d", resp.StatusCode)
	}
	return map[string]string{"Authorization": "Bearer " + string(b)}
}

type keysResp struct {
	status   int
	upstream bool
	body     string
}

func (e *keysE2E) send(t *testing.T, method, path string, h map[string]string, body any) keysResp {
	t.Helper()
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.url+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range h {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	return keysResp{status: resp.StatusCode, upstream: resp.Header.Get(upstreamHeader) != "", body: string(b)}
}

func (e *keysE2E) secret(v string) {
	if e.secrets == "" || len(v) < 16 {
		return
	}
	if f, err := os.OpenFile(e.secrets, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		fmt.Fprintln(f, v)
		f.Close()
	}
}

// accepted reports whether key passes the gateway on POST /v1/predictions
// (the ingestion service answers; its own status does not matter here).
func (e *keysE2E) accepted(t *testing.T, key string) bool {
	t.Helper()
	r := e.send(t, http.MethodPost, "/v1/predictions", map[string]string{"X-Api-Key": key}, map[string]any{})
	if r.status == 401 && !r.upstream {
		return false
	}
	if !r.upstream {
		t.Fatalf("an ingest key got %d from the gateway itself", r.status)
	}
	return true
}

func waitUntil(d time.Duration, f func() bool) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(time.Second) {
		if f() {
			return true
		}
	}
	return f()
}

type createdKey struct {
	ID                string     `json:"id"`
	Key               string     `json:"key"`
	Scopes            []string   `json:"scopes"`
	RevokesPreviousAt *time.Time `json:"revokes_previous_at"`
}

// T35: workspace settings and the whole API-key life cycle on the real stack.
func TestAPIKeysE2E_SettingsCreateRotateRevoke(t *testing.T) {
	e := setupKeysE2E(t)
	a, b := e.tenant(t, "t35-a"), e.tenant(t, "t35-b")
	owner, admin, ml := e.bearer(t, a, "owner"), e.bearer(t, a, "admin"), e.bearer(t, a, "ml_engineer")
	ownerB := e.bearer(t, b, "owner")

	// Settings: owner only.
	if r := e.send(t, http.MethodGet, "/v1/tenant", owner, nil); r.status != 200 || !r.upstream || !strings.Contains(r.body, `"name":"t35-a"`) {
		t.Fatalf("owner reads settings: %d %s", r.status, r.body)
	}
	if r := e.send(t, http.MethodGet, "/v1/tenant", admin, nil); r.status != 403 || r.upstream {
		t.Fatalf("admin reads settings: %d upstream %v", r.status, r.upstream)
	}
	r := e.send(t, http.MethodPatch, "/v1/tenant", owner, map[string]any{"name": "T35 team", "retention_policy": map[string]any{"version": 1, "raw_archive_days": 30}})
	if r.status != 200 || !strings.Contains(r.body, `"raw_archive_days":30`) {
		t.Fatalf("owner changes settings: %d %s", r.status, r.body)
	}
	if r := e.send(t, http.MethodGet, "/v1/tenant", ownerB, nil); r.status != 200 || strings.Contains(r.body, "T35 team") {
		t.Fatalf("B sees A's settings: %s", r.body)
	}

	// Create (admin); an ML engineer may not; a key may not manage keys.
	r = e.send(t, http.MethodPost, "/v1/api-keys", admin, map[string]any{"scopes": []string{"ingest"}})
	var k1 createdKey
	_ = json.Unmarshal([]byte(r.body), &k1)
	e.secret(k1.Key)
	if r.status != 201 || k1.Key == "" {
		t.Fatalf("admin creates a key: %d %s", r.status, r.body)
	}
	if r := e.send(t, http.MethodPost, "/v1/api-keys", ml, map[string]any{"scopes": []string{"ingest"}}); r.status != 403 || r.upstream {
		t.Fatalf("ml_engineer creates a key: %d", r.status)
	}
	if r := e.send(t, http.MethodPost, "/v1/api-keys", map[string]string{"X-Api-Key": k1.Key}, map[string]any{"scopes": []string{"ingest"}}); r.status != 401 || r.upstream {
		t.Fatalf("a key creates a key: %d", r.status)
	}
	if !e.accepted(t, k1.Key) {
		t.Fatal("the new key is refused")
	}

	// Rotate (owner): both keys work until the window ends, then only the new one.
	r = e.send(t, http.MethodPost, "/v1/api-keys/"+k1.ID+"/rotate", owner, nil)
	var k2 createdKey
	_ = json.Unmarshal([]byte(r.body), &k2)
	e.secret(k2.Key)
	if r.status != 201 || k2.RevokesPreviousAt == nil || strings.Join(k2.Scopes, ",") != "ingest" {
		t.Fatalf("rotate: %d %s", r.status, r.body)
	}
	if d := time.Until(*k2.RevokesPreviousAt); d < e.window-30*time.Second || d > e.window+30*time.Second {
		t.Fatalf("the window ends in %v, want about %v", d, e.window)
	}
	if !e.accepted(t, k1.Key) || !e.accepted(t, k2.Key) {
		t.Fatal("during the window both keys must work")
	}
	if r := e.send(t, http.MethodPost, "/v1/api-keys/"+k2.ID+"/rotate", ownerB, nil); r.status != 404 {
		t.Fatalf("B rotates A's key: %d", r.status)
	}
	if r := e.send(t, http.MethodDelete, "/v1/api-keys/"+k2.ID, ownerB, nil); r.status != 404 {
		t.Fatalf("B revokes A's key: %d", r.status)
	}
	time.Sleep(time.Until(*k2.RevokesPreviousAt))
	if !waitUntil(e.ttl+5*time.Second, func() bool { return !e.accepted(t, k1.Key) }) {
		t.Fatalf("the old key still works %v after its window", e.ttl+5*time.Second)
	}
	if !e.accepted(t, k2.Key) {
		t.Fatal("the new key stopped with the old one")
	}

	// Revoke (owner): refused within the cache lifetime.
	if r := e.send(t, http.MethodDelete, "/v1/api-keys/"+k2.ID, owner, nil); r.status != 204 {
		t.Fatalf("revoke: %d %s", r.status, r.body)
	}
	if !waitUntil(e.ttl+5*time.Second, func() bool { return !e.accepted(t, k2.Key) }) {
		t.Fatalf("the revoked key still works %v later", e.ttl+5*time.Second)
	}

	// The audit trail: four key events (k1 created, k2 created by rotation,
	// k1 rotated, k2 revoked; k1's window simply ended) and one settings
	// event; never a key.
	var n int
	var leaked bool
	if err := e.db.QueryRow(context.Background(), `SELECT count(*), coalesce(bool_or(position($2 in convert_from(payload, 'UTF8')) > 0
		  OR position($3 in convert_from(payload, 'UTF8')) > 0), false)
		  FROM audit_outbox WHERE tenant_id = $1::uuid AND resource_type IN ('api_key', 'tenant')`, a, k1.Key, k2.Key).Scan(&n, &leaked); err != nil {
		t.Fatal(err)
	}
	if n != 5 || leaked {
		t.Fatalf("audit: %d events (want 5), key in payload %v", n, leaked)
	}
}
