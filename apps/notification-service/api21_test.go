package main

// Task 21 channel API tests (SP-01–SP-11, SP-05 regression guard, SP-07
// static statement check). Real OIDC middleware, real RBAC, a real
// disposable PostgreSQL scratch database, and the httptest TLS receiver on
// 127.0.0.1 as the Slack CONTRACT receiver (not Slack). No test contacts
// Slack or PagerDuty.

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"

	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

func slackBody(u string) map[string]any {
	return map[string]any{"type": "slack", "config": map[string]any{"webhook_url": u}}
}

func pagerDutyBody(k string) map[string]any {
	return map[string]any{"type": "pagerduty", "config": map[string]any{"routing_key": k}}
}

// providerChannel inserts a slack or pagerduty channel as the owner with a
// sealed credential (cred) — the state the API produces.
func (f *fixture) providerChannel(keys *delivery.Keyring, typ, cred string, verified, disabled bool) string {
	f.t.Helper()
	id := uuid4()
	cfg := []byte(`{}`)
	if typ == typeSlack {
		cfg, _ = json.Marshal(map[string]string{"url_host": delivery.SlackURLHost(cred)})
	}
	ct, kid, err := keys.Seal(f.tenant, id, []byte(cred))
	if err != nil {
		f.t.Fatal(err)
	}
	var disabledAt *time.Time
	if disabled {
		n := time.Now()
		disabledAt = &n
	}
	mustExec(f.t, f.owner, `INSERT INTO notification_channels (id, tenant_id, type, config, verified, verified_at, disabled_at, secret_ciphertext, secret_key_id)
		VALUES ($1::uuid, $2::uuid, $3, $4::jsonb, $5, CASE WHEN $5 THEN now() END, $6, $7, $8)`, id, f.tenant, typ, cfg, verified, disabledAt, ct, kid)
	return id
}

func (e *apiEnv) isVerified(t *testing.T, id string) bool {
	t.Helper()
	var v bool
	if err := e.owner.QueryRow(context.Background(), `SELECT verified FROM notification_channels WHERE id = $1::uuid`, id).Scan(&v); err != nil {
		t.Fatal(errorClass(err))
	}
	return v
}

func containsCredential(s string) bool {
	for _, c := range []string{synthSlackPath, "synthetictokenvalue0002", "TSYNTH0002", synthRoutingKey, synthRoutingKey2} {
		if strings.Contains(s, c) {
			return true
		}
	}
	return false
}

// SP-01: Slack create → 201; no part of the path; config {url_host};
// verified false; no-store; no outbound connection.
func TestSP01_CreateSlackChannel(t *testing.T) {
	e := newAPI(t)
	for _, u := range []string{synthSlackURL, loopbackSlackURL(e.rcv)} {
		r, m := e.create(t, slackBody(u))
		if r.header.Get("Cache-Control") != "no-store" || m["type"] != "slack" || m["verified"] != false || m["disabled"] != false {
			t.Fatalf("response: %s", r.body)
		}
		cfg, _ := m["config"].(map[string]any)
		if len(cfg) != 1 || cfg["url_host"] != delivery.SlackURLHost(u) {
			t.Fatalf("config = %v", cfg)
		}
		if strings.Contains(r.body, "/services") || containsCredential(r.body) || strings.Contains(r.body, "signing_secret") || strings.Contains(r.body, "verification_basis") {
			t.Fatalf("response leaks the URL: %s", r.body)
		}
		var stored string
		_ = e.owner.QueryRow(context.Background(), `SELECT config::text FROM notification_channels WHERE id = $1::uuid`, m["id"]).Scan(&stored)
		if containsCredential(stored) {
			t.Fatal("the URL is stored in config")
		}
	}
	if n := len(e.rcv.requests()); n != 0 {
		t.Fatalf("create made %d outbound requests", n)
	}
}

// SP-02 (API): every invalid case the test override does not relax → 400
// on config.webhook_url; 0 channel rows; 0 audit rows.
func TestSP02_InvalidSlackURLs(t *testing.T) {
	e := newAPI(t)
	before, auditBefore := e.channelsOfTenant(t), len(e.auditRows(t, ""))
	for name, u := range map[string]string{
		"wrong host":  "https://hooks.example.com" + synthSlackPath,
		"http":        "http://hooks.slack.com" + synthSlackPath,
		"userinfo":    "https://u:p@hooks.slack.com" + synthSlackPath,
		"query":       synthSlackURL + "?a=1",
		"fragment":    synthSlackURL + "#x",
		"path":        "https://hooks.slack.com/api/chat.postMessage",
		"length":      "https://hooks.slack.com/services/T/B/" + strings.Repeat("a", 2100),
		"private ip":  "https://10.0.0.7" + synthSlackPath,
		"public ip":   "https://203.0.114.10" + synthSlackPath,
		"port 8443":   "https://hooks.slack.com:8443" + synthSlackPath,
		"not string":  "",
		"empty value": "",
	} {
		body := slackBody(u)
		if name == "not string" {
			body = map[string]any{"type": "slack", "config": map[string]any{"webhook_url": 7}}
		}
		r := e.do(t, http.MethodPost, channelsPath, e.token(t, "owner"), body)
		if r.code != http.StatusBadRequest || !strings.Contains(r.body, "config.webhook_url") {
			t.Errorf("%s: %d %s", name, r.code, r.body)
		}
		if containsCredential(r.body) {
			t.Errorf("%s: the error echoes the URL", name)
		}
	}
	for name, body := range map[string]any{
		"task20 key": map[string]any{"type": "slack", "config": map[string]any{"url": synthSlackURL}},
		"extra key":  map[string]any{"type": "slack", "config": map[string]any{"webhook_url": synthSlackURL, "channel": "#x"}},
	} {
		if r := e.do(t, http.MethodPost, channelsPath, e.token(t, "owner"), body); r.code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, r.code)
		}
	}
	if e.channelsOfTenant(t) != before || len(e.auditRows(t, "")) != auditBefore {
		t.Fatal("an invalid Slack channel stored rows")
	}
}

// SP-03: PagerDuty create → 201; config {integration: events_v2}; the key
// in no response; verified false; no outbound connection.
func TestSP03_CreatePagerDutyChannel(t *testing.T) {
	e := newAPI(t)
	lb, other, refused := delivery.ProviderDialCounts()
	r, m := e.create(t, pagerDutyBody(synthRoutingKey))
	cfg, _ := m["config"].(map[string]any)
	if len(cfg) != 1 || cfg["integration"] != "events_v2" || m["verified"] != false || m["type"] != "pagerduty" {
		t.Fatalf("response: %s", r.body)
	}
	if containsCredential(r.body) || r.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("response leaks the key: %s", r.body)
	}
	if l2, o2, r2 := delivery.ProviderDialCounts(); l2 != lb || o2 != other || r2 != refused || len(e.rcv.requests()) != 0 {
		t.Fatal("create made an outbound connection")
	}
}

// SP-04: each key breaking OD-13 A → 400; 0 rows.
func TestSP04_InvalidRoutingKeys(t *testing.T) {
	e := newAPI(t)
	before := e.channelsOfTenant(t)
	for name, k := range map[string]any{"empty": "", "short": "abc", "129": strings.Repeat("k", 129), "33": synthRoutingKey + "x",
		"space": "synthPDkey000000000000000000 sv2", "non-ascii": "synthPDkey0000000000000000000éé", "control": "synthPDkey000000000000000000\x01sv2", "number": 12345} {
		r := e.do(t, http.MethodPost, channelsPath, e.token(t, "owner"), map[string]any{"type": "pagerduty", "config": map[string]any{"routing_key": k}})
		if r.code != http.StatusBadRequest || !strings.Contains(r.body, "config.routing_key") {
			t.Errorf("%s: %d %s", name, r.code, r.body)
		}
		if s, ok := k.(string); ok && len(s) >= 8 && strings.Contains(r.body, s[:8]) {
			t.Errorf("%s: the error echoes the key", name)
		}
	}
	if e.channelsOfTenant(t) != before {
		t.Fatal("an invalid PagerDuty channel was stored")
	}
}

// SP-05: neither type returns 501; email and webhook responses carry no
// verification_basis (Task 20 shapes unchanged).
func TestSP05_NoNotImplementedAndTask20ShapesUnchanged(t *testing.T) {
	e := newAPI(t)
	for _, b := range []any{slackBody(synthSlackURL), pagerDutyBody(synthRoutingKey), map[string]any{"type": "slack", "config": map[string]any{}}} {
		if r := e.do(t, http.MethodPost, channelsPath, e.token(t, "owner"), b); r.code == http.StatusNotImplemented {
			t.Fatalf("501 returned: %s", r.body)
		}
	}
	r, m := e.create(t, webhookBody(e.rcv.url("/h21")))
	if _, ok := m["verification_basis"]; ok || !strings.Contains(r.body, "signing_secret") {
		t.Fatalf("webhook create changed: %s", r.body)
	}
	v := e.do(t, http.MethodPost, verifyPath(m["id"].(string)), e.token(t, "owner"), nil)
	if v.code != http.StatusOK || strings.Contains(v.body, "verification_basis") {
		t.Fatalf("webhook verify changed: %d %s", v.code, v.body)
	}
	_, em := e.create(t, emailBody("sp05@example.com"))
	if _, ok := em["verification_basis"]; ok {
		t.Fatal("email create carries verification_basis")
	}
	// A Task 21 verify key on an email or webhook channel is the Task 20
	// unknown-field 400.
	for _, id := range []string{em["id"].(string), m["id"].(string)} {
		r := e.do(t, http.MethodPost, verifyPath(id), e.token(t, "owner"), map[string]any{"send_test_message": true})
		if r.code != http.StatusBadRequest || !strings.Contains(r.body, msgUnknownField) {
			t.Fatalf("task 21 key on a task 20 channel: %d %s", r.code, r.body)
		}
	}
}

// SP-06: Slack verify (contract receiver, test environment).
func TestSP06_SlackVerify(t *testing.T) {
	e := newAPI(t)
	_, m := e.create(t, slackBody(loopbackSlackURL(e.rcv)))
	id := m["id"].(string)
	// Wrong bodies: 400, 0 requests, verified unchanged.
	for name, body := range map[string]any{"missing": nil, "false": map[string]any{"send_test_message": false}, "null": `{"send_test_message": null}`,
		"string": map[string]any{"send_test_message": "true"}, "pagerduty body": map[string]any{"administrative_confirmation": true},
		"code": map[string]any{"code": "ABCDEFGH"}, "both": map[string]any{"send_test_message": true, "code": "ABCDEFGH"}, "unknown": map[string]any{"x": 1}} {
		r := e.do(t, http.MethodPost, verifyPath(id), e.token(t, "admin"), body)
		if r.code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, r.code, r.body)
		}
	}
	if len(e.rcv.requests()) != 0 || e.isVerified(t, id) {
		t.Fatal("a wrong body sent something or verified the channel")
	}
	// Failure from the receiver: 422, exactly one request, never retried.
	e.rcv.set(http.StatusInternalServerError, 0)
	r := e.do(t, http.MethodPost, verifyPath(id), e.token(t, "owner"), map[string]any{"send_test_message": true})
	if r.code != http.StatusUnprocessableEntity || r.json(t)["error"] != "verification_failed" || r.json(t)["reason"] != "rejected" {
		t.Fatalf("failure: %d %s", r.code, r.body)
	}
	if len(e.rcv.requests()) != 1 || e.isVerified(t, id) {
		t.Fatalf("failure: %d requests, verified=%v", len(e.rcv.requests()), e.isVerified(t, id))
	}
	// Success: exactly one more request with exactly the §8.2 text, sent
	// with no transaction open.
	e.rcv.set(http.StatusOK, 0)
	var openTx = -1
	e.rcv.mu.Lock()
	e.rcv.onReq = func() { openTx = openTxCount(t, e.owner, pkg.db) }
	e.rcv.mu.Unlock()
	r = e.do(t, http.MethodPost, verifyPath(id), e.token(t, "owner"), map[string]any{"send_test_message": true})
	got := r.json(t)
	if r.code != http.StatusOK || got["verified"] != true || got["verification_basis"] != "slack_test_message" {
		t.Fatalf("success: %d %s", r.code, r.body)
	}
	reqs := e.rcv.requests()
	if len(reqs) != 2 {
		t.Fatalf("%d requests, want 2 in total", len(reqs))
	}
	var body map[string]any
	if err := json.Unmarshal(reqs[1].Body, &body); err != nil || len(body) != 1 || body["text"] != delivery.SlackVerificationText {
		t.Fatalf("test message body = %s", reqs[1].Body)
	}
	if openTx != 0 {
		t.Fatalf("%d transactions open during the Slack send", openTx)
	}
	var verifiedAt *time.Time
	_ = e.owner.QueryRow(context.Background(), `SELECT verified_at FROM notification_channels WHERE id = $1::uuid`, id).Scan(&verifiedAt)
	if verifiedAt == nil {
		t.Fatal("verified_at not set")
	}
	// Already verified: 200, nothing sent.
	if r := e.do(t, http.MethodPost, verifyPath(id), e.token(t, "owner"), map[string]any{"send_test_message": true}); r.code != http.StatusOK || len(e.rcv.requests()) != 2 {
		t.Fatalf("re-verify: %d, %d requests", r.code, len(e.rcv.requests()))
	}
	assertNoneLogged(t, e.logs.String(), map[string]string{"path": synthSlackPath, "token": "synthetictokenvalue0002", "text": delivery.SlackVerificationText})
}

// SP-07: PagerDuty verify by administrative confirmation; nothing is sent.
func TestSP07_PagerDutyAdministrativeConfirmation(t *testing.T) {
	e := newAPI(t)
	_, m := e.create(t, pagerDutyBody(synthRoutingKey))
	id := m["id"].(string)
	lb, other, refused := delivery.ProviderDialCounts()
	for name, body := range map[string]any{"missing": nil, "false": map[string]any{"administrative_confirmation": false},
		"slack body": map[string]any{"send_test_message": true}, "code": map[string]any{"code": "ABCDEFGH"}, "unknown": map[string]any{"y": true}} {
		if r := e.do(t, http.MethodPost, verifyPath(id), e.token(t, "owner"), body); r.code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, r.code)
		}
	}
	if e.isVerified(t, id) {
		t.Fatal("a wrong body verified the channel")
	}
	r := e.do(t, http.MethodPost, verifyPath(id), e.token(t, "admin"), map[string]any{"administrative_confirmation": true})
	got := r.json(t)
	if r.code != http.StatusOK || got["verified"] != true || got["verification_basis"] != "administrative_confirmation" || !e.isVerified(t, id) {
		t.Fatalf("confirm: %d %s", r.code, r.body)
	}
	if l2, o2, r2 := delivery.ProviderDialCounts(); l2 != lb || o2 != other || r2 != refused || len(e.rcv.requests()) != 0 {
		t.Fatal("PagerDuty verification made an outbound connection")
	}
}

// SP-07 (static): the §8.1 statement appears verbatim in the OpenAPI
// verify description, the service README and ADR-0011.
func TestSP07_PagerDutyStatementVerbatim(t *testing.T) {
	const statement = "PagerDuty channel verification is an administrative confirmation by a tenant Owner or Admin. FDDP sends nothing to PagerDuty when the channel is verified, and does not check that the routing key is valid or that the PagerDuty service exists or notifies anyone."
	for _, p := range []string{
		filepath.Join(repoRootDir(), "packages", "schema-contracts", "openapi", "openapi.yaml"),
		filepath.Join(repoRootDir(), "apps", "notification-service", "README.md"),
		filepath.Join(repoRootDir(), "docs", "architecture", "ADR-0011-slack-pagerduty-channels.md"),
	} {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("%s: %v", filepath.Base(p), err)
		}
		if !strings.Contains(strings.Join(strings.Fields(string(b)), " "), statement) {
			t.Errorf("%s does not contain the statement verbatim", filepath.Base(p))
		}
	}
}

// SP-08: a disabled channel → 409, nothing sent; another tenant's channel →
// a 404 byte-identical to a missing one.
func TestSP08_DisabledAndForeign(t *testing.T) {
	e := newAPI(t)
	ds := e.f.providerChannel(e.keys, typeSlack, loopbackSlackURL(e.rcv), false, true)
	dp := e.f.providerChannel(e.keys, typePagerDuty, synthRoutingKey, false, true)
	for id, body := range map[string]any{ds: map[string]any{"send_test_message": true}, dp: map[string]any{"administrative_confirmation": true}} {
		if r := e.do(t, http.MethodPost, verifyPath(id), e.token(t, "owner"), body); r.code != http.StatusConflict || !strings.Contains(r.body, "channel_disabled") {
			t.Fatalf("disabled: %d %s", r.code, r.body)
		}
	}
	other := newFixture(t, e.owner)
	fs := other.providerChannel(e.keys, typeSlack, loopbackSlackURL(e.rcv), false, false)
	fp := other.providerChannel(e.keys, typePagerDuty, synthRoutingKey, false, false)
	missing := e.do(t, http.MethodPost, verifyPath(uuid4()), e.token(t, "owner"), map[string]any{"send_test_message": true})
	for id, body := range map[string]any{fs: map[string]any{"send_test_message": true}, fp: map[string]any{"administrative_confirmation": true}} {
		r := e.do(t, http.MethodPost, verifyPath(id), e.token(t, "owner"), body)
		if r.code != http.StatusNotFound || r.body != missing.body {
			t.Fatalf("foreign: %d %q vs %q", r.code, r.body, missing.body)
		}
	}
	if len(e.rcv.requests()) != 0 {
		t.Fatal("something was sent")
	}
}

// SP-09: Viewer, ML Engineer and Billing Admin → 403 before any SQL; an
// API-key principal → 401.
func TestSP09_RBACAndAuth(t *testing.T) {
	iss := newOIDCIssuer(t)
	h := &handlers{repo: &repository{pool: nil}, rbac: rbacpolicy.MustLoad(), log: newTestLogger(&logBuffer{}), now: time.Now}
	srv := newServer(h, newAuthenticator(t, iss))
	tenant := uuid4()
	for _, role := range []string{"viewer", "ml_engineer", "billing_admin"} {
		tok := iss.token(t, tenant, role)
		for _, rq := range []struct {
			m, p string
			b    any
		}{{http.MethodPost, channelsPath, slackBody(synthSlackURL)}, {http.MethodPost, channelsPath, pagerDutyBody(synthRoutingKey)},
			{http.MethodPost, verifyPath(uuid4()), map[string]any{"send_test_message": true}}, {http.MethodPost, verifyPath(uuid4()), map[string]any{"administrative_confirmation": true}}} {
			if r := doRequest(t, srv, rq.m, rq.p, tok, rq.b); r.code != http.StatusForbidden {
				t.Fatalf("%s %s: %d", role, rq.p, r.code)
			}
		}
	}
	e := newAPI(t)
	before := e.channelsOfTenant(t)
	akSrv := newServer(e.h, apiKeyAuth{tenant: e.f.tenant})
	for _, b := range []any{slackBody(synthSlackURL), pagerDutyBody(synthRoutingKey)} {
		if r := doRequest(t, akSrv, http.MethodPost, channelsPath, "anything", b); r.code != http.StatusUnauthorized {
			t.Fatalf("api key principal: %d", r.code)
		}
		if r := e.do(t, http.MethodPost, channelsPath, "", b); r.code != http.StatusUnauthorized {
			t.Fatalf("no token: %d", r.code)
		}
	}
	if e.channelsOfTenant(t) != before {
		t.Fatal("an unauthorized request stored a channel")
	}
}

// SP-10: credential encryption binding.
func TestSP10_CredentialEncryption(t *testing.T) {
	e := newAPI(t)
	for _, b := range []struct {
		body any
		cred string
	}{{slackBody(synthSlackURL), synthSlackURL}, {pagerDutyBody(synthRoutingKey), synthRoutingKey}} {
		_, m := e.create(t, b.body)
		id := m["id"].(string)
		var ct []byte
		var kid string
		if err := e.owner.QueryRow(context.Background(), `SELECT secret_ciphertext, secret_key_id FROM notification_channels WHERE id = $1::uuid`, id).Scan(&ct, &kid); err != nil {
			t.Fatal(errorClass(err))
		}
		if kid != e.keys.ActiveKeyID() || strings.Contains(string(ct), b.cred) || strings.Contains(string(ct), synthSlackPath) {
			t.Fatalf("ciphertext/key id: %q", kid)
		}
		if pt, err := e.keys.Open(kid, ct, e.f.tenant, id); err != nil || string(pt) != b.cred {
			t.Fatal("decryption with the original binding failed")
		}
		if _, err := e.keys.Open(kid, ct, uuid4(), id); err == nil {
			t.Fatal("decryption with another tenant succeeded")
		}
		if _, err := e.keys.Open(kid, ct, e.f.tenant, uuid4()); err == nil {
			t.Fatal("decryption with another channel succeeded")
		}
	}
}

// SP-11: audit rows — exactly 1 created per channel, 1 verified per
// verified channel; none contains the URL, its path, its host or the key.
func TestSP11_Audit(t *testing.T) {
	e := newAPI(t)
	_, sm := e.create(t, slackBody(loopbackSlackURL(e.rcv)))
	_, pm := e.create(t, pagerDutyBody(synthRoutingKey))
	sid, pid := sm["id"].(string), pm["id"].(string)
	if r := e.do(t, http.MethodPost, verifyPath(sid), e.token(t, "owner"), map[string]any{"send_test_message": true}); r.code != http.StatusOK {
		t.Fatalf("slack verify: %d %s", r.code, r.body)
	}
	if r := e.do(t, http.MethodPost, verifyPath(pid), e.token(t, "owner"), map[string]any{"administrative_confirmation": true}); r.code != http.StatusOK {
		t.Fatalf("pagerduty verify: %d", r.code)
	}
	// Repeats are no-ops, not audited.
	_ = e.do(t, http.MethodPost, verifyPath(pid), e.token(t, "owner"), map[string]any{"administrative_confirmation": true})
	for _, id := range []string{sid, pid} {
		rows := e.auditRows(t, id)
		var created, verified int
		for _, a := range rows {
			switch a.Action {
			case "notification_channel.created":
				created++
			case "notification_channel.verified":
				verified++
			}
			if containsCredential(a.Raw) || strings.Contains(a.Raw, "127.0.0.1") || strings.Contains(a.Raw, "hooks.slack.com") || strings.Contains(a.Raw, "/services/") {
				t.Fatalf("audit row contains credential material: %s", a.Raw)
			}
		}
		if created != 1 || verified != 1 {
			t.Fatalf("%s: created=%d verified=%d", id, created, verified)
		}
	}
	assertNoneLogged(t, e.logs.String(), map[string]string{"path": synthSlackPath, "key": synthRoutingKey, "url": loopbackSlackURL(e.rcv)})
}
