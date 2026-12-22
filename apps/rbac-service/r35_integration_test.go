package main

// Task 35 (ADR-0025): workspace settings and API keys on the real database
// (migration 0035) as fddp_rbac, through the real OIDC middleware and RBAC
// policy, with the real audit recorder. Skips without a database.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/feature-drift-platform/packages/audit/audittest"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

func TestIntegration_R35_TenantAndApiKeys(t *testing.T) {
	e := newIT(t)
	ctx := context.Background()
	a := e.signIn(t, "k35a")
	b := e.signIn(t, "k35b")
	tokA, tokB := e.tok(t, a, "k35a"), e.tok(t, b, "k35b")

	// Settings: read and change name and retention; tier and status stay.
	r := doRequest(t, e.srv, http.MethodPatch, "/v1/tenant", tokA, map[string]any{"name": "K35 team", "retention_policy": map[string]any{"version": 1, "raw_archive_days": 90}})
	if r.code != http.StatusOK || !strings.Contains(r.body, `"name":"K35 team"`) || !strings.Contains(r.body, `"raw_archive_days":90`) {
		t.Fatalf("patch: %d %s", r.code, r.body)
	}
	var tier, status, rp string
	_ = e.owner.QueryRow(ctx, `SELECT tier, status, retention_policy::text FROM tenants WHERE id = $1::uuid`, a.TenantID).Scan(&tier, &status, &rp)
	if tier != "free" || status != "active" || !strings.Contains(rp, `"raw_archive_days": 90`) {
		t.Fatalf("stored: %s %s %s", tier, status, rp)
	}
	if rows := e.outboxType(t, a.TenantID, "tenant", a.TenantID); len(rows) != 1 || rows[0].Action != "tenant.updated" {
		t.Fatalf("tenant audit: %+v", rows)
	}
	if r := doRequest(t, e.srv, http.MethodGet, "/v1/tenant", tokB, nil); r.code != http.StatusOK || strings.Contains(r.body, "K35 team") {
		t.Fatalf("B sees A's settings: %d %s", r.code, r.body)
	}

	// Create: stored as the hash only; the hash finds it through the 0015/0021 lookup.
	r = doRequest(t, e.srv, http.MethodPost, "/v1/api-keys", tokA, map[string]any{"scopes": []string{"ingest"}})
	var k ApiKeyCreated
	_ = json.Unmarshal([]byte(r.body), &k)
	if r.code != http.StatusCreated || k.Key == "" {
		t.Fatalf("create: %d %s", r.code, r.body)
	}
	var stored string
	_ = e.owner.QueryRow(ctx, `SELECT hashed_key FROM api_keys WHERE id = $1::uuid`, k.ID).Scan(&stored)
	if stored != authmiddleware.HashKey(k.Key) {
		t.Fatal("api_keys does not hold the key's hash")
	}
	var found string
	if err := e.owner.QueryRow(ctx, `SELECT id::text FROM lookup_api_key_by_hash($1)`, stored).Scan(&found); err != nil || found != k.ID {
		t.Fatalf("lookup: %q %v", found, err)
	}

	// Rotate: new key, old key's revoked_at = now + the window (24 h).
	r = doRequest(t, e.srv, http.MethodPost, "/v1/api-keys/"+k.ID+"/rotate", tokA, nil)
	var nk ApiKeyCreated
	_ = json.Unmarshal([]byte(r.body), &nk)
	if r.code != http.StatusCreated || nk.RevokesPreviousAt == nil {
		t.Fatalf("rotate: %d %s", r.code, r.body)
	}
	if d := time.Until(*nk.RevokesPreviousAt); d < 23*time.Hour || d > 25*time.Hour {
		t.Fatalf("window ends in %v, want about 24h", d)
	}
	if r := doRequest(t, e.srv, http.MethodPost, "/v1/api-keys/"+k.ID+"/rotate", tokA, nil); r.code != http.StatusConflict {
		t.Fatalf("second rotation: %d", r.code)
	}
	// B can neither rotate nor revoke A's key (one 404)
	for _, c := range []struct{ m, p string }{{http.MethodPost, "/v1/api-keys/" + nk.ID + "/rotate"}, {http.MethodDelete, "/v1/api-keys/" + nk.ID}} {
		if r := doRequest(t, e.srv, c.m, c.p, tokB, nil); r.code != http.StatusNotFound {
			t.Fatalf("B %s: %d", c.m, r.code)
		}
	}
	// Revoke the old key in its window: revoked now; again: 204 and no event.
	if r := doRequest(t, e.srv, http.MethodDelete, "/v1/api-keys/"+k.ID, tokA, nil); r.code != http.StatusNoContent {
		t.Fatalf("revoke: %d", r.code)
	}
	var past bool
	_ = e.owner.QueryRow(ctx, `SELECT revoked_at <= now() FROM api_keys WHERE id = $1::uuid`, k.ID).Scan(&past)
	if !past {
		t.Fatal("the revoked key's revoked_at is not in the past")
	}
	if r := doRequest(t, e.srv, http.MethodDelete, "/v1/api-keys/"+k.ID, tokA, nil); r.code != http.StatusNoContent {
		t.Fatalf("revoke again: %d", r.code)
	}
	old := e.outboxType(t, a.TenantID, "api_key", k.ID)
	acts := []string{}
	for _, row := range old {
		acts = append(acts, row.Action)
		if strings.Contains(string(row.Payload), k.Key) || strings.Contains(string(row.Payload), stored) {
			t.Fatal("an audit payload holds the key or its hash")
		}
	}
	if strings.Join(acts, ",") != "api_key.created,api_key.rotated,api_key.revoked" {
		t.Fatalf("old key's events: %v", acts)
	}
	if rows := e.outboxType(t, a.TenantID, "api_key", nk.ID); len(rows) != 1 || !strings.Contains(string(rows[0].Payload), k.ID) {
		t.Fatalf("new key's event: %+v", rows)
	}

	// fddp_rbac cannot delete a key, change its scopes or a tenant's tier.
	for _, sql := range []string{`DELETE FROM api_keys WHERE id = '` + k.ID + `'`, `UPDATE api_keys SET scopes = '{}' WHERE id = '` + k.ID + `'`,
		`UPDATE tenants SET tier = 'enterprise' WHERE id = '` + a.TenantID + `'`} {
		if _, err := e.svc.Exec(ctx, sql); err == nil || !strings.Contains(err.Error(), "42501") {
			t.Fatalf("%s: %v", sql, err)
		}
	}
}

func (e *itEnv) outboxType(t *testing.T, tenant, resourceType, id string) []audittest.OutboxRow {
	t.Helper()
	rows, err := audittest.OutboxForResource(context.Background(), e.owner, tenant, resourceType, id)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}
