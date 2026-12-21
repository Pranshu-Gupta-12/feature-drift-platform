package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

// R7 / V-1…V-7 (D8): authentication and authorization failures win over
// malformed input, and no domain repository is ever called.
func TestAuthorizationPrecedesValidation(t *testing.T) {
	malformedUUID := driftPath("not-a-uuid", "x';--")
	badWindow := driftPath(modelA, versionA) + "?window=999d"
	malicious := driftPath(modelA, versionA) + "?feature_name=" + url.QueryEscape("<script>alert(1)</script>'; DROP TABLE drift_metrics;--")
	badTenant := oidcPrincipal("billing_admin")
	badTenant.TenantID = "not-a-uuid"
	cases := []struct {
		name string
		p    *authmiddleware.Principal
		path string
		want int
	}{
		{"V-1 unauthenticated + malformed UUID", nil, malformedUUID, 401},
		{"V-2 unauthenticated + invalid window", nil, badWindow, 401},
		{"V-3 unauthenticated + malicious feature_name", nil, malicious, 401},
		{"V-4 billing_admin + malformed UUID", oidcPrincipal("billing_admin"), malformedUUID, 403},
		{"V-5 API key without query:read + malformed UUID", keyPrincipal("ingest:write"), malformedUUID, 403},
		{"V-6 unknown AuthMethod + malformed UUID", &authmiddleware.Principal{TenantID: tenantA, Role: "owner", AuthMethod: "other"}, malformedUUID, 403},
		{"V-7 billing_admin + malformed tenant", badTenant, malformedUUID, 403},
		{"API key empty scopes + invalid window", keyPrincipal(), badWindow, 403},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.p)
			code, _, body := do(t, h.srv.URL, http.MethodGet, tc.path, nil)
			if code != tc.want {
				t.Fatalf("status %d (%s), want %d", code, body, tc.want)
			}
			if h.domainCalls() != 0 {
				t.Fatalf("domain repositories called %d times", h.domainCalls())
			}
		})
	}
}

func TestDrift_AuthorizedRoles(t *testing.T) {
	for _, p := range []*authmiddleware.Principal{
		oidcPrincipal("owner"), oidcPrincipal("admin"), oidcPrincipal("ml_engineer"), oidcPrincipal("viewer"),
		keyPrincipal(queryReadScope), keyPrincipal("ingest:write", queryReadScope),
	} {
		h := newHarness(t, p)
		code, _, body := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA), nil)
		if code != 200 || body != "[]\n" {
			t.Fatalf("%s/%s %v: %d %q", p.AuthMethod, p.Role, p.Scopes, code, body)
		}
	}
	for _, p := range []*authmiddleware.Principal{oidcPrincipal("billing_admin"), keyPrincipal(), keyPrincipal("ingest:write")} {
		h := newHarness(t, p)
		code, _, body := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA), nil)
		if code != 403 || body != `{"error":"forbidden"}`+"\n" || h.domainCalls() != 0 {
			t.Fatalf("%s/%s %v: %d %q calls=%d", p.AuthMethod, p.Role, p.Scopes, code, body, h.domainCalls())
		}
	}
}

// A-12: a malformed tenant identity is the inherited 500, logged without
// the value, before any domain access.
func TestDrift_MalformedTenantIs500(t *testing.T) {
	logs := captureLogs(t)
	p := oidcPrincipal("viewer")
	p.TenantID = "tenant-SECRETVALUE"
	h := newHarness(t, p)
	code, _, body := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA), nil)
	if code != 500 || body != `{"error":"internal error"}`+"\n" || h.domainCalls() != 0 {
		t.Fatalf("%d %q calls=%d", code, body, h.domainCalls())
	}
	if strings.Contains(logs.String(), "SECRETVALUE") || !strings.Contains(logs.String(), "malformed tenant") {
		t.Fatalf("log = %q", logs.String())
	}
}

// Validation failures are deterministic 400s with no domain access
// (R5, P-*, X2, X3, X8 through the HTTP layer).
func TestDrift_ValidationFailuresNeverReachDomain(t *testing.T) {
	huge := strings.Repeat("feature_name="+strings.Repeat("a", 256)+"&", 101) // ≈ 27 KB, 101 occurrences
	cases := map[string]string{
		"invalid model UUID":         driftPath("x", versionA),
		"invalid version UUID":       driftPath(modelA, "x"),
		"invalid window":             driftPath(modelA, versionA) + "?window=8d",
		"repeated window":            driftPath(modelA, versionA) + "?window=1d&window=1d",
		"bad metric":                 driftPath(modelA, versionA) + "?metric_type=PSI",
		"101 feature occurrences":    driftPath(modelA, versionA) + "?" + huge,
		"9 metric occurrences":       driftPath(modelA, versionA) + "?" + repeat("metric_type", "psi", 9),
		"257-byte feature":           driftPath(modelA, versionA) + "?feature_name=" + strings.Repeat("a", 257),
		"invalid UTF-8":              driftPath(modelA, versionA) + "?feature_name=%FF",
		"NUL":                        driftPath(modelA, versionA) + "?feature_name=%00",
		"malformed escape":           driftPath(modelA, versionA) + "?feature_name=%zz",
		"raw semicolon":              driftPath(modelA, versionA) + "?feature_name=a;b",
		"empty feature":              driftPath(modelA, versionA) + "?feature_name=",
		"encoded-key bypass attempt": driftPath(modelA, versionA) + "?" + repeat("feature%5Fname", "a", 101),
	}
	for name, path := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, oidcPrincipal("viewer"))
			code, hdr, first := do(t, h.srv.URL, http.MethodGet, path, nil)
			if code != 400 || hdr.Get("Content-Type") != "application/json" || !strings.HasPrefix(first, `{"errors":[`) {
				t.Fatalf("%d %q", code, first)
			}
			_, _, second := do(t, h.srv.URL, http.MethodGet, path, nil)
			if first != second {
				t.Fatalf("non-deterministic: %q vs %q", first, second)
			}
			if h.domainCalls() != 0 {
				t.Fatalf("domain repositories called %d times", h.domainCalls())
			}
		})
	}
}

// P-20 / X8: error messages never echo submitted values.
func TestDrift_ErrorsDoNotEchoInput(t *testing.T) {
	h := newHarness(t, oidcPrincipal("viewer"))
	_, _, body := do(t, h.srv.URL, http.MethodGet, driftPath("ZZ<b>x</b>", versionA)+"?window=%3Cscript%3E&metric_type=EVIL", nil)
	for _, s := range []string{"script", "EVIL", "<b>", "ZZ"} {
		if strings.Contains(body, s) {
			t.Fatalf("body echoes %q: %s", s, body)
		}
	}
}

// P-14 / P-15 / X1: a large query within the 1 MiB header limit reaches
// the handler (and is then rejected by the occurrence limit); a request
// beyond the limit is rejected by net/http with 431 before
// authentication.
func TestDrift_HugeQueryStrings(t *testing.T) {
	big := "?" + strings.Repeat("feature_name="+strings.Repeat("b", 250)+"&", 800) // ≈ 210 KB
	h := newHarness(t, oidcPrincipal("viewer"))
	if code, _, _ := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA)+big, nil); code != 400 {
		t.Fatalf("authorized ≈210 KB query: %d, want 400", code)
	}
	hu := newHarness(t, nil)
	if code, _, _ := do(t, hu.srv.URL, http.MethodGet, driftPath(modelA, versionA)+big, nil); code != 401 {
		t.Fatalf("unauthenticated ≈210 KB query: %d, want 401", code)
	}
	tooBig := "?foo=" + strings.Repeat("c", 2<<20)
	if code, _, _ := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA)+tooBig, nil); code != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("2 MiB query: %d, want 431", code)
	}
	if h.domainCalls() != 0 || hu.domainCalls() != 0 {
		t.Fatal("domain repositories called")
	}
}

func TestDrift_NotFoundIsUniformAndStopsBeforeMetrics(t *testing.T) {
	h := newHarness(t, oidcPrincipal("viewer"))
	h.versions.exists = false
	code, _, body := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA), nil)
	if code != 404 || body != `{"error":"model version not found"}`+"\n" {
		t.Fatalf("%d %q", code, body)
	}
	if h.metrics.callCount() != 0 {
		t.Fatal("metrics queried for an invisible version")
	}
	if got := h.versions.args; got[0] != tenantA || got[1] != modelA || got[2] != versionA {
		t.Fatalf("version check args = %v (tenant must be the principal's)", got)
	}
}

// Tenant spoofing: no request value can change the tenant passed to the
// repositories.
func TestDrift_TenantComesOnlyFromPrincipal(t *testing.T) {
	h := newHarness(t, oidcPrincipal("viewer"))
	spoof := "22222222-2222-4222-8222-222222222222"
	_, _, _ = do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA)+"?tenant_id="+spoof+"&tenant="+spoof,
		http.Header{"X-Tenant-Id": {spoof}})
	if h.versions.args[0] != tenantA || h.metrics.calls[0].tenantID != tenantA {
		t.Fatalf("tenant passed: %v / %s", h.versions.args, h.metrics.calls[0].tenantID)
	}
}

func decodeSeries(t *testing.T, body string) []map[string]any {
	t.Helper()
	var out []map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("decode %q: %v", body, err)
	}
	return out
}

// D5 / Q-3: overlapping stream and batch rows become two series; points
// carry no computed_by.
func TestDrift_StreamAndBatchAreSeparateSeries(t *testing.T) {
	h := newHarness(t, oidcPrincipal("viewer"))
	w := fixedNow.Add(-time.Hour)
	h.metrics.rows = []metricRow{
		row("age", "psi", "batch", w, 0.17, 10),
		row("age", "psi", "stream", w, 0.21, 12),
		row("age", "psi", "stream", w.Add(5*time.Minute), 0.22, 13),
	}
	code, _, body := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA), nil)
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	s := decodeSeries(t, body)
	if len(s) != 2 || s[0]["computed_by"] != "batch" || s[1]["computed_by"] != "stream" ||
		len(s[0]["points"].([]any)) != 1 || len(s[1]["points"].([]any)) != 2 {
		t.Fatalf("series = %s", body)
	}
	for _, ser := range s {
		for _, pt := range ser["points"].([]any) {
			if _, has := pt.(map[string]any)["computed_by"]; has {
				t.Fatalf("point repeats computed_by: %s", body)
			}
		}
	}
	want := `[{"model_version_id":"` + versionA + `","feature_name":"age","metric_type":"psi","computed_by":"batch","points":[{"window_start":"2026-10-07T11:00:00Z","window_end":"2026-10-07T11:05:00Z","value":0.17,"sample_count":10}]},` +
		`{"model_version_id":"` + versionA + `","feature_name":"age","metric_type":"psi","computed_by":"stream","points":[{"window_start":"2026-10-07T11:00:00Z","window_end":"2026-10-07T11:05:00Z","value":0.21,"sample_count":12},{"window_start":"2026-10-07T11:05:00Z","window_end":"2026-10-07T11:10:00Z","value":0.22,"sample_count":13}]}]` + "\n"
	if body != want {
		t.Fatalf("body =\n%s\nwant\n%s", body, want)
	}
}

// Q-9a / Q-9d (R6): exactly 10,000 rows succeed; 10,001 rows from the
// repository are rejected with no data, even though the handler asks for
// LIMIT 10,001.
func TestDrift_ResultCap(t *testing.T) {
	mk := func(n int) []metricRow {
		rows := make([]metricRow, 0, n)
		base := fixedNow.Add(-7 * 24 * time.Hour)
		for i := 0; i < n; i++ {
			f := "s1"
			if i >= 9_995 {
				f = "s2"
			}
			rows = append(rows, row(f, "psi", "stream", base.Add(time.Duration(i%9_995)*time.Minute), 0.1, 1))
		}
		return rows
	}
	h := newHarness(t, oidcPrincipal("viewer"))
	h.metrics.rows = mk(10_000)
	code, _, body := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA), nil)
	s := decodeSeries(t, body)
	if code != 200 || len(s) != 2 || len(s[0]["points"].([]any)) != 9_995 || len(s[1]["points"].([]any)) != 5 {
		t.Fatalf("10,000 rows: %d, %d series", code, len(s))
	}
	if h.metrics.calls[0].limit != 10_001 {
		t.Fatalf("limit = %d, want 10001", h.metrics.calls[0].limit)
	}

	h2 := newHarness(t, oidcPrincipal("viewer"))
	h2.metrics.rows = mk(10_001) // the 10,001st row is in the middle of s2
	code, _, body = do(t, h2.srv.URL, http.MethodGet, driftPath(modelA, versionA), nil)
	if code != 400 || body != `{"errors":[{"field":"window","message":"`+msgTooManyPoints+`"}]}`+"\n" {
		t.Fatalf("10,001 rows: %d %q", code, body)
	}
	for _, leak := range []string{`"points"`, `"feature_name"`, `"model_version_id"`, `"s1"`, `"s2"`, "0.1"} {
		if strings.Contains(body, leak) {
			t.Fatalf("partial data leaked (%q): %s", leak, body)
		}
	}
}

// Q-15 / X6: the range is [now - window, now) with now truncated to
// microseconds, in UTC.
func TestDrift_TimeRange(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+1800)
	now := time.Date(2026, 10, 7, 17, 30, 0, 999, ist) // 12:00:00.000000999Z
	h2 := newHarness(t, oidcPrincipal("viewer"))
	srvHandlers := newHandlers(h2.versions, h2.metrics, policyForTests())
	srvHandlers.now = func() time.Time { return now }
	srv := newTestServer(t, srvHandlers, oidcPrincipal("viewer"))
	for _, tc := range []struct {
		window string
		d      time.Duration
	}{{"", 24 * time.Hour}, {"?window=1h", time.Hour}, {"?window=168h", 168 * time.Hour}, {"?window=7d", 168 * time.Hour}} {
		h2.metrics.calls = nil
		if code, _, body := do(t, srv.URL, http.MethodGet, driftPath(modelA, versionA)+tc.window, nil); code != 200 {
			t.Fatalf("%s: %d %s", tc.window, code, body)
		}
		c := h2.metrics.calls[0]
		wantTo := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
		if !c.to.Equal(wantTo) || c.to.Location() != time.UTC || !c.from.Equal(wantTo.Add(-tc.d)) {
			t.Fatalf("%s: from=%v to=%v", tc.window, c.from, c.to)
		}
	}
}

// I-1 (R11): unsupported parameters do not change the query or the body.
func TestDrift_IgnoredParameters(t *testing.T) {
	h := newHarness(t, oidcPrincipal("viewer"))
	w := fixedNow.Add(-time.Hour)
	h.metrics.rows = []metricRow{row("age", "psi", "batch", w, 0.17, 10), row("age", "psi", "stream", w, 0.21, 12)}
	_, _, plain := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA), nil)
	_, _, noisy := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA)+
		"?foo=1&status=open&computed_by=batch&from=2020-01-01T00:00:00Z&to=2030-01-01T00:00:00Z&x%5B%5D=1&Window=7d&tenant_id=x", nil)
	if plain != noisy {
		t.Fatalf("ignored parameters changed the body:\n%s\n%s", plain, noisy)
	}
	a, b := h.metrics.calls[0], h.metrics.calls[1]
	if !a.from.Equal(b.from) || !a.to.Equal(b.to) || b.features != nil || b.metrics != nil {
		t.Fatalf("ignored parameters changed the query: %+v vs %+v", a, b)
	}
}

// Q-7: repeated identical requests give byte-identical bodies.
func TestDrift_DeterministicBytes(t *testing.T) {
	h := newHarness(t, oidcPrincipal("viewer"))
	w := fixedNow.Add(-time.Hour)
	h.metrics.rows = []metricRow{row("<b>x</b>", "ks", "stream", w, 1.0/3, 7), row("é", "psi", "stream", w, 0.5, 1)}
	_, _, first := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA), nil)
	for i := 0; i < 20; i++ {
		if _, _, again := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA), nil); again != first {
			t.Fatalf("request %d differs", i)
		}
	}
}

func TestDrift_DatabaseFailures(t *testing.T) {
	logs := captureLogs(t)
	h := newHarness(t, oidcPrincipal("viewer"))
	h.versions.err = errors.New("dial tcp: connection refused")
	code, _, body := do(t, h.srv.URL, http.MethodGet, driftPath(modelA, versionA), nil)
	if code != 500 || body != `{"error":"internal error"}`+"\n" || h.metrics.callCount() != 0 {
		t.Fatalf("OLTP failure: %d %q", code, body)
	}
	// OLTP succeeds, TSDB fails (incl. timeout): no partial body.
	for _, err := range []error{errors.New("tsdb down"), context.DeadlineExceeded} {
		h2 := newHarness(t, oidcPrincipal("viewer"))
		h2.metrics.rows = []metricRow{row("age", "psi", "stream", fixedNow.Add(-time.Hour), 0.1, 1)}
		h2.metrics.err = err
		code, _, body = do(t, h2.srv.URL, http.MethodGet, driftPath(modelA, versionA), nil)
		if code != 500 || body != `{"error":"internal error"}`+"\n" {
			t.Fatalf("TSDB failure %v: %d %q", err, code, body)
		}
	}
	if !strings.Contains(logs.String(), "metrics query failed") || !strings.Contains(logs.String(), "version lookup failed") {
		t.Fatalf("failures not logged: %s", logs.String())
	}
}

// R12 / DS-1…DS-6: authenticate → authorize → 501, no domain access, no
// path or tenant validation.
func TestDistribution(t *testing.T) {
	malformedTenant := keyPrincipal(queryReadScope)
	malformedTenant.TenantID = "not-a-uuid"
	cases := []struct {
		name string
		p    *authmiddleware.Principal
		path string
		want int
	}{
		{"DS-1 unauthenticated", nil, distPath(modelA, versionA, "age"), 401},
		{"DS-2 billing_admin", oidcPrincipal("billing_admin"), distPath(modelA, versionA, "age"), 403},
		{"DS-3 API key without query:read", keyPrincipal("ingest:write"), distPath(modelA, versionA, "age"), 403},
		{"DS-4 viewer, malformed path values", oidcPrincipal("viewer"), distPath("not-a-uuid", "x", "%3Cscript%3E"), 501},
		{"DS-5 query:read key, malformed tenant", malformedTenant, distPath(modelA, versionA, "age"), 501},
		{"DS-6 owner", oidcPrincipal("owner"), distPath(modelA, versionA, "age"), 501},
		{"unknown AuthMethod", &authmiddleware.Principal{TenantID: tenantA, Role: "owner", AuthMethod: "x"}, distPath(modelA, versionA, "age"), 403},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.p)
			code, _, body := do(t, h.srv.URL, http.MethodGet, tc.path, nil)
			if code != tc.want {
				t.Fatalf("%d %q, want %d", code, body, tc.want)
			}
			if tc.want == 501 && body != `{"error":"feature distribution is not implemented"}`+"\n" {
				t.Fatalf("body %q", body)
			}
			if h.domainCalls() != 0 {
				t.Fatalf("domain repositories called %d times", h.domainCalls())
			}
		})
	}
}

// B-1…B-6 (X5): no CORS anywhere; OPTIONS is 401 without credentials and
// 405 with them; HEAD mirrors GET; unknown paths get the mux 404.
func TestGatewayBoundary(t *testing.T) {
	h := newHarness(t, oidcPrincipal("viewer"))
	hu := newHarness(t, nil)
	origin := http.Header{"Origin": {"https://evil.example"}, "Access-Control-Request-Method": {"GET"}}
	for _, base := range []string{h.srv.URL, hu.srv.URL} {
		for _, m := range []string{http.MethodGet, http.MethodOptions, http.MethodHead} {
			for _, p := range []string{driftPath(modelA, versionA), distPath(modelA, versionA, "a"), "/v1/other"} {
				_, hdr, _ := do(t, base, m, p, origin)
				for k := range hdr {
					if strings.HasPrefix(strings.ToLower(k), "access-control-") {
						t.Fatalf("%s %s: CORS header %s", m, p, k)
					}
				}
			}
		}
	}
	if code, _, _ := do(t, hu.srv.URL, http.MethodOptions, driftPath(modelA, versionA), nil); code != 401 {
		t.Fatalf("B-2a unauthenticated OPTIONS: %d", code)
	}
	code, hdr, _ := do(t, h.srv.URL, http.MethodOptions, driftPath(modelA, versionA), nil)
	if code != 405 || !strings.Contains(hdr.Get("Allow"), "GET") || !strings.Contains(hdr.Get("Allow"), "HEAD") {
		t.Fatalf("B-2b authenticated OPTIONS: %d Allow=%q", code, hdr.Get("Allow"))
	}
	if code, _, body := do(t, h.srv.URL, http.MethodHead, driftPath(modelA, versionA), nil); code != 200 || body != "" {
		t.Fatalf("B-5 HEAD: %d %q", code, body)
	}
	if code, hdr, _ := do(t, h.srv.URL, http.MethodGet, "/v1/models", nil); code != 404 || strings.Contains(hdr.Get("Content-Type"), "json") {
		t.Fatalf("B-6 unknown path: %d %s", code, hdr.Get("Content-Type"))
	}
	if code, _, _ := do(t, h.srv.URL, http.MethodPost, driftPath(modelA, versionA), nil); code != 405 {
		t.Fatalf("POST: %d", code)
	}
}
