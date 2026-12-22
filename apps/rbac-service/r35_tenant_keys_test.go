package main

// Task 35 (ADR-0025): workspace settings and API keys through the real
// router and RBAC policy, with an in-memory repository.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

func TestR35_TenantSettingsOwnerOnly(t *testing.T) {
	e := newAPI(t)
	r := e.do(t, http.MethodGet, "/v1/tenant", owner(tenantA), nil)
	var ten Tenant
	_ = json.Unmarshal([]byte(r.body), &ten)
	if r.code != http.StatusOK || ten.ID != tenantA || string(ten.RetentionPolicy) != "{}" {
		t.Fatalf("get: %d %s", r.code, r.body)
	}
	for _, role := range []string{"admin", "ml_engineer", "viewer", "billing_admin"} {
		if r := e.do(t, http.MethodGet, "/v1/tenant", asRole(tenantA, role), nil); r.code != http.StatusForbidden {
			t.Errorf("%s get: %d", role, r.code)
		}
		if r := e.do(t, http.MethodPatch, "/v1/tenant", asRole(tenantA, role), map[string]any{"name": "x"}); r.code != http.StatusForbidden {
			t.Errorf("%s patch: %d", role, r.code)
		}
	}
	if r := e.do(t, http.MethodGet, "/v1/tenant", tenantA+":apikey", nil); r.code != http.StatusForbidden {
		t.Errorf("api key: %d", r.code)
	}
}

func TestR35_TenantUpdate(t *testing.T) {
	e := newAPI(t)
	r := e.do(t, http.MethodPatch, "/v1/tenant", owner(tenantA), map[string]any{"name": "  Fraud team  ", "retention_policy": map[string]any{"raw_archive_days": 30, "version": 1}})
	var ten Tenant
	_ = json.Unmarshal([]byte(r.body), &ten)
	if r.code != http.StatusOK || ten.Name != "Fraud team" || string(ten.RetentionPolicy) != `{"version":1,"raw_archive_days":30}` {
		t.Fatalf("patch: %d %s", r.code, r.body)
	}
	if len(e.repo.events) != 1 || e.repo.events[0] != "tenant.updated" {
		t.Fatalf("events: %v", e.repo.events)
	}
	// the same values again: 200, no new event; back to {}: one event
	if r := e.do(t, http.MethodPatch, "/v1/tenant", owner(tenantA), map[string]any{"name": "Fraud team"}); r.code != http.StatusOK || len(e.repo.events) != 1 {
		t.Fatalf("no-op: %d %v", r.code, e.repo.events)
	}
	if r := e.do(t, http.MethodPatch, "/v1/tenant", owner(tenantA), map[string]any{"retention_policy": map[string]any{}}); r.code != http.StatusOK || !strings.Contains(r.body, `"retention_policy":{}`) {
		t.Fatalf("keep forever: %d %s", r.code, r.body)
	}
	for name, body := range map[string]any{
		"empty":            map[string]any{},
		"blank name":       map[string]any{"name": "   "},
		"long name":        map[string]any{"name": strings.Repeat("a", 201)},
		"two lines":        map[string]any{"name": "a\nb"},
		"tier":             map[string]any{"tier": "enterprise"},
		"status":           map[string]any{"status": "suspended"},
		"retention v2":     map[string]any{"retention_policy": map[string]any{"version": 2, "raw_archive_days": 30}},
		"retention 0 days": map[string]any{"retention_policy": map[string]any{"version": 1, "raw_archive_days": 0}},
		"retention big":    map[string]any{"retention_policy": map[string]any{"version": 1, "raw_archive_days": 36501}},
		"retention float":  `{"retention_policy":{"version":1,"raw_archive_days":30.5}}`,
		"retention extra":  map[string]any{"retention_policy": map[string]any{"version": 1, "raw_archive_days": 30, "x": 1}},
		"retention array":  `{"retention_policy":[]}`,
		"retention string": `{"retention_policy":"30d"}`,
	} {
		if r := e.do(t, http.MethodPatch, "/v1/tenant", owner(tenantA), body); r.code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, r.code, r.body)
		}
	}
}

func TestR35_CreateApiKey(t *testing.T) {
	e := newAPI(t)
	r := e.do(t, http.MethodPost, "/v1/api-keys", asRole(tenantA, "admin"), map[string]any{"scopes": []string{"query:read", "ingest"}})
	var k ApiKeyCreated
	_ = json.Unmarshal([]byte(r.body), &k)
	if r.code != http.StatusCreated || !isValidUUID(k.ID) || len(k.Key) < 40 || strings.Join(k.Scopes, ",") != "ingest,query:read" || k.RevokesPreviousAt != nil {
		t.Fatalf("create: %d %s", r.code, r.body)
	}
	stored := e.repo.keys[k.ID]
	if stored.hash != authmiddleware.HashKey(k.Key) || stored.hash == k.Key {
		t.Fatal("the key must be stored as its hash only")
	}
	if strings.Contains(e.logs.String(), k.Key) {
		t.Fatal("the key was logged")
	}
	for name, body := range map[string]any{
		"none":       map[string]any{},
		"empty":      map[string]any{"scopes": []string{}},
		"unknown":    map[string]any{"scopes": []string{"admin"}},
		"duplicate":  map[string]any{"scopes": []string{"ingest", "ingest"}},
		"extra":      map[string]any{"scopes": []string{"ingest"}, "tenant_id": tenantB},
		"not a list": `{"scopes":"ingest"}`,
	} {
		if r := e.do(t, http.MethodPost, "/v1/api-keys", owner(tenantA), body); r.code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, r.code, r.body)
		}
	}
	// who may: owner and admin; ML engineer only reads; viewer and billing admin nothing; never an API key
	for role, want := range map[string]int{"owner": 201, "admin": 201, "ml_engineer": 403, "viewer": 403, "billing_admin": 403, "apikey": 403} {
		if r := e.do(t, http.MethodPost, "/v1/api-keys", tenantA+":"+role, map[string]any{"scopes": []string{"ingest"}}); r.code != want {
			t.Errorf("%s create: %d, want %d", role, r.code, want)
		}
	}
}

func TestR35_RotateAndRevoke(t *testing.T) {
	e := newAPI(t)
	clock := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	e.repo.fakeTenants.now = func() time.Time { return clock }
	r := e.do(t, http.MethodPost, "/v1/api-keys", owner(tenantA), map[string]any{"scopes": []string{"ingest"}})
	var old ApiKeyCreated
	_ = json.Unmarshal([]byte(r.body), &old)

	// rotate: a new key with the same scopes; the old one stops after the window (24 h default)
	r = e.do(t, http.MethodPost, "/v1/api-keys/"+old.ID+"/rotate", asRole(tenantA, "admin"), nil)
	var nk ApiKeyCreated
	_ = json.Unmarshal([]byte(r.body), &nk)
	if r.code != http.StatusCreated || nk.ID == old.ID || nk.Key == old.Key || strings.Join(nk.Scopes, ",") != "ingest" ||
		nk.RevokesPreviousAt == nil || !nk.RevokesPreviousAt.Equal(clock.Add(24*time.Hour)) {
		t.Fatalf("rotate: %d %s", r.code, r.body)
	}
	// rotating the old key again: 409; another tenant's key or a missing one: 404
	if r := e.do(t, http.MethodPost, "/v1/api-keys/"+old.ID+"/rotate", owner(tenantA), nil); r.code != http.StatusConflict {
		t.Fatalf("second rotation: %d", r.code)
	}
	if r := e.do(t, http.MethodPost, "/v1/api-keys/"+nk.ID+"/rotate", owner(tenantB), nil); r.code != http.StatusNotFound {
		t.Fatalf("other tenant rotate: %d", r.code)
	}
	if r := e.do(t, http.MethodDelete, "/v1/api-keys/"+nk.ID, owner(tenantB), nil); r.code != http.StatusNotFound || r.body != "{\"error\":\"API key not found\"}\n" {
		t.Fatalf("other tenant revoke: %d %q", r.code, r.body)
	}
	if r := e.do(t, http.MethodPost, "/v1/api-keys/not-a-uuid/rotate", owner(tenantA), nil); r.code != http.StatusBadRequest {
		t.Fatalf("bad id: %d", r.code)
	}
	// revoking the old key inside its window stops it now; revoking again: 204, no event
	if r := e.do(t, http.MethodDelete, "/v1/api-keys/"+old.ID, owner(tenantA), nil); r.code != http.StatusNoContent {
		t.Fatalf("revoke: %d", r.code)
	}
	if k := e.repo.keys[old.ID]; !k.revokedAt.Equal(clock) {
		t.Fatalf("revoked at %v, want now", k.revokedAt)
	}
	n := len(e.repo.events)
	if r := e.do(t, http.MethodDelete, "/v1/api-keys/"+old.ID, owner(tenantA), nil); r.code != http.StatusNoContent || len(e.repo.events) != n {
		t.Fatalf("revoke again: %d %v", r.code, e.repo.events)
	}
	// ML engineer may not rotate or revoke
	for _, c := range []struct{ m, p string }{{http.MethodPost, "/v1/api-keys/" + nk.ID + "/rotate"}, {http.MethodDelete, "/v1/api-keys/" + nk.ID}} {
		if r := e.do(t, c.m, c.p, asRole(tenantA, "ml_engineer"), nil); r.code != http.StatusForbidden {
			t.Errorf("ml_engineer %s: %d", c.m, r.code)
		}
	}
}

func TestR35_RotationWindowSetting(t *testing.T) {
	for v, ok := range map[string]bool{"": true, "24h": true, "1m": true, "168h": true, "30s": false, "169h": false, "soon": false, "-1h": false} {
		t.Setenv("API_KEY_ROTATION_WINDOW", v)
		d, err := rotationWindowFromEnv()
		if (err == nil) != ok {
			t.Errorf("%q: %v %v", v, d, err)
		}
		if v == "" && d != 24*time.Hour {
			t.Errorf("default %v", d)
		}
	}
}
