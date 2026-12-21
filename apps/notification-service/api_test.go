package main

// Channel API integration tests (NS-06–NS-20, NS-51 for the verify path,
// NS-79 API side, NS-80): real OIDC middleware, real RBAC policy, real
// PostgreSQL scratch database, httptest TLS receiver (NOT a real HTTPS
// endpoint) and the smtptest responder (NOT a real SMTP server).

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

const channelsPath = "/v1/notification-channels"

func verifyPath(id string) string  { return channelsPath + "/" + id + "/verify" }
func channelPath(id string) string { return channelsPath + "/" + id }

func emailBody(addr string) map[string]any {
	return map[string]any{"type": "email", "config": map[string]any{"recipient": addr}}
}

func webhookBody(u string) map[string]any {
	return map[string]any{"type": "webhook", "config": map[string]any{"url": u}}
}

func (e *apiEnv) channelsOfTenant(t *testing.T) int {
	return count(t, e.owner, `SELECT count(*) FROM notification_channels WHERE tenant_id = $1::uuid`, e.f.tenant)
}

type auditRow struct {
	Action, ResourceID, ActorType, Summary string
	Payload                                map[string]any
	Raw                                    string
}

func (e *apiEnv) auditRows(t *testing.T, resourceID string) []auditRow {
	t.Helper()
	rows, err := e.owner.Query(context.Background(), `SELECT action, resource_id, actor_type, summary, convert_from(payload, 'UTF8')
		FROM audit_outbox WHERE tenant_id = $1::uuid AND resource_type = 'notification_channel' AND ($2 = '' OR resource_id = $2) ORDER BY seq`,
		e.f.tenant, resourceID)
	if err != nil {
		t.Fatalf("audit rows: %s", errorClass(err))
	}
	defer rows.Close()
	var out []auditRow
	for rows.Next() {
		var a auditRow
		if err := rows.Scan(&a.Action, &a.ResourceID, &a.ActorType, &a.Summary, &a.Raw); err != nil {
			t.Fatal(err)
		}
		_ = json.Unmarshal([]byte(a.Raw), &a.Payload)
		out = append(out, a)
	}
	return out
}

func (e *apiEnv) create(t *testing.T, body any) (response, map[string]any) {
	t.Helper()
	r := e.do(t, http.MethodPost, channelsPath, e.token(t, "owner"), body)
	if r.code != http.StatusCreated {
		t.Fatalf("create: %d %s", r.code, r.body)
	}
	return r, r.json(t)
}

var codeRE = regexp.MustCompile(`code is: ([A-Z2-7]{8})`)

func (e *apiEnv) lastCode(t *testing.T) string {
	t.Helper()
	msgs := e.smtp.Messages()
	if len(msgs) == 0 {
		t.Fatal("no verification mail received")
	}
	m := codeRE.FindStringSubmatch(msgs[len(msgs)-1].Data)
	if m == nil {
		t.Fatal("verification mail has no code")
	}
	return m[1]
}

// NS-06: create email → 201; one recipient; verified:false; redacted
// recipient_masked; tenant from the principal; audit created.
func TestNS06_CreateEmailChannel(t *testing.T) {
	e := newAPI(t)
	r, m := e.create(t, emailBody("alice.ops@example.com"))
	id, _ := m["id"].(string)
	if !delivery.IsUUID(id) || m["type"] != "email" || m["verified"] != false || m["disabled"] != false || m["created_at"] == "" {
		t.Fatalf("body: %s", r.body)
	}
	cfg, _ := m["config"].(map[string]any)
	if len(cfg) != 1 || cfg["recipient_masked"] != "a***@example.com" || strings.Contains(r.body, "alice.ops") {
		t.Fatalf("config not redacted: %s", r.body)
	}
	if _, ok := m["signing_secret"]; ok {
		t.Fatal("email channel must not carry a signing secret")
	}
	var tenant, raw string
	if err := e.owner.QueryRow(context.Background(), `SELECT tenant_id::text, config::text FROM notification_channels WHERE id = $1::uuid`, id).Scan(&tenant, &raw); err != nil {
		t.Fatal(err)
	}
	if tenant != e.f.tenant || !strings.Contains(raw, `"recipient": "alice.ops@example.com"`) {
		t.Fatalf("stored tenant/config wrong: %s", tenant)
	}
	a := e.auditRows(t, id)
	if len(a) != 1 || a[0].Action != "notification_channel.created" || a[0].ActorType != "oidc" {
		t.Fatalf("audit: %+v", a)
	}
}

// NS-07, NS-19: create webhook → 201 with signing_secret exactly once and
// Cache-Control: no-store; stored as ciphertext with a key id; redacted
// url_host; no later response contains the secret or ciphertext.
func TestNS07_NS19_CreateWebhookSecretOnce(t *testing.T) {
	e := newAPI(t)
	r, m := e.create(t, webhookBody(e.rcv.url("/hooks/fddp?x=1")))
	id := m["id"].(string)
	secret, _ := m["signing_secret"].(string)
	if !strings.HasPrefix(secret, "whsec_") || len(secret) != len("whsec_")+43 {
		t.Fatalf("signing_secret malformed")
	}
	if r.header.Get("Cache-Control") != "no-store" {
		t.Fatal("Cache-Control: no-store missing")
	}
	cfg := m["config"].(map[string]any)
	if len(cfg) != 1 || cfg["url_host"] != "127.0.0.1" || strings.Contains(r.body, "/hooks/fddp") {
		t.Fatalf("config not redacted: %v", cfg)
	}
	var ct []byte
	var kid string
	if err := e.owner.QueryRow(context.Background(), `SELECT secret_ciphertext, secret_key_id FROM notification_channels WHERE id = $1::uuid`, id).Scan(&ct, &kid); err != nil {
		t.Fatal(err)
	}
	if kid != "k1" || len(ct) < 29 || strings.Contains(string(ct), secret) || ct[0] != 0x01 {
		t.Fatal("secret not stored as versioned ciphertext with key id")
	}
	pt, err := e.keys.Open(kid, ct, e.f.tenant, id)
	if err != nil || string(pt) != secret {
		t.Fatal("stored ciphertext does not open to the disclosed secret")
	}
	// Later responses: verify (success) and a repeat verify never disclose it.
	v := e.do(t, http.MethodPost, verifyPath(id), e.token(t, "owner"), nil)
	v2 := e.do(t, http.MethodPost, verifyPath(id), e.token(t, "admin"), nil)
	for _, resp := range []response{v, v2} {
		if resp.code != http.StatusOK || strings.Contains(resp.body, secret) || strings.Contains(resp.body, "signing_secret") ||
			strings.Contains(resp.body, "ciphertext") {
			t.Fatalf("later response leaks secret material: %d", resp.code)
		}
	}
	for _, a := range e.auditRows(t, id) {
		if strings.Contains(a.Raw, secret) || strings.Contains(a.Raw, "secret") {
			t.Fatal("audit payload contains secret material")
		}
	}
}

// NS-08 (integration): owner and admin may create, verify and disable;
// ml_engineer, viewer and billing_admin → 403 before any SQL.
func TestNS08_RBAC(t *testing.T) {
	e := newAPI(t)
	for _, role := range []string{"owner", "admin"} {
		r := e.do(t, http.MethodPost, channelsPath, e.token(t, role), webhookBody(e.rcv.url("/h")))
		if r.code != http.StatusCreated {
			t.Fatalf("%s create: %d", role, r.code)
		}
		id := r.json(t)["id"].(string)
		if v := e.do(t, http.MethodPost, verifyPath(id), e.token(t, role), nil); v.code != http.StatusOK {
			t.Fatalf("%s verify: %d %s", role, v.code, v.body)
		}
		if d := e.do(t, http.MethodDelete, channelPath(id), e.token(t, role), nil); d.code != http.StatusNoContent {
			t.Fatalf("%s disable: %d", role, d.code)
		}
	}
	existing, _ := e.f.channel(e.keys, typeEmail, "x@example.com", false, false)
	before := e.channelsOfTenant(t)
	for _, role := range []string{"ml_engineer", "viewer", "billing_admin"} {
		for _, rq := range []struct{ m, p string }{{http.MethodPost, channelsPath}, {http.MethodPost, verifyPath(existing)}, {http.MethodDelete, channelPath(existing)}} {
			var body any
			if rq.p == channelsPath {
				body = emailBody("y@example.com")
			}
			if r := e.do(t, rq.m, rq.p, e.token(t, role), body); r.code != http.StatusForbidden {
				t.Fatalf("%s %s %s: %d", role, rq.m, rq.p, r.code)
			}
		}
	}
	if e.channelsOfTenant(t) != before || len(e.smtp.Messages()) != 0 {
		t.Fatal("a forbidden request changed state")
	}
	var disabled bool
	_ = e.owner.QueryRow(context.Background(), `SELECT disabled_at IS NOT NULL FROM notification_channels WHERE id = $1::uuid`, existing).Scan(&disabled)
	if disabled {
		t.Fatal("forbidden disable took effect")
	}
}

// NS-08 (unit): the 403 happens before any SQL — the handler has no
// database at all and must not reach it.
func TestNS08_ForbiddenBeforeAnySQL(t *testing.T) {
	iss := newOIDCIssuer(t)
	h := &handlers{repo: &repository{pool: nil}, rbac: rbacpolicy.MustLoad(), log: newTestLogger(&logBuffer{}), now: time.Now}
	srv := newServer(h, newAuthenticator(t, iss))
	tenant := uuid4()
	for _, role := range []string{"ml_engineer", "viewer", "billing_admin"} {
		tok := iss.token(t, tenant, role)
		for _, rq := range []struct{ m, p string }{{http.MethodPost, channelsPath}, {http.MethodPost, verifyPath(uuid4())}, {http.MethodDelete, channelPath(uuid4())}} {
			if r := doRequest(t, srv, rq.m, rq.p, tok, emailBody("a@example.com")); r.code != http.StatusForbidden {
				t.Fatalf("%s %s: %d", role, rq.p, r.code)
			}
		}
	}
}

// NS-09: invalid type, missing/extra config keys, more than one recipient,
// invalid or CR/LF-bearing address, body tenant_id → 400; nothing stored.
func TestNS09_CreateValidation(t *testing.T) {
	e := newAPI(t)
	cases := map[string]any{
		"no type":            map[string]any{"config": map[string]any{"recipient": "a@example.com"}},
		"bad type":           map[string]any{"type": "sms", "config": map[string]any{"recipient": "a@example.com"}},
		"type not string":    map[string]any{"type": 7, "config": map[string]any{"recipient": "a@example.com"}},
		"missing config":     map[string]any{"type": "email"},
		"null config":        map[string]any{"type": "email", "config": nil},
		"empty config":       map[string]any{"type": "email", "config": map[string]any{}},
		"extra config key":   map[string]any{"type": "email", "config": map[string]any{"recipient": "a@example.com", "cc": "b@example.com"}},
		"wrong config key":   map[string]any{"type": "email", "config": map[string]any{"url": "https://x.example"}},
		"two recipients":     emailBody("a@example.com, b@example.com"),
		"recipient list":     map[string]any{"type": "email", "config": map[string]any{"recipient": []string{"a@example.com", "b@example.com"}}},
		"display name":       emailBody("Alice <a@example.com>"),
		"crlf address":       emailBody("a@example.com\r\nBcc: victim@example.com"),
		"lf address":         emailBody("a@example.com\nX: y"),
		"not an address":     emailBody("not-an-address"),
		"too long":           emailBody(strings.Repeat("a", 250) + "@example.com"),
		"body tenant_id":     map[string]any{"type": "email", "config": map[string]any{"recipient": "a@example.com"}, "tenant_id": uuid4()},
		"unknown top field":  map[string]any{"type": "email", "config": map[string]any{"recipient": "a@example.com"}, "verified": true},
		"not json":           "{not json",
		"array body":         `[{"type":"email"}]`,
		"two objects":        `{"type":"email","config":{"recipient":"a@example.com"}} {}`,
		"empty body":         "",
		"invalid utf8 value": "{\"type\":\"email\",\"config\":{\"recipient\":\"\xff@example.com\"}}",
	}
	before := e.channelsOfTenant(t)
	for name, body := range cases {
		r := e.do(t, http.MethodPost, channelsPath, e.token(t, "owner"), body)
		if r.code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, r.code, r.body)
			continue
		}
		var v struct {
			Errors []fieldError `json:"errors"`
		}
		if json.Unmarshal([]byte(r.body), &v) != nil || len(v.Errors) == 0 || v.Errors[0].Field == "" {
			t.Errorf("%s: not the validation shape: %s", name, r.body)
		}
	}
	if e.channelsOfTenant(t) != before || len(e.auditRows(t, "")) != 0 {
		t.Fatal("an invalid request stored something")
	}
}

// NS-10: webhook URL rules at creation → 400; nothing stored.
func TestNS10_WebhookURLValidation(t *testing.T) {
	e := newAPI(t)
	// Production policy (no test override): https on 443 only.
	prod, err := delivery.NewEgressPolicy("", false)
	if err != nil {
		t.Fatal(err)
	}
	e.h.egress = prod
	cases := map[string]string{
		"http":        "http://hooks.example.com/x",
		"ftp":         "ftp://hooks.example.com/x",
		"port":        "https://hooks.example.com:8443/x",
		"userinfo":    "https://user:pw@hooks.example.com/x",
		"fragment":    "https://hooks.example.com/x#frag",
		"over-length": "https://hooks.example.com/" + strings.Repeat("a", 2100),
		"private ip":  "https://10.0.0.5/x",
		"loopback":    "https://127.0.0.1/x",
		"metadata":    "https://169.254.169.254/latest",
		"mapped":      "https://[::ffff:10.0.0.1]/x",
		"no host":     "https:///x",
		"relative":    "/x",
		"crlf":        "https://hooks.example.com/x\r\nHost: evil",
	}
	before := e.channelsOfTenant(t)
	for name, u := range cases {
		if r := e.do(t, http.MethodPost, channelsPath, e.token(t, "owner"), webhookBody(u)); r.code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, r.code, r.body)
		}
	}
	if e.channelsOfTenant(t) != before {
		t.Fatal("an invalid URL was stored")
	}
	if r := e.do(t, http.MethodPost, channelsPath, e.token(t, "owner"), webhookBody("https://hooks.example.com/fddp")); r.code != http.StatusCreated {
		t.Fatalf("valid public URL rejected: %d %s", r.code, r.body)
	}
}

// NS-11 (expected behaviour changed on purpose by Task 21, proposal §4
// item 10 and SP-05): slack and pagerduty are implemented, so they no
// longer answer 501. A Task-20-shaped config ({"url": ...}) is now a 400
// on the per-type key; nothing is stored.
func TestNS11_SlackPagerDutyNotImplemented(t *testing.T) {
	e := newAPI(t)
	before := e.channelsOfTenant(t)
	for typ, field := range map[string]string{"slack": "config.webhook_url", "pagerduty": "config.routing_key"} {
		r := e.do(t, http.MethodPost, channelsPath, e.token(t, "owner"), map[string]any{"type": typ, "config": map[string]any{"url": "https://x.example"}})
		if r.code == http.StatusNotImplemented || r.code != http.StatusBadRequest || !strings.Contains(r.body, field) {
			t.Fatalf("%s: %d %s", typ, r.code, r.body)
		}
	}
	if e.channelsOfTenant(t) != before {
		t.Fatal("stored a slack/pagerduty channel")
	}
}

// NS-12: unauthenticated → 401; an API key is not accepted; nothing stored.
func TestNS12_Unauthenticated(t *testing.T) {
	e := newAPI(t)
	before := e.channelsOfTenant(t)
	cases := map[string]string{
		"none":         "",
		"garbage":      "not-a-jwt",
		"api key":      "fddp_live_" + randHex(16),
		"wrong issuer": strings.Replace(e.token(t, "owner"), ".", "x.", 1),
	}
	for name, tok := range cases {
		for _, rq := range []struct{ m, p string }{{http.MethodPost, channelsPath}, {http.MethodPost, verifyPath(uuid4())}, {http.MethodDelete, channelPath(uuid4())}} {
			if r := e.do(t, rq.m, rq.p, tok, emailBody("a@example.com")); r.code != http.StatusUnauthorized {
				t.Fatalf("%s %s: %d", name, rq.p, r.code)
			}
		}
	}
	// An authenticated principal that did not come from OIDC (an API-key
	// principal) is rejected by the handler as well.
	h := e.h
	srv := newServer(h, apiKeyAuth{tenant: e.f.tenant})
	if r := doRequest(t, srv, http.MethodPost, channelsPath, "anything", emailBody("a@example.com")); r.code != http.StatusUnauthorized {
		t.Fatalf("api_key principal: %d", r.code)
	}
	if e.channelsOfTenant(t) != before {
		t.Fatal("unauthenticated request stored something")
	}
}

// NS-13, NS-51 (API): webhook verify success — a signed "test": true
// request is received with no transaction open; verified, verified_at set;
// audit verified.
func TestNS13_NS51_WebhookVerifySuccess(t *testing.T) {
	e := newAPI(t)
	_, m := e.create(t, webhookBody(e.rcv.url("/hook")))
	id, secret := m["id"].(string), m["signing_secret"].(string)
	var openDuringSend atomic.Int64
	openDuringSend.Store(-1)
	e.rcv.mu.Lock()
	e.rcv.onReq = func() { openDuringSend.Store(int64(openTxCount(t, e.owner, pkg.db))) }
	e.rcv.mu.Unlock()
	r := e.do(t, http.MethodPost, verifyPath(id), e.token(t, "owner"), nil)
	if r.code != http.StatusOK || r.json(t)["verified"] != true {
		t.Fatalf("verify: %d %s", r.code, r.body)
	}
	if openDuringSend.Load() != 0 {
		t.Fatalf("NS-51: %d fddp_app transaction(s) open during the verification send", openDuringSend.Load())
	}
	reqs := e.rcv.requests()
	if len(reqs) != 1 {
		t.Fatalf("receiver got %d requests", len(reqs))
	}
	got := reqs[0]
	var body map[string]any
	if err := json.Unmarshal(got.Body, &body); err != nil || body["test"] != true || body["schema_version"] != float64(1) || len(body) != 16 {
		t.Fatalf("test body: %s", got.Body)
	}
	for _, k := range []string{"notification_id", "event_id", "alert_id", "alert_rule_id", "model_id", "model_version_id", "feature_name",
		"metric_type", "threshold", "observed_value", "consecutive_breach_count", "severity", "status", "occurred_at"} {
		if _, ok := body[k]; !ok {
			t.Fatalf("test body lacks the §5.4 key %s", k)
		}
	}
	if !delivery.VerifySignature(got.Header.Get(delivery.HeaderSignature), []byte(secret), got.Body, time.Now(), delivery.SignatureTolerance) {
		t.Fatal("verification request signature does not verify with the disclosed secret")
	}
	if got.Header.Get(delivery.HeaderNotificationID) == "" || got.Header.Get("User-Agent") != delivery.UserAgent {
		t.Fatal("verification request headers missing")
	}
	var verified bool
	var at *time.Time
	_ = e.owner.QueryRow(context.Background(), `SELECT verified, verified_at FROM notification_channels WHERE id = $1::uuid`, id).Scan(&verified, &at)
	if !verified || at == nil {
		t.Fatal("not verified in the database")
	}
	a := e.auditRows(t, id)
	if len(a) != 2 || a[1].Action != "notification_channel.verified" {
		t.Fatalf("audit: %+v", a)
	}
}

// NS-14: webhook verify failure (5xx, timeout, blocked, redirect) → 422
// with a coarse class only; unchanged; not audited; no URL or host.
func TestNS14_WebhookVerifyFailure(t *testing.T) {
	e := newAPI(t)
	cases := []struct {
		name   string
		setup  func() string
		reason string
	}{
		{"5xx", func() string { e.rcv.set(503, 0); return e.rcv.url("/h5") }, "rejected"},
		{"redirect", func() string { e.rcv.set(302, 0); return e.rcv.url("/h3") }, "rejected"},
		{"4xx", func() string { e.rcv.set(404, 0); return e.rcv.url("/h4") }, "rejected"},
		{"unreachable", func() string { e.rcv.set(200, 0); return "https://127.0.0.1:1/closed" }, "unreachable_or_blocked"},
		{"timeout", func() string { e.rcv.set(200, 3*time.Second); return e.rcv.url("/slow") }, "timeout"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			u := c.setup()
			_, m := e.create(t, webhookBody(u))
			id := m["id"].(string)
			req := func() response {
				if c.name != "timeout" {
					return e.do(t, http.MethodPost, verifyPath(id), e.token(t, "owner"), nil)
				}
				// Bound the send with the request context (the client's
				// own total timeout is 10 s).
				ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				defer cancel()
				return doCtx(t, ctx, e.srv, http.MethodPost, verifyPath(id), e.token(t, "owner"))
			}
			r := req()
			if r.code != http.StatusUnprocessableEntity {
				t.Fatalf("%d %s", r.code, r.body)
			}
			var v map[string]string
			_ = json.Unmarshal([]byte(r.body), &v)
			if len(v) != 2 || v["error"] != "verification_failed" || v["reason"] != c.reason {
				t.Fatalf("body: %s", r.body)
			}
			if strings.Contains(r.body, "127.0.0.1") || strings.Contains(r.body, "http") {
				t.Fatal("response reveals the destination")
			}
			var verified bool
			_ = e.owner.QueryRow(context.Background(), `SELECT verified FROM notification_channels WHERE id = $1::uuid`, id).Scan(&verified)
			if verified || len(e.auditRows(t, id)) != 1 {
				t.Fatal("failed verification changed state or was audited")
			}
		})
	}
	e.rcv.set(200, 0)
	// Blocked at connect: the production policy refuses a loopback address
	// even though the URL is syntactically fine for the test policy.
	_, m := e.create(t, webhookBody(e.rcv.url("/blocked")))
	_, portStr, _ := net.SplitHostPort(e.rcv.srv.Listener.Addr().String())
	prod, err := delivery.NewEgressPolicy(portStr, false)
	if err != nil {
		t.Fatal(err)
	}
	prod.RootCAs = e.rcv.pool
	e.h.webhook = delivery.NewWebhookClient(prod)
	n := len(e.rcv.requests())
	r := e.do(t, http.MethodPost, verifyPath(m["id"].(string)), e.token(t, "owner"), nil)
	if r.code != http.StatusUnprocessableEntity || !strings.Contains(r.body, `"unreachable_or_blocked"`) || len(e.rcv.requests()) != n {
		t.Fatalf("blocked destination: %d %s", r.code, r.body)
	}
}

func doCtx(t *testing.T, ctx context.Context, srv http.Handler, method, path, token string) response {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, method, path, http.NoBody)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := newRecorder()
	srv.ServeHTTP(rec, req)
	return response{code: rec.Code, body: rec.Body.String(), header: rec.Header()}
}

// NS-15: verify on an already verified channel → 200 no-op, not audited;
// verify on a disabled channel → 409.
func TestNS15_VerifyNoOpAndDisabled(t *testing.T) {
	e := newAPI(t)
	_, m := e.create(t, webhookBody(e.rcv.url("/h")))
	id := m["id"].(string)
	if r := e.do(t, http.MethodPost, verifyPath(id), e.token(t, "owner"), nil); r.code != http.StatusOK {
		t.Fatal(r.body)
	}
	n := len(e.rcv.requests())
	if r := e.do(t, http.MethodPost, verifyPath(id), e.token(t, "owner"), nil); r.code != http.StatusOK || r.json(t)["verified"] != true {
		t.Fatalf("repeat verify: %d", r.code)
	}
	if len(e.rcv.requests()) != n || len(e.auditRows(t, id)) != 2 {
		t.Fatal("repeat verify sent or audited")
	}
	em, _ := e.f.channel(e.keys, typeEmail, "v@example.com", true, false)
	if r := e.do(t, http.MethodPost, verifyPath(em), e.token(t, "owner"), nil); r.code != http.StatusOK || len(e.smtp.Messages()) != 0 {
		t.Fatalf("verified email: %d", r.code)
	}
	for _, typ := range []string{typeEmail, typeWebhook} {
		target := "d@example.com"
		if typ == typeWebhook {
			target = e.rcv.url("/d")
		}
		d, _ := e.f.channel(e.keys, typ, target, false, true)
		r := e.do(t, http.MethodPost, verifyPath(d), e.token(t, "owner"), nil)
		if r.code != http.StatusConflict || !strings.Contains(r.body, "channel_disabled") {
			t.Fatalf("%s disabled: %d %s", typ, r.code, r.body)
		}
	}
	if len(e.rcv.requests()) != n || len(e.smtp.Messages()) != 0 {
		t.Fatal("a disabled channel was contacted")
	}
}

// NS-16: verify or disable on another tenant's channel or an unknown id →
// identical 404.
func TestNS16_Uniform404(t *testing.T) {
	e := newAPI(t)
	other := newFixture(t, e.owner)
	foreign, _ := other.channel(e.keys, typeEmail, "f@example.com", false, false)
	foreignHook, _ := other.channel(e.keys, typeWebhook, e.rcv.url("/f"), false, false)
	var bodies []string
	for _, id := range []string{foreign, foreignHook, uuid4()} {
		for _, rq := range []struct{ m, p string }{{http.MethodPost, verifyPath(id)}, {http.MethodDelete, channelPath(id)}} {
			r := e.do(t, rq.m, rq.p, e.token(t, "owner"), nil)
			if r.code != http.StatusNotFound {
				t.Fatalf("%s: %d", rq.p, r.code)
			}
			bodies = append(bodies, r.body)
		}
	}
	for _, b := range bodies {
		if b != bodies[0] {
			t.Fatalf("404 bodies differ: %q vs %q", b, bodies[0])
		}
	}
	var disabled bool
	_ = e.owner.QueryRow(context.Background(), `SELECT disabled_at IS NOT NULL FROM notification_channels WHERE id = $1::uuid`, foreign).Scan(&disabled)
	if disabled || len(e.rcv.requests()) != 0 || len(e.smtp.Messages()) != 0 {
		t.Fatal("another tenant's channel was touched")
	}
	if r := e.do(t, http.MethodPost, verifyPath("not-a-uuid"), e.token(t, "owner"), nil); r.code != http.StatusBadRequest {
		t.Fatalf("malformed id: %d", r.code)
	}
}

// NS-17: audit payloads contain only the §4.5 fields.
func TestNS17_AuditPayloadAllowlist(t *testing.T) {
	e := newAPI(t)
	_, m := e.create(t, webhookBody(e.rcv.url("/audit-path")))
	id, secret := m["id"].(string), m["signing_secret"].(string)
	e.do(t, http.MethodPost, verifyPath(id), e.token(t, "owner"), nil)
	e.do(t, http.MethodDelete, channelPath(id), e.token(t, "owner"), nil)
	_, em := e.create(t, emailBody("carol@example.com"))
	eid := em["id"].(string)
	e.do(t, http.MethodPost, verifyPath(eid), e.token(t, "owner"), nil)
	code := e.lastCode(t)
	e.do(t, http.MethodPost, verifyPath(eid), e.token(t, "owner"), map[string]string{"code": code})

	want := map[string][]string{
		"notification_channel.created":  {"id", "type", "verified", "disabled", "created_at"},
		"notification_channel.verified": {"verified", "verified_at"},
		"notification_channel.disabled": {"disabled_at"},
	}
	rows := e.auditRows(t, "")
	if len(rows) != 5 {
		t.Fatalf("audit rows: %d", len(rows))
	}
	var ct []byte
	_ = e.owner.QueryRow(context.Background(), `SELECT secret_ciphertext FROM notification_channels WHERE id = $1::uuid`, id).Scan(&ct)
	for _, a := range rows {
		for _, forbidden := range []string{secret, "audit-path", "127.0.0.1", "carol", "example.com", code, "config", "url", "recipient",
			"secret", "cipher", "hash", "code", fmt.Sprintf("%x", ct)} {
			if strings.Contains(strings.ToLower(a.Raw), strings.ToLower(forbidden)) {
				t.Fatalf("%s payload contains %q", a.Action, forbidden)
			}
		}
		if strings.Contains(a.Summary, e.f.tenant) {
			t.Fatal("summary contains tenant text")
		}
		for side, v := range a.Payload {
			obj, ok := v.(map[string]any)
			if !ok {
				continue
			}
			allowed := map[string]bool{}
			for _, k := range want[a.Action] {
				allowed[k] = true
			}
			for k := range obj {
				if !allowed[k] {
					t.Fatalf("%s %s has field %q", a.Action, side, k)
				}
			}
		}
	}
}

// NS-18: an audit failure in Tx C, V2, E2 or D rolls the mutation back
// (500); after a failed Tx C no secret is disclosed.
func TestNS18_AuditFailureRollsBack(t *testing.T) {
	e := newAPI(t)
	before := e.channelsOfTenant(t)
	e.audit.setFail(true)
	r := e.do(t, http.MethodPost, channelsPath, e.token(t, "owner"), webhookBody(e.rcv.url("/x")))
	if r.code != http.StatusInternalServerError || strings.Contains(r.body, "whsec_") || strings.Contains(r.body, "signing_secret") {
		t.Fatalf("Tx C: %d %s", r.code, r.body)
	}
	if e.channelsOfTenant(t) != before {
		t.Fatal("Tx C committed despite the audit failure")
	}
	e.audit.setFail(false)

	// Tx V2.
	_, m := e.create(t, webhookBody(e.rcv.url("/v2")))
	hook := m["id"].(string)
	e.audit.setFail(true)
	if r := e.do(t, http.MethodPost, verifyPath(hook), e.token(t, "owner"), nil); r.code != http.StatusInternalServerError {
		t.Fatalf("Tx V2: %d", r.code)
	}
	e.audit.setFail(false)
	var verified bool
	_ = e.owner.QueryRow(context.Background(), `SELECT verified FROM notification_channels WHERE id = $1::uuid`, hook).Scan(&verified)
	if verified {
		t.Fatal("Tx V2 committed despite the audit failure")
	}

	// Tx E2.
	_, em := e.create(t, emailBody("dave@example.com"))
	eid := em["id"].(string)
	if r := e.do(t, http.MethodPost, verifyPath(eid), e.token(t, "owner"), nil); r.code != http.StatusAccepted {
		t.Fatal(r.body)
	}
	code := e.lastCode(t)
	e.audit.setFail(true)
	if r := e.do(t, http.MethodPost, verifyPath(eid), e.token(t, "owner"), map[string]string{"code": code}); r.code != http.StatusInternalServerError {
		t.Fatalf("Tx E2: %d", r.code)
	}
	e.audit.setFail(false)
	var hashPresent bool
	_ = e.owner.QueryRow(context.Background(), `SELECT verified, verification_code_hash IS NOT NULL FROM notification_channels WHERE id = $1::uuid`, eid).Scan(&verified, &hashPresent)
	if verified || !hashPresent {
		t.Fatal("Tx E2 committed despite the audit failure")
	}
	if r := e.do(t, http.MethodPost, verifyPath(eid), e.token(t, "owner"), map[string]string{"code": code}); r.code != http.StatusOK {
		t.Fatalf("the code must still work after the rolled-back attempt: %d", r.code)
	}

	// Tx D.
	al := e.f.alert()
	mustExec(t, e.owner, `INSERT INTO notification_dispatches (id, tenant_id, alert_id, alert_event_id, notification_channel_id, channel_type, alert_snapshot)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, 'webhook', '{}'::jsonb)`, uuid4(), e.f.tenant, al, uuid4(), hook)
	e.audit.setFail(true)
	if r := e.do(t, http.MethodDelete, channelPath(hook), e.token(t, "owner"), nil); r.code != http.StatusInternalServerError {
		t.Fatalf("Tx D: %d", r.code)
	}
	e.audit.setFail(false)
	var disabled bool
	_ = e.owner.QueryRow(context.Background(), `SELECT disabled_at IS NOT NULL FROM notification_channels WHERE id = $1::uuid`, hook).Scan(&disabled)
	if disabled || count(t, e.owner, `SELECT count(*) FROM notification_dispatches WHERE notification_channel_id = $1::uuid AND status = 'pending'`, hook) != 1 {
		t.Fatal("Tx D committed despite the audit failure")
	}
	if !e.logs.has("api_error") || strings.Contains(e.logs.String(), "simulated audit outage") {
		t.Fatal("audit failure must be logged by class only")
	}
}

// NS-20: API logs contain none of the §8.4 forbidden items.
func TestNS20_APILogScan(t *testing.T) {
	e := newAPI(t)
	recipient := "planted.recipient." + randHex(4) + "@planted-domain.example"
	hookPath := "/planted-path-" + randHex(4)
	_, m := e.create(t, webhookBody(e.rcv.url(hookPath)))
	secret := m["signing_secret"].(string)
	e.do(t, http.MethodPost, verifyPath(m["id"].(string)), e.token(t, "owner"), nil)
	e.rcv.set(500, 0)
	_, m2 := e.create(t, webhookBody(e.rcv.url(hookPath+"/b")))
	e.do(t, http.MethodPost, verifyPath(m2["id"].(string)), e.token(t, "owner"), nil)
	e.rcv.set(200, 0)
	_, em := e.create(t, emailBody(recipient))
	eid := em["id"].(string)
	e.do(t, http.MethodPost, verifyPath(eid), e.token(t, "owner"), nil)
	code := e.lastCode(t)
	e.do(t, http.MethodPost, verifyPath(eid), e.token(t, "owner"), map[string]string{"code": "WRONGCOD"})
	e.do(t, http.MethodPost, verifyPath(eid), e.token(t, "owner"), map[string]string{"code": code})
	e.do(t, http.MethodDelete, channelPath(eid), e.token(t, "owner"), nil)
	e.audit.setFail(true)
	e.do(t, http.MethodPost, channelsPath, e.token(t, "owner"), emailBody(recipient))
	e.audit.setFail(false)
	tok := e.token(t, "owner")
	_, pw := appCreds()
	logs := e.logs.String()
	assertNoneLogged(t, logs, map[string]string{
		"secret": secret, "secret body": strings.TrimPrefix(secret, "whsec_"), "code": code, "recipient": recipient,
		"recipient local part": "planted.recipient", "recipient domain": "planted-domain", "masked recipient": delivery.MaskEmail(recipient),
		"webhook path": "planted-path", "webhook host": "127.0.0.1", "url scheme": "https://", "token": tok, "db password": pw,
	})
	for _, ev := range []string{"channel_created", "channel_verified", "channel_disabled"} {
		if !e.logs.has(ev) {
			t.Errorf("log event %s missing", ev)
		}
	}
}

// NS-79 (API side): disable → 204 audited once; repeats 204 without audit;
// pending dispatches end failed_permanent (channel_disabled) in Tx D.
func TestNS79_DisableAPI(t *testing.T) {
	e := newAPI(t)
	ch, _ := e.f.channel(e.keys, typeWebhook, e.rcv.url("/d"), true, false)
	al := e.f.alert()
	pending, inflight := uuid4(), uuid4()
	mustExec(t, e.owner, `INSERT INTO notification_dispatches (id, tenant_id, alert_id, alert_event_id, notification_channel_id, channel_type, alert_snapshot, status)
		VALUES ($1::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid, 'webhook', '{}'::jsonb, 'pending'),
		       ($2::uuid, $3::uuid, $4::uuid, $7::uuid, $6::uuid, 'webhook', '{}'::jsonb, 'in_flight')`,
		pending, inflight, e.f.tenant, al, uuid4(), ch, uuid4())
	for i := 0; i < 3; i++ {
		if r := e.do(t, http.MethodDelete, channelPath(ch), e.token(t, "owner"), nil); r.code != http.StatusNoContent || r.body != "" {
			t.Fatalf("disable %d: %d", i, r.code)
		}
	}
	a := e.auditRows(t, ch)
	if len(a) != 1 || a[0].Action != "notification_channel.disabled" {
		t.Fatalf("audit: %+v", a)
	}
	var st, code string
	_ = e.owner.QueryRow(context.Background(), `SELECT status, last_result_code FROM notification_dispatches WHERE id = $1::uuid`, pending).Scan(&st, &code)
	if st != "failed_permanent" || code != "channel_disabled" {
		t.Fatalf("pending dispatch: %s/%s", st, code)
	}
	_ = e.owner.QueryRow(context.Background(), `SELECT status FROM notification_dispatches WHERE id = $1::uuid`, inflight).Scan(&st)
	if st != "in_flight" {
		t.Fatal("an in_flight dispatch cannot be recalled by Tx D")
	}
	if count(t, e.owner, `SELECT count(*) FROM notification_channels WHERE id = $1::uuid`, ch) != 1 {
		t.Fatal("the row must be retained")
	}
}

// NS-80: email verification code — hash only; 15-min expiry; at most 5
// attempts then code_exhausted; 60 s resend limit → 429; the code never
// appears in logs, audit, responses or Kafka (no Kafka in the API path).
func TestNS80_EmailVerificationCode(t *testing.T) {
	e := newAPI(t)
	_, em := e.create(t, emailBody("erin@example.com"))
	id := em["id"].(string)
	tok := e.token(t, "owner")
	if r := e.do(t, http.MethodPost, verifyPath(id), tok, map[string]string{"code": "ABCDEFGH"}); r.code != 422 || !strings.Contains(r.body, "no_pending_code") {
		t.Fatalf("no pending: %d %s", r.code, r.body)
	}
	r := e.do(t, http.MethodPost, verifyPath(id), tok, nil)
	if r.code != http.StatusAccepted || r.body != "{\"status\":\"code_sent\"}\n" {
		t.Fatalf("step 1: %d %s", r.code, r.body)
	}
	code := e.lastCode(t)
	msgs := e.smtp.Messages()
	if len(msgs[0].To) != 1 || msgs[0].To[0] != "erin@example.com" || !msgs[0].TLS {
		t.Fatal("verification mail not sent to the single recipient over STARTTLS")
	}
	var hash []byte
	var exp, sent time.Time
	var attempts int
	_ = e.owner.QueryRow(context.Background(), `SELECT verification_code_hash, verification_expires_at, last_code_sent_at, verification_attempts
		FROM notification_channels WHERE id = $1::uuid`, id).Scan(&hash, &exp, &sent, &attempts)
	if len(hash) < 34 || strings.Contains(string(hash), code) || attempts != 0 {
		t.Fatal("code not stored as a keyed hash")
	}
	if d := exp.Sub(sent); d < 14*time.Minute+59*time.Second || d > 15*time.Minute+time.Second {
		t.Fatalf("expiry %v, want 15 min", d)
	}
	if !e.keys.CheckCode(hash, e.f.tenant, id, code) || e.keys.CheckCode(hash, e.f.tenant, uuid4(), code) {
		t.Fatal("hash not bound to tenant and channel")
	}
	// 60 s resend limit.
	if r := e.do(t, http.MethodPost, verifyPath(id), tok, nil); r.code != http.StatusTooManyRequests || len(e.smtp.Messages()) != 1 {
		t.Fatalf("resend within 60 s: %d", r.code)
	}
	// Wrong codes 1..5 → invalid_code (attempts counted); then exhausted.
	for i := 1; i <= 5; i++ {
		r := e.do(t, http.MethodPost, verifyPath(id), tok, map[string]string{"code": "ZZZZZZZ" + fmt.Sprint(i+1)})
		if r.code != 422 || !strings.Contains(r.body, `"invalid_code"`) {
			t.Fatalf("wrong attempt %d: %d %s", i, r.code, r.body)
		}
	}
	r = e.do(t, http.MethodPost, verifyPath(id), tok, map[string]string{"code": code})
	if r.code != 422 || !strings.Contains(r.body, "code_exhausted") {
		t.Fatalf("after 5 failures: %d %s", r.code, r.body)
	}
	// A new code after the resend window; then expiry.
	mustExec(t, e.owner, `UPDATE notification_channels SET last_code_sent_at = now() - interval '61 seconds' WHERE id = $1::uuid`, id)
	if r := e.do(t, http.MethodPost, verifyPath(id), tok, nil); r.code != http.StatusAccepted {
		t.Fatalf("new code: %d", r.code)
	}
	code2 := e.lastCode(t)
	mustExec(t, e.owner, `UPDATE notification_channels SET verification_expires_at = now() - interval '1 second' WHERE id = $1::uuid`, id)
	if r := e.do(t, http.MethodPost, verifyPath(id), tok, map[string]string{"code": code2}); r.code != 422 || !strings.Contains(r.body, "code_expired") {
		t.Fatalf("expired: %d %s", r.code, r.body)
	}
	// A fresh code verifies (normalized: lower case and a separator).
	mustExec(t, e.owner, `UPDATE notification_channels SET last_code_sent_at = now() - interval '61 seconds' WHERE id = $1::uuid`, id)
	e.do(t, http.MethodPost, verifyPath(id), tok, nil)
	code3 := e.lastCode(t)
	r = e.do(t, http.MethodPost, verifyPath(id), tok, map[string]string{"code": strings.ToLower(code3[:4]) + "-" + code3[4:]})
	if r.code != http.StatusOK || r.json(t)["verified"] != true {
		t.Fatalf("correct code: %d %s", r.code, r.body)
	}
	_ = e.owner.QueryRow(context.Background(), `SELECT verification_code_hash FROM notification_channels WHERE id = $1::uuid`, id).Scan(&hash)
	if hash != nil {
		t.Fatal("code fields not cleared after verification")
	}
	// The code never appears in logs, audit or responses.
	for _, c := range []string{code, code2, code3} {
		if strings.Contains(e.logs.String(), c) {
			t.Fatal("code logged")
		}
		for _, a := range e.auditRows(t, id) {
			if strings.Contains(a.Raw, c) {
				t.Fatal("code audited")
			}
		}
	}
	if strings.Contains(r.body, code3) {
		t.Fatal("code returned")
	}
	// The SMTP send happens outside any transaction (NS-51, email path).
	var open atomic.Int64
	open.Store(-1)
	e.smtp.OnData(func() { open.Store(int64(openTxCount(t, e.owner, pkg.db))) })
	_, em2 := e.create(t, emailBody("frank@example.com"))
	e.do(t, http.MethodPost, verifyPath(em2["id"].(string)), tok, nil)
	if open.Load() != 0 {
		t.Fatalf("NS-51: %d transaction(s) open during the code send", open.Load())
	}
	// A failed send answers 422 unreachable_or_blocked.
	e.smtp.SetReply("RCPT", "550 5.1.1 no such user")
	mustExec(t, e.owner, `UPDATE notification_channels SET last_code_sent_at = now() - interval '61 seconds' WHERE id = $1::uuid`, em2["id"])
	if r := e.do(t, http.MethodPost, verifyPath(em2["id"].(string)), tok, nil); r.code != 422 || !strings.Contains(r.body, "unreachable_or_blocked") {
		t.Fatalf("failed send: %d %s", r.code, r.body)
	}
}

func newRecorder() *httptest.ResponseRecorder { return httptest.NewRecorder() }

// apiKeyAuth authenticates every request as an API-key principal (the
// shape packages/auth-middleware's APIKeyAuthenticator produces).
type apiKeyAuth struct{ tenant string }

func (a apiKeyAuth) Authenticate(*http.Request) (*authmiddleware.Principal, error) {
	return &authmiddleware.Principal{TenantID: a.tenant, Subject: uuid4(), Role: "owner", AuthMethod: "api_key"}, nil
}
