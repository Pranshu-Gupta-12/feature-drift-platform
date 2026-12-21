package main

// API tests: the production HTTP stack — the unchanged
// authmiddleware.OIDCAuthenticator against an in-process OIDC issuer
// (RSA-signed JWTs; no real identity provider), the embedded RBAC policy —
// over the fake repository and the fake audit recorder, so repository and
// audit calls can be counted.

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func (e *apiEnv) createRule(t *testing.T, tok string, body map[string]interface{}) AlertRule {
	t.Helper()
	r := e.do(t, http.MethodPost, rulesPath(modelA, versionA), tok, body)
	if r.code != http.StatusCreated {
		t.Fatalf("create: %d %s", r.code, r.body)
	}
	assertAlertRuleShape(t, json.RawMessage(r.body))
	var a AlertRule
	_ = json.Unmarshal([]byte(r.body), &a)
	return a
}

// counts returns (repository calls, audit records) so far.
func (e *apiEnv) counts() (int64, int) { return e.repo.calls.Load(), len(e.audit.Calls()) }

func (e *apiEnv) expectNoCalls(t *testing.T, before func() (int64, int)) {
	t.Helper()
	r0, a0 := before()
	r1, a1 := e.counts()
	if r1 != r0 || a1 != a0 {
		t.Fatalf("repository calls %d→%d, audit records %d→%d; want none", r0, r1, a0, a1)
	}
}

func (e *apiEnv) snapshot() func() (int64, int) {
	r, a := e.counts()
	return func() (int64, int) { return r, a }
}

// AC-01 (API level) + AC-13: 201 with the 8-field AlertRule; one audit
// record attributed to the bearer's principal.
func TestAPI_CreateValid(t *testing.T) {
	e := newAPI(t)
	tok := e.iss.token(t, tenantA, "ml_engineer")
	a := e.createRule(t, tok, with(validCreate(), "suppression_window", "30m", "enabled", false))
	if a.ModelVersionID != versionA || a.FeatureName != "age" || a.MetricType != "psi" || a.Threshold != 0.2 ||
		a.Comparison != "gt" || a.SuppressionWindow == nil || *a.SuppressionWindow != "30m" || a.Enabled {
		t.Fatalf("rule = %+v", a)
	}
	calls := e.audit.Calls()
	if len(calls) != 1 || calls[0].Event.Action != "alert_rule.created" || calls[0].Principal.TenantID != tenantA ||
		calls[0].Principal.Subject != "user-ml_engineer" || calls[0].Principal.AuthMethod != "oidc" || calls[0].Event.ResourceID != a.ID {
		t.Fatalf("audit calls = %+v", calls)
	}
	if e.repo.rules[a.ID].tenant != tenantA {
		t.Fatal("stored under the wrong tenant")
	}
	// suppression_window absent → null in the response.
	b := e.createRule(t, tok, validCreate())
	if b.SuppressionWindow != nil || !b.Enabled {
		t.Fatalf("defaults: %+v", b)
	}
}

// AC-02: list returns exactly the version's rules, bytewise ordered, and
// is stable across calls. Lists are never audited.
func TestAPI_List(t *testing.T) {
	e := newAPI(t)
	tok := e.iss.token(t, tenantA, "owner")
	e.createRule(t, tok, with(validCreate(), "feature_name", "is_member", "metric_type", "chi_squared", "threshold", 3))
	e.createRule(t, tok, with(validCreate(), "metric_type", "ks", "threshold", 0.1))
	e.createRule(t, tok, validCreate())
	audits := len(e.audit.Calls())
	r1 := e.do(t, http.MethodGet, rulesPath(modelA, versionA), tok, nil)
	r2 := e.do(t, http.MethodGet, rulesPath(modelA, versionA), tok, nil)
	if r1.code != 200 || r1.body != r2.body {
		t.Fatalf("list: %d %s / %s", r1.code, r1.body, r2.body)
	}
	var rules []json.RawMessage
	_ = json.Unmarshal([]byte(r1.body), &rules)
	if len(rules) != 3 {
		t.Fatalf("got %d rules", len(rules))
	}
	var got []string
	for _, raw := range rules {
		assertAlertRuleShape(t, raw)
		var a AlertRule
		_ = json.Unmarshal(raw, &a)
		got = append(got, a.FeatureName+"/"+a.MetricType)
	}
	if strings.Join(got, ",") != "age/ks,age/psi,is_member/chi_squared" {
		t.Fatalf("order = %v", got)
	}
	if len(e.audit.Calls()) != audits {
		t.Fatal("list produced an audit record")
	}
}

// AC-03: each required field omitted, and wrong JSON types → 400 naming
// the field, with zero repository and audit calls.
func TestAPI_RequiredFields(t *testing.T) {
	e := newAPI(t)
	tok := e.iss.token(t, tenantA, "owner")
	snap := e.snapshot()
	for _, f := range []string{"feature_name", "metric_type", "threshold", "comparison"} {
		for _, body := range []map[string]interface{}{with(validCreate(), f, deleteKey), with(validCreate(), f, true)} {
			r := e.do(t, http.MethodPost, rulesPath(modelA, versionA), tok, body)
			if r.code != 400 || !strings.Contains(r.body, `"field":"`+f+`"`) {
				t.Fatalf("%s: %d %s", f, r.code, r.body)
			}
			assertErrorShape(t, r.body, true)
		}
	}
	e.expectNoCalls(t, snap)
}

// AC-04: threshold domains end to end.
func TestAPI_ThresholdDomain(t *testing.T) {
	e := newAPI(t)
	tok := e.iss.token(t, tenantA, "owner")
	cases := []struct {
		body string
		want int
	}{
		{`{"feature_name":"age","metric_type":"psi","threshold":-0.1,"comparison":"gt"}`, 400},
		{`{"feature_name":"age","metric_type":"ks","threshold":1.01,"comparison":"gt"}`, 400},
		{`{"feature_name":"country","metric_type":"js_divergence","threshold":1.0,"comparison":"gt"}`, 201},
		{`{"feature_name":"country","metric_type":"chi_squared","threshold":1e6,"comparison":"gt"}`, 201},
		{`{"feature_name":"age","metric_type":"psi","threshold":1e400,"comparison":"gt"}`, 400},
	}
	for _, c := range cases {
		if r := e.do(t, http.MethodPost, rulesPath(modelA, versionA), tok, c.body); r.code != c.want {
			t.Fatalf("%s: %d %s, want %d", c.body, r.code, r.body, c.want)
		}
	}
	if n := len(e.repo.rules); n != 2 {
		t.Fatalf("stored %d rules, want 2", n)
	}
}

// AC-05: feature membership and metric suitability (schema-dependent,
// decided after the parent chain). Rejections store nothing and audit
// nothing.
func TestAPI_FeatureSuitability(t *testing.T) {
	e := newAPI(t)
	tok := e.iss.token(t, tenantA, "owner")
	cases := []struct {
		feature, metric string
		threshold       float64
		want            int
		field           string
	}{
		{"absent", "psi", 0.1, 400, "feature_name"},
		{"country", "psi", 0.1, 400, "metric_type"},
		{"is_member", "chi_squared", 0.1, 201, ""},
		{"embedding", "psi", 0.1, 400, "feature_name"},
		{"embedding", "js_divergence", 0.1, 400, "feature_name"},
	}
	for _, c := range cases {
		r := e.do(t, http.MethodPost, rulesPath(modelA, versionA), tok, map[string]interface{}{
			"feature_name": c.feature, "metric_type": c.metric, "threshold": c.threshold, "comparison": "gte"})
		if r.code != c.want || (c.field != "" && !strings.Contains(r.body, `"field":"`+c.field+`"`)) {
			t.Fatalf("%s/%s: %d %s", c.feature, c.metric, r.code, r.body)
		}
	}
	if len(e.repo.rules) != 1 || len(e.audit.Calls()) != 1 {
		t.Fatalf("rules=%d audits=%d, want 1/1", len(e.repo.rules), len(e.audit.Calls()))
	}
}

// AC-06: invalid UTF-8 (raw 0xff inside a JSON string) is rejected before
// decoding on POST and PATCH; enums and name limits.
func TestAPI_EncodingEnumsNames(t *testing.T) {
	e := newAPI(t)
	tok := e.iss.token(t, tenantA, "owner")
	rule := e.createRule(t, tok, validCreate())
	snap := e.snapshot()
	bad := []byte("{\"feature_name\":\"ag\xffe\",\"metric_type\":\"psi\",\"threshold\":0.2,\"comparison\":\"gt\"}")
	want := `{"errors":[{"field":"body","message":"request body must be valid UTF-8"}]}` + "\n"
	if r := e.do(t, http.MethodPost, rulesPath(modelA, versionA), tok, bad); r.code != 400 || r.body != want {
		t.Fatalf("POST invalid UTF-8: %d %s", r.code, r.body)
	}
	if r := e.do(t, http.MethodPatch, rulePath(modelA, versionA, rule.ID), tok, []byte("{\"suppression_window\":\"5\xffm\"}")); r.code != 400 || r.body != want {
		t.Fatalf("PATCH invalid UTF-8: %d %s", r.code, r.body)
	}
	for _, body := range []map[string]interface{}{
		with(validCreate(), "comparison", "eq"), with(validCreate(), "metric_type", "kl"),
		with(validCreate(), "feature_name", ""), with(validCreate(), "feature_name", strings.Repeat("a", 257)),
		with(validCreate(), "feature_name", "a\x00b"),
	} {
		if r := e.do(t, http.MethodPost, rulesPath(modelA, versionA), tok, body); r.code != 400 {
			t.Fatalf("%v: %d %s", body, r.code, r.body)
		}
	}
	e.expectNoCalls(t, snap)
	for _, r := range e.repo.rules {
		if strings.ContainsRune(r.rule.FeatureName, '\uFFFD') {
			t.Fatal("a U+FFFD row was stored")
		}
	}
}

// AC-07: unknown fields, multiple objects, size limit, suppression window
// grammar; rejected bodies never reach the repository.
func TestAPI_BodyHygieneAndSuppression(t *testing.T) {
	e := newAPI(t)
	tok := e.iss.token(t, tenantA, "owner")
	snap := e.snapshot()
	two := string(mustJSON(t, validCreate())) + string(mustJSON(t, validCreate()))
	big := `{"feature_name":"age","metric_type":"psi","threshold":0.2,"comparison":"gt","x":"` + strings.Repeat("a", int(maxBodyBytes)) + `"}`
	for name, body := range map[string]interface{}{
		"tenant_id": with(validCreate(), "tenant_id", tenantB), "id": with(validCreate(), "id", newUUIDNoT()),
		"two objects": two, "16KiB+1": big,
		"3m": with(validCreate(), "suppression_window", "3m"), "7m": with(validCreate(), "suppression_window", "7m"),
		"169h": with(validCreate(), "suppression_window", "169h"), "1d": with(validCreate(), "suppression_window", "1d"),
		"empty": with(validCreate(), "suppression_window", ""), "05m": with(validCreate(), "suppression_window", "05m"),
	} {
		if r := e.do(t, http.MethodPost, rulesPath(modelA, versionA), tok, body); r.code != 400 {
			t.Fatalf("%s: %d %s", name, r.code, r.body)
		}
	}
	e.expectNoCalls(t, snap)
	for _, sw := range []string{"30m", "1h", "168h"} {
		if a := e.createRule(t, tok, with(validCreate(), "suppression_window", sw)); a.SuppressionWindow == nil || *a.SuppressionWindow != sw {
			t.Fatalf("%s: %+v", sw, a)
		}
	}
	if a := e.createRule(t, tok, with(validCreate(), "suppression_window", nil)); a.SuppressionWindow != nil {
		t.Fatalf("null: %+v", a)
	}
	exact := `{"feature_name":"age","metric_type":"psi","threshold":0.2,"comparison":"gt"}`
	exact += strings.Repeat(" ", int(maxBodyBytes)-len(exact))
	if r := e.do(t, http.MethodPost, rulesPath(modelA, versionA), tok, exact); r.code != 201 {
		t.Fatalf("exactly 16 KiB: %d %s", r.code, r.body)
	}
}

// AC-08: partial updates change only the supplied column; each success is
// audited with before/after of the supplied fields only.
func TestAPI_PartialUpdate(t *testing.T) {
	e := newAPI(t)
	tok := e.iss.token(t, tenantA, "admin")
	a := e.createRule(t, tok, with(validCreate(), "suppression_window", "1h"))
	r := e.do(t, http.MethodPatch, rulePath(modelA, versionA, a.ID), tok, `{"enabled":false}`)
	assertAlertRuleShape(t, json.RawMessage(r.body))
	var b AlertRule
	_ = json.Unmarshal([]byte(r.body), &b)
	if r.code != 200 || b.Enabled || b.Threshold != a.Threshold || *b.SuppressionWindow != "1h" || b.Comparison != a.Comparison {
		t.Fatalf("enabled=false: %d %+v", r.code, b)
	}
	r = e.do(t, http.MethodPatch, rulePath(modelA, versionA, a.ID), tok, `{"suppression_window":null}`)
	var c AlertRule
	_ = json.Unmarshal([]byte(r.body), &c)
	if r.code != 200 || c.SuppressionWindow != nil || c.Enabled || c.Threshold != a.Threshold {
		t.Fatalf("clear suppression: %d %+v", r.code, c)
	}
	calls := e.audit.Calls()
	last := calls[len(calls)-1].Event
	if last.Action != "alert_rule.updated" || string(last.Before) != `{"suppression_window":"1h"}` || string(last.After) != `{"suppression_window":null}` {
		t.Fatalf("audit = %s %s %s", last.Action, last.Before, last.After)
	}
}

// AC-09: update restrictions leave the row unchanged and unaudited.
func TestAPI_UpdateRestrictions(t *testing.T) {
	e := newAPI(t)
	tok := e.iss.token(t, tenantA, "owner")
	a := e.createRule(t, tok, with(validCreate(), "metric_type", "ks", "threshold", 0.3))
	snap := e.snapshot()
	for _, body := range []string{`{}`, `{"feature_name":"x"}`, `{"metric_type":"psi"}`} {
		if r := e.do(t, http.MethodPatch, rulePath(modelA, versionA, a.ID), tok, body); r.code != 400 {
			t.Fatalf("%s: %d %s", body, r.code, r.body)
		}
	}
	e.expectNoCalls(t, snap)
	if r := e.do(t, http.MethodPatch, rulePath(modelA, versionA, a.ID), tok, `{"threshold":2}`); r.code != 400 || !strings.Contains(r.body, `"field":"threshold"`) {
		t.Fatalf("threshold 2 on ks: %d %s", r.code, r.body)
	}
	if got := e.repo.rules[a.ID].rule; got != a {
		t.Fatalf("row changed: %+v", got)
	}
	if len(e.audit.Calls()) != 1 {
		t.Fatal("a rejected update was audited")
	}
}

// AC-10: delete, then delete again.
func TestAPI_Delete(t *testing.T) {
	e := newAPI(t)
	tok := e.iss.token(t, tenantA, "owner")
	a := e.createRule(t, tok, validCreate())
	r := e.do(t, http.MethodDelete, rulePath(modelA, versionA, a.ID), tok, nil)
	if r.code != 204 || r.body != "" {
		t.Fatalf("delete: %d %q", r.code, r.body)
	}
	r = e.do(t, http.MethodDelete, rulePath(modelA, versionA, a.ID), tok, nil)
	if r.code != 404 || r.body != `{"error":"alert rule not found"}`+"\n" {
		t.Fatalf("second delete: %d %s", r.code, r.body)
	}
	calls := e.audit.Calls()
	if len(calls) != 2 || calls[1].Event.Action != "alert_rule.deleted" || len(calls[1].Event.After) != 0 {
		t.Fatalf("audit: %+v", calls)
	}
	e.repo.rules[a.ID] = &fakeRule{tenant: tenantA, rule: a, referenced: true}
	if r := e.do(t, http.MethodDelete, rulePath(modelA, versionA, a.ID), tok, nil); r.code != 409 ||
		r.body != `{"error":"alert rule is referenced by alerts; disable it instead"}`+"\n" {
		t.Fatalf("referenced: %d %s", r.code, r.body)
	}
	if len(e.audit.Calls()) != 2 {
		t.Fatal("a refused delete was audited")
	}
}

// AC-11: every authentication failure is the middleware's 401 text/plain
// "unauthorized\n", before any handler, repository or audit call.
func TestAPI_AuthenticationFailures(t *testing.T) {
	e := newAPI(t)
	_, other := keys(t)
	now := time.Now()
	claims := func(mut func(map[string]interface{})) string {
		c := e.iss.claims(tenantA, "owner")
		mut(c)
		return e.iss.sign(t, e.iss.key, c)
	}
	toks := map[string]string{
		"bad signature": e.iss.sign(t, other, e.iss.claims(tenantA, "owner")),
		"wrong iss":     claims(func(c map[string]interface{}) { c["iss"] = "https://other.example" }),
		"wrong aud":     claims(func(c map[string]interface{}) { c["aud"] = "someone-else" }),
		"expired":       claims(func(c map[string]interface{}) { c["exp"] = now.Add(-time.Minute).Unix() }),
		"nbf future":    claims(func(c map[string]interface{}) { c["nbf"] = now.Add(10 * time.Minute).Unix() }),
		"no tenant":     claims(func(c map[string]interface{}) { delete(c, "tenant_id") }),
		"no role":       claims(func(c map[string]interface{}) { delete(c, "role") }),
		"unknown role":  claims(func(c map[string]interface{}) { c["role"] = "superuser" }),
		"no sub":        claims(func(c map[string]interface{}) { c["sub"] = "" }),
		"garbage":       "not.a.jwt",
	}
	snap := e.snapshot()
	check := func(name string, r response) {
		t.Helper()
		if r.code != 401 || r.body != "unauthorized\n" || r.header.Get("Content-Type") != "text/plain; charset=utf-8" || r.header.Get("WWW-Authenticate") != "" {
			t.Fatalf("%s: %d %q %v", name, r.code, r.body, r.header)
		}
	}
	for name, tok := range toks {
		for _, req := range []struct{ method, path string }{
			{http.MethodPost, rulesPath(modelA, versionA)}, {http.MethodGet, rulesPath(modelA, versionA)},
			{http.MethodPatch, rulePath(modelA, versionA, newUUIDNoT())}, {http.MethodDelete, rulePath(modelA, versionA, newUUIDNoT())},
		} {
			check(name, e.do(t, req.method, req.path, tok, validCreate()))
		}
	}
	check("no header", e.do(t, http.MethodGet, rulesPath(modelA, versionA), "", nil))
	check("basic scheme", e.do(t, http.MethodGet, rulesPath(modelA, versionA), "", nil, "Authorization", "Basic dXNlcjpwYXNz"))
	e.expectNoCalls(t, snap)
	// Scheme is case-insensitive.
	if r := e.do(t, http.MethodGet, rulesPath(modelA, versionA), "", nil, "Authorization", "bearer "+e.iss.token(t, tenantA, "viewer")); r.code != 200 {
		t.Fatalf("lower-case scheme: %d", r.code)
	}
}

// AC-12 (API level): pagination never produces a negative offset, an SQL
// error or a 500.
func TestAPI_Pagination(t *testing.T) {
	e := newAPI(t)
	tok := e.iss.token(t, tenantA, "owner")
	for i := 0; i < 55; i++ {
		e.createRule(t, tok, validCreate())
	}
	count := func(q string) (int, int, string) {
		r := e.do(t, http.MethodGet, rulesPath(modelA, versionA)+q, tok, nil)
		var rules []AlertRule
		_ = json.Unmarshal([]byte(r.body), &rules)
		return r.code, len(rules), r.body
	}
	if c, n, _ := count(""); c != 200 || n != 50 {
		t.Fatalf("default: %d %d", c, n)
	}
	if c, n, _ := count("?page=2"); c != 200 || n != 5 {
		t.Fatalf("page 2: %d %d", c, n)
	}
	if c, n, _ := count("?page_size=200"); c != 200 || n != 55 {
		t.Fatalf("200: %d %d", c, n)
	}
	if c, _, b := count("?page=3"); c != 200 || b != "[]\n" {
		t.Fatalf("past end: %d %s", c, b)
	}
	for q, msg := range map[string]string{
		"?page_size=201": msgPageSizeInvalid, "?page=0": msgPageInvalid, "?page=1&page=2": msgPageInvalid,
		"?page=" + strconv.FormatInt(math.MaxInt64, 10) + "&page_size=200": msgPageTooLarge,
		"?page=99999999999999999999":                                       msgPageInvalid,
	} {
		c, _, b := count(q)
		if c != 400 || !strings.Contains(b, msg) {
			t.Fatalf("%s: %d %s", q, c, b)
		}
		assertErrorShape(t, b, true)
	}
}

// AC-14, AC-15, AC-16: the RBAC matrix over all four operations.
func TestAPI_RoleMatrix(t *testing.T) {
	ops := func(e *apiEnv, tok string, id string) []response {
		return []response{
			e.do(t, http.MethodPost, rulesPath(modelA, versionA), tok, validCreate()),
			e.do(t, http.MethodGet, rulesPath(modelA, versionA), tok, nil),
			e.do(t, http.MethodPatch, rulePath(modelA, versionA, id), tok, `{"enabled":false}`),
			e.do(t, http.MethodDelete, rulePath(modelA, versionA, id), tok, nil),
		}
	}
	for _, role := range []string{"owner", "admin", "ml_engineer"} {
		e := newAPI(t)
		seed := e.createRule(t, e.iss.token(t, tenantA, "owner"), validCreate())
		got := ops(e, e.iss.token(t, tenantA, role), seed.ID)
		for i, want := range []int{201, 200, 200, 204} {
			if got[i].code != want {
				t.Fatalf("%s op %d: %d %s", role, i, got[i].code, got[i].body)
			}
		}
	}
	for role, want := range map[string][]int{"viewer": {403, 200, 403, 403}, "billing_admin": {403, 403, 403, 403}} {
		e := newAPI(t)
		seed := e.createRule(t, e.iss.token(t, tenantA, "owner"), validCreate())
		r0, a0 := e.counts()
		got := ops(e, e.iss.token(t, tenantA, role), seed.ID)
		listCalls := int64(0)
		for i, w := range want {
			if got[i].code != w {
				t.Fatalf("%s op %d: %d %s", role, i, got[i].code, got[i].body)
			}
			if w == 403 && got[i].body != `{"error":"forbidden"}`+"\n" {
				t.Fatalf("403 body: %s", got[i].body)
			}
			if w == 200 {
				listCalls++
			}
		}
		r1, a1 := e.counts()
		if r1-r0 != listCalls || a1 != a0 {
			t.Fatalf("%s: repository calls +%d (want +%d), audit +%d", role, r1-r0, listCalls, a1-a0)
		}
	}
}

// AC-17: authorization is decided before any validation.
func TestAPI_AuthorizationBeforeValidation(t *testing.T) {
	e := newAPI(t)
	if r := e.do(t, http.MethodPost, rulesPath(modelA, versionA), e.iss.token(t, tenantA, "viewer"), `{"bogus":`); r.code != 403 {
		t.Fatalf("viewer + invalid body: %d", r.code)
	}
	if r := e.do(t, http.MethodGet, rulesPath("not-a-uuid", versionA), e.iss.token(t, tenantA, "billing_admin"), nil); r.code != 403 {
		t.Fatalf("billing_admin + invalid path: %d", r.code)
	}
	if r := e.do(t, http.MethodDelete, rulePath(modelA, versionA, "x"), e.iss.token(t, tenantA, "viewer"), nil); r.code != 403 {
		t.Fatalf("viewer + invalid rule id: %d", r.code)
	}
	// And path ids are validated for permitted roles.
	r := e.do(t, http.MethodPatch, rulePath("x", "y", "z"), e.iss.token(t, tenantA, "owner"), `{"enabled":true}`)
	if r.code != 400 || !strings.Contains(r.body, `"field":"id"`) || !strings.Contains(r.body, `"field":"version_id"`) || !strings.Contains(r.body, `"field":"rule_id"`) {
		t.Fatalf("invalid path ids: %d %s", r.code, r.body)
	}
}

// AC-18: API keys are not accepted; with both credentials the bearer
// alone authenticates.
func TestAPI_NoAPIKeyAccess(t *testing.T) {
	e := newAPI(t)
	if r := e.do(t, http.MethodGet, rulesPath(modelA, versionA), "", nil, "X-Api-Key", "fddp_live_test_key"); r.code != 401 {
		t.Fatalf("api key only: %d", r.code)
	}
	r := e.do(t, http.MethodPost, rulesPath(modelA, versionA), e.iss.token(t, tenantA, "ml_engineer"), validCreate(), "X-Api-Key", "fddp_live_test_key")
	if r.code != 201 {
		t.Fatalf("key + bearer: %d %s", r.code, r.body)
	}
	if c := e.audit.Calls(); len(c) != 1 || c[0].Principal.Subject != "user-ml_engineer" || c[0].Principal.AuthMethod != "oidc" {
		t.Fatalf("principal: %+v", c)
	}
}

// AC-24: tenant is never taken from the request.
func TestAPI_TenantNotForgeable(t *testing.T) {
	e := newAPI(t)
	tokA := e.iss.token(t, tenantA, "owner")
	if r := e.do(t, http.MethodPost, rulesPath(modelA, versionA), tokA, with(validCreate(), "tenant_id", tenantB)); r.code != 400 || !strings.Contains(r.body, `"field":"tenant_id"`) {
		t.Fatalf("body tenant_id: %d %s", r.code, r.body)
	}
	r := e.do(t, http.MethodPost, rulesPath(modelA, versionA)+"?tenant_id="+tenantB, tokA, validCreate(), "X-Tenant", tenantB, "X-Tenant-Id", tenantB)
	if r.code != 201 {
		t.Fatalf("query/header tenant: %d %s", r.code, r.body)
	}
	var a AlertRule
	_ = json.Unmarshal([]byte(r.body), &a)
	if e.repo.rules[a.ID].tenant != tenantA || e.audit.Calls()[0].Principal.TenantID != tenantA {
		t.Fatal("request-supplied tenant influenced the write")
	}
	// Tenant B cannot reach A's version even by naming it.
	if r := e.do(t, http.MethodGet, rulesPath(modelA, versionA), e.iss.token(t, tenantB, "owner"), nil, "X-Tenant", tenantA); r.code != 404 {
		t.Fatalf("B listing A's version: %d", r.code)
	}
}

// AC-27: a tenant claim that is not a UUID is a 500 before any
// repository or audit call, and its value is not logged.
func TestAPI_MalformedTenantClaim(t *testing.T) {
	e := newAPI(t)
	tok := e.iss.token(t, "not-a-uuid-tenant-zq", "owner")
	snap := e.snapshot()
	for _, r := range []response{
		e.do(t, http.MethodPost, rulesPath(modelA, versionA), tok, validCreate()),
		e.do(t, http.MethodGet, rulesPath(modelA, versionA), tok, nil),
		e.do(t, http.MethodPatch, rulePath(modelA, versionA, newUUIDNoT()), tok, `{"enabled":true}`),
		e.do(t, http.MethodDelete, rulePath(modelA, versionA, newUUIDNoT()), tok, nil),
	} {
		if r.code != 500 || r.body != `{"error":"internal error"}`+"\n" {
			t.Fatalf("got %d %s", r.code, r.body)
		}
	}
	e.expectNoCalls(t, snap)
	if strings.Contains(e.logs.String(), "not-a-uuid-tenant-zq") {
		t.Fatal("tenant claim value logged")
	}
}

// AC-39 (API level): an audit failure inside the transaction is a 500,
// and the fake repository stores nothing.
func TestAPI_AuditFailureIs500(t *testing.T) {
	e := newAPI(t)
	tok := e.iss.token(t, tenantA, "owner")
	a := e.createRule(t, tok, validCreate())
	e.audit.Err = errors.New("simulated audit outage")
	for _, r := range []response{
		e.do(t, http.MethodPost, rulesPath(modelA, versionA), tok, validCreate()),
		e.do(t, http.MethodPatch, rulePath(modelA, versionA, a.ID), tok, `{"enabled":false}`),
		e.do(t, http.MethodDelete, rulePath(modelA, versionA, a.ID), tok, nil),
	} {
		if r.code != 500 || r.body != `{"error":"internal error"}`+"\n" {
			t.Fatalf("got %d %s", r.code, r.body)
		}
	}
	if len(e.repo.rules) != 1 || !e.repo.rules[a.ID].rule.Enabled {
		t.Fatal("mutation applied despite audit failure")
	}
}

// AC-44 (API level): failure logs carry no token, Authorization value,
// body, feature name or query string.
func TestAPI_LogsContainNoSecrets(t *testing.T) {
	var std bytes.Buffer
	log.SetOutput(&std)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	e := newAPI(t)
	tok := e.iss.token(t, tenantA, "owner")
	feature := "zq_secret_feature_name"
	e.repo.versions[versionA] = fakeVersion{tenantA, modelA, `{"` + feature + `":"number"}`, ""}
	e.repo.err = errors.New("simulated database failure mentioning " + feature)
	body := map[string]interface{}{"feature_name": feature, "metric_type": "psi", "threshold": 0.123456, "comparison": "gt"}
	for _, r := range []response{
		e.do(t, http.MethodPost, rulesPath(modelA, versionA)+"?q=zq-query-probe", tok, body),
		e.do(t, http.MethodGet, rulesPath(modelA, versionA)+"?q=zq-query-probe", tok, nil),
		e.do(t, http.MethodPatch, rulePath(modelA, versionA, newUUIDNoT()), tok, `{"threshold":0.123456}`),
		e.do(t, http.MethodDelete, rulePath(modelA, versionA, newUUIDNoT()), tok, nil),
		e.do(t, http.MethodGet, rulesPath(modelA, versionA), "garbage-token-zq", nil),
	} {
		if r.code != 500 && r.code != 401 {
			t.Fatalf("got %d", r.code)
		}
	}
	all := e.logs.String() + std.String()
	if !strings.Contains(all, "create failed: unexpected error") {
		t.Fatalf("expected a failure log line, got:\n%s", all)
	}
	for _, s := range []string{tok, "Bearer", "garbage-token-zq", feature, "0.123456", "zq-query-probe", "simulated database failure"} {
		if strings.Contains(all, s) {
			t.Fatalf("logs contain %q:\n%s", s, all)
		}
	}
}
