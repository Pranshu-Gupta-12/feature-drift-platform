package main

// Task 44: GET /v1/notification-channels, the channels in use of the
// caller's tenant, newest first, for the dashboard's Alerts page. The same
// environment as the other API tests (real OIDC middleware, RBAC policy and
// PostgreSQL scratch database).

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

type listedChannels struct {
	Channels []struct {
		ID       string            `json:"id"`
		Type     string            `json:"type"`
		Verified bool              `json:"verified"`
		Disabled bool              `json:"disabled"`
		Config   map[string]string `json:"config"`
	} `json:"channels"`
	NextCursor string `json:"next_cursor"`
}

func (e *apiEnv) list(t *testing.T, role, query string) listedChannels {
	t.Helper()
	r := e.do(t, http.MethodGet, channelsPath+query, e.token(t, role), nil)
	if r.code != http.StatusOK {
		t.Fatalf("list: %d %s", r.code, r.body)
	}
	var out listedChannels
	if err := json.Unmarshal([]byte(r.body), &out); err != nil {
		t.Fatalf("list body %q: %v", r.body, err)
	}
	return out
}

func TestR44_ListIsRedactedAndNewestFirst(t *testing.T) {
	e := newAPI(t)
	_, first := e.create(t, emailBody("first.person@example.com"))
	_, second := e.create(t, emailBody("second.person@example.com"))
	r := e.do(t, http.MethodGet, channelsPath, e.token(t, "admin"), nil)
	if r.code != http.StatusOK || strings.Contains(r.body, "first.person") || strings.Contains(r.body, "second.person") {
		t.Fatalf("list: %d %s", r.code, r.body)
	}
	got := e.list(t, "owner", "")
	if len(got.Channels) != 2 || got.Channels[0].ID != second["id"] || got.Channels[1].ID != first["id"] || got.NextCursor != "" {
		t.Fatalf("listed %+v, want the second then the first", got)
	}
	if c := got.Channels[1]; c.Type != "email" || c.Verified || c.Disabled || len(c.Config) != 1 || c.Config["recipient_masked"] != "f***@example.com" {
		t.Fatalf("listed channel: %+v", c)
	}
}

func TestR44_RemovedAndForeignChannelsAreNotListed(t *testing.T) {
	e := newAPI(t)
	newFixture(t, e.owner).channel(e.keys, typeEmail, "foreign@example.com", true, false)
	kept, _ := e.f.channel(e.keys, typeEmail, "kept@example.com", true, false)
	_, removed := e.create(t, emailBody("removed@example.com"))
	if r := e.do(t, http.MethodDelete, channelPath(removed["id"].(string)), e.token(t, "owner"), nil); r.code != http.StatusNoContent {
		t.Fatalf("remove: %d", r.code)
	}
	got := e.list(t, "owner", "")
	if len(got.Channels) != 1 || got.Channels[0].ID != kept || !got.Channels[0].Verified {
		t.Fatalf("listed %+v, want only the kept channel", got)
	}
}

func TestR44_EmptyListIsAnEmptyArray(t *testing.T) {
	e := newAPI(t)
	r := e.do(t, http.MethodGet, channelsPath, e.token(t, "owner"), nil)
	if r.code != http.StatusOK || strings.TrimSpace(r.body) != `{"channels":[]}` {
		t.Fatalf("empty list: %d %s", r.code, r.body)
	}
}

func TestR44_PagesHoldEveryChannelOnce(t *testing.T) {
	e := newAPI(t)
	var created []string
	for range 5 {
		_, m := e.create(t, emailBody("page@example.com"))
		created = append(created, m["id"].(string))
	}
	var seen []string
	q := "?limit=2"
	for page := 0; page < 4; page++ {
		got := e.list(t, "owner", q)
		if len(got.Channels) > 2 {
			t.Fatalf("page of %d", len(got.Channels))
		}
		for _, c := range got.Channels {
			seen = append(seen, c.ID)
		}
		if got.NextCursor == "" {
			break
		}
		q = "?limit=2&cursor=" + url.QueryEscape(got.NextCursor)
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

// The unit part: refused before any SQL, so these handlers have no database.
func TestR44_ListRefusals(t *testing.T) {
	iss := newOIDCIssuer(t)
	h := &handlers{repo: &repository{pool: nil}, rbac: rbacpolicy.MustLoad(), log: newTestLogger(&logBuffer{}), now: time.Now}
	srv := newServer(h, newAuthenticator(t, iss))
	tenant := uuid4()
	for _, role := range []string{"ml_engineer", "viewer", "billing_admin"} {
		if r := doRequest(t, srv, http.MethodGet, channelsPath, iss.token(t, tenant, role), nil); r.code != http.StatusForbidden {
			t.Fatalf("%s: %d", role, r.code)
		}
	}
	owner := iss.token(t, tenant, "owner")
	for _, c := range []struct{ query, field string }{
		{"limit=0", "limit"}, {"limit=101", "limit"}, {"limit=abc", "limit"}, {"limit=5&limit=6", "limit"},
		{"cursor=%25%25", "cursor"}, {"cursor=bm90LWEtY3Vyc29y", "cursor"}, {"cursor=" + strings.Repeat("A", 129), "cursor"}, {"cursor=a&cursor=b", "cursor"},
	} {
		r := doRequest(t, srv, http.MethodGet, channelsPath+"?"+c.query, owner, nil)
		if r.code != http.StatusBadRequest || !strings.Contains(r.body, `"field":"`+c.field+`"`) {
			t.Fatalf("%s: %d %s", c.query, r.code, r.body)
		}
	}
}
