package main

// Task 45 (ADR-0037): the lists on the real database as fddp_rbac, through
// the real OIDC middleware and RBAC policy. Skips without a database.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

type listedKey struct {
	ID        string     `json:"id"`
	Scopes    []string   `json:"scopes"`
	Status    string     `json:"status"`
	CreatedAt time.Time  `json:"created_at"`
	RevokedAt *time.Time `json:"revoked_at"`
}

func (e *itEnv) get(t *testing.T, path, tok string, out any) string {
	t.Helper()
	r := doRequest(t, e.srv, http.MethodGet, path, tok, nil)
	if r.code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, r.code, r.body)
	}
	if err := json.Unmarshal([]byte(r.body), out); err != nil {
		t.Fatalf("GET %s: %q: %v", path, r.body, err)
	}
	return r.body
}

func (e *itEnv) newKey(t *testing.T, tok string, scopes ...string) ApiKeyCreated {
	t.Helper()
	r := doRequest(t, e.srv, http.MethodPost, "/v1/api-keys", tok, map[string]any{"scopes": scopes})
	var k ApiKeyCreated
	if err := json.Unmarshal([]byte(r.body), &k); err != nil || r.code != http.StatusCreated {
		t.Fatalf("create key: %d %s", r.code, r.body)
	}
	return k
}

func TestIntegration_R45_ApiKeysAreListedWithTheirState(t *testing.T) {
	e := newIT(t)
	a, b := e.signIn(t, "k45a"), e.signIn(t, "k45b")
	tokA, tokB := e.tok(t, a, "k45a"), e.tok(t, b, "k45b")
	active := e.newKey(t, tokA, "query:read", "ingest")
	revoked := e.newKey(t, tokA, "ingest")
	old := e.newKey(t, tokA, "ingest")
	e.newKey(t, tokB, "ingest")
	if r := doRequest(t, e.srv, http.MethodDelete, "/v1/api-keys/"+revoked.ID, tokA, nil); r.code != http.StatusNoContent {
		t.Fatalf("revoke: %d", r.code)
	}
	r := doRequest(t, e.srv, http.MethodPost, "/v1/api-keys/"+old.ID+"/rotate", tokA, nil)
	var fresh ApiKeyCreated
	_ = json.Unmarshal([]byte(r.body), &fresh)
	if r.code != http.StatusCreated {
		t.Fatalf("rotate: %d", r.code)
	}

	var got struct {
		Keys       []listedKey `json:"api_keys"`
		NextCursor string      `json:"next_cursor"`
	}
	body := e.get(t, "/v1/api-keys", tokA, &got)
	want := []struct{ id, status string }{{fresh.ID, "active"}, {old.ID, "rotating"}, {revoked.ID, "revoked"}, {active.ID, "active"}}
	if len(got.Keys) != len(want) || got.NextCursor != "" {
		t.Fatalf("listed %s, want 4 keys of A only", body)
	}
	for i, w := range want {
		k := got.Keys[i]
		if k.ID != w.id || k.Status != w.status || k.CreatedAt.IsZero() || (k.RevokedAt == nil) != (w.status == "active") {
			t.Errorf("key %d: %+v, want %s %s", i, k, w.id, w.status)
		}
	}
	if s := strings.Join(got.Keys[3].Scopes, " "); s != "ingest query:read" {
		t.Errorf("scopes: %q", s)
	}
	if d := time.Until(*got.Keys[1].RevokedAt); d < 23*time.Hour || d > 25*time.Hour {
		t.Errorf("the replaced key stops in %v, want about 24h", d)
	}
	for _, k := range []ApiKeyCreated{active, revoked, old, fresh} {
		if strings.Contains(body, k.Key) || strings.Contains(body, authmiddleware.HashKey(k.Key)) {
			t.Fatal("the list holds a key or its hash")
		}
	}

	// Pages of two hold every key once, in the same order.
	var seen []string
	q := "?limit=2"
	for range 4 {
		var page struct {
			Keys       []listedKey `json:"api_keys"`
			NextCursor string      `json:"next_cursor"`
		}
		e.get(t, "/v1/api-keys"+q, tokA, &page)
		if len(page.Keys) > 2 {
			t.Fatalf("page of %d", len(page.Keys))
		}
		for _, k := range page.Keys {
			seen = append(seen, k.ID)
		}
		if page.NextCursor == "" {
			break
		}
		q = "?limit=2&cursor=" + url.QueryEscape(page.NextCursor)
	}
	if strings.Join(seen, ",") != strings.Join([]string{fresh.ID, old.ID, revoked.ID, active.ID}, ",") {
		t.Fatalf("pages: %v", seen)
	}
}

func TestIntegration_R45_UsersAreListed(t *testing.T) {
	e := newIT(t)
	a, b := e.signIn(t, "u45a"), e.signIn(t, "u45b")
	tokA, tokB := e.tok(t, a, "u45a"), e.tok(t, b, "u45b")
	for _, in := range []struct{ name, role string }{{"u45v", "viewer"}, {"u45m", "ml_engineer"}} {
		if r := doRequest(t, e.srv, http.MethodPost, "/v1/users/invite", tokA, map[string]any{"email": e.email(in.name), "role": in.role}); r.code != http.StatusCreated {
			t.Fatalf("invite: %d %s", r.code, r.body)
		}
	}
	e.signIn(t, "u45v") // joins

	type userPage struct {
		Users      []User `json:"users"`
		NextCursor string `json:"next_cursor"`
	}
	var got userPage
	body := e.get(t, "/v1/users", tokA, &got)
	want := []struct{ name, role, status string }{{"u45m", "ml_engineer", "invited"}, {"u45v", "viewer", "active"}, {"u45a", "owner", "active"}}
	if len(got.Users) != len(want) || got.NextCursor != "" {
		t.Fatalf("listed %s", body)
	}
	for i, w := range want {
		if u := got.Users[i]; u.Email != e.email(w.name) || u.Role != w.role || u.Status != w.status || u.TenantID != a.TenantID || u.ID == "" {
			t.Errorf("user %d: %+v, want %+v", i, u, w)
		}
	}
	if strings.Contains(body, e.sub("u45a")) {
		t.Fatal("the list holds a sign-in subject")
	}
	var other userPage
	if body := e.get(t, "/v1/users", tokB, &other); len(other.Users) != 1 || other.Users[0].Email != e.email("u45b") {
		t.Fatalf("B sees %s", body)
	}
	var first, second userPage
	e.get(t, "/v1/users?limit=2", tokA, &first)
	e.get(t, "/v1/users?limit=2&cursor="+url.QueryEscape(first.NextCursor), tokA, &second)
	if len(first.Users) != 2 || first.NextCursor == "" || len(second.Users) != 1 || second.NextCursor != "" || second.Users[0].Email != e.email("u45a") {
		t.Fatalf("pages: %+v then %+v", first, second)
	}
}

// Reading a list changes nothing: no audit event.
func TestIntegration_R45_ListsAreNotAudited(t *testing.T) {
	e := newIT(t)
	a := e.signIn(t, "n45a")
	tok := e.tok(t, a, "n45a")
	count := func() (n int) {
		if err := e.owner.QueryRow(context.Background(), `SELECT count(*) FROM audit_outbox WHERE tenant_id = $1::uuid`, a.TenantID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := count()
	var any struct{}
	e.get(t, "/v1/users", tok, &any)
	e.get(t, "/v1/api-keys", tok, &any)
	if after := count(); after != before {
		t.Fatalf("audit rows %d -> %d", before, after)
	}
}
