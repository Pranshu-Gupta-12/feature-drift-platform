package delivery

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func loopbackSlackURL(t *testing.T, srvURL string) string {
	t.Helper()
	u, err := url.Parse(srvURL)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf(synthLoopbackURL, u.Port())
}

// SP-02 (production-mode validator, pure function): every invalid case is
// refused with a fixed reason; the documented form is accepted.
func TestSP02_SlackURLValidatorProduction(t *testing.T) {
	if err := ValidateSlackURL(synthSlackURL); err != nil {
		t.Fatalf("documented form rejected: %v", err)
	}
	if err := ValidateSlackURL("https://HOOKS.slack.com:443" + synthSlackPath); err != nil {
		t.Fatalf("explicit 443 / host case rejected: %v", err)
	}
	long := "https://hooks.slack.com/services/T/B/" + strings.Repeat("a", 2100)
	cases := map[string]string{
		"wrong host":        "https://hooks.example.com" + synthSlackPath,
		"lookalike host":    "https://hooks.slack.com.evil.example" + synthSlackPath,
		"http":              "http://hooks.slack.com" + synthSlackPath,
		"port 8443":         "https://hooks.slack.com:8443" + synthSlackPath,
		"userinfo":          "https://u:p@hooks.slack.com" + synthSlackPath,
		"query":             synthSlackURL + "?x=1",
		"empty query":       synthSlackURL + "?",
		"fragment":          synthSlackURL + "#f",
		"ipv4 literal":      "https://203.0.114.10" + synthSlackPath,
		"ipv6 literal":      "https://[2606:4700::1]" + synthSlackPath,
		"loopback literal":  "https://127.0.0.1" + synthSlackPath,
		"path outside":      "https://hooks.slack.com/api/T/B/x",
		"path too short":    "https://hooks.slack.com/services/T/B",
		"path too long":     "https://hooks.slack.com/services/T/B/x/y",
		"path traversal":    "https://hooks.slack.com/services/T/../x",
		"encoded path":      "https://hooks.slack.com/services/T/B/a%2Fb",
		"more than 2048":    long,
		"space":             "https://hooks.slack.com/services/T/B/a b",
		"non-ascii":         "https://hooks.slack.com/services/T/B/é",
		"empty":             "",
		"no scheme":         "hooks.slack.com" + synthSlackPath,
		"no-services root":  "https://hooks.slack.com/TXXXXX/BXXXXX/XXXXXXXXXX",
		"trailing dot host": "https://hooks.slack.com." + synthSlackPath,
	}
	for name, raw := range cases {
		err := ValidateSlackURL(raw)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(err.Error(), "TSYNTH") || strings.Contains(err.Error(), "synthetictoken") {
			t.Errorf("%s: the error text contains the URL", name)
		}
	}
}

// The test override relaxes exactly host (loopback IP literal) and port.
func TestSlackURLTestOverride(t *testing.T) {
	p := EgressPolicy{TestOverride: true}
	if _, err := p.ValidateSlackURL("https://127.0.0.1:9443" + synthSlackPath); err != nil {
		t.Fatalf("loopback rejected under override: %v", err)
	}
	if _, err := p.ValidateSlackURL("https://[::1]:9443" + synthSlackPath); err != nil {
		t.Fatalf("::1 rejected under override: %v", err)
	}
	for name, raw := range map[string]string{
		"private literal": "https://10.0.0.5:9443" + synthSlackPath,
		"http loopback":   "http://127.0.0.1:9443" + synthSlackPath,
		"query":           "https://127.0.0.1:9443" + synthSlackPath + "?a=b",
		"userinfo":        "https://u@127.0.0.1:9443" + synthSlackPath,
		"path":            "https://127.0.0.1:9443/hook",
		"other host":      "https://hooks.example.com" + synthSlackPath,
	} {
		if _, err := p.ValidateSlackURL(raw); err == nil {
			t.Errorf("%s: accepted under override", name)
		}
	}
}

// SP-15 (unit): templates, escaping, length cap.
func TestSP15_SlackTextAndEscaping(t *testing.T) {
	got := SlackDeliveryText("critical", strings.ToUpper(synthAlertID), synthNotifID)
	want := "FDDP drift alert. Severity: critical. Alert ID: " + synthAlertID + ". Notification ID: " + synthNotifID + "."
	if got != want {
		t.Fatalf("delivery text = %q, want %q", got, want)
	}
	if s := SlackDeliveryText("<!channel>&", "not-a-uuid", "x"); s != "FDDP drift alert. Severity: unspecified. Alert ID: unknown. Notification ID: unknown." {
		t.Fatalf("hostile values were not neutralised: %q", s)
	}
	if e := SlackEscape(`<@U123> & <!here> <https://x|y> &amp;`); e != `&lt;@U123&gt; &amp; &lt;!here&gt; &lt;https://x|y&gt; &amp;amp;` {
		t.Fatalf("escape = %q", e)
	}
	for _, s := range []string{SlackVerificationText, SlackDeliveryText("warning", synthAlertID, synthNotifID)} {
		if strings.Contains(s, "http://") || strings.Contains(s, "https://") || len(s) > MaxSlackTextLength {
			t.Fatalf("template has a link or is too long: %q", s)
		}
	}
}

func slackReceiver(t *testing.T, status int, extra func(w http.ResponseWriter)) (string, *captured, *SlackClient) {
	t.Helper()
	t.Setenv(EnvironmentVar, "test")
	srv, c, p := tlsReceiver(t, status, extra)
	return loopbackSlackURL(t, srv.URL), c, NewSlackClient(p)
}

// SP-15 / SP-06 content: exactly one request whose body is {"text": <text>}.
func TestSlackClientSendsOnlyText(t *testing.T) {
	u, c, cl := slackReceiver(t, 200, nil)
	text := SlackDeliveryText("warning", synthAlertID, synthNotifID)
	res := cl.Send(context.Background(), u, text)
	if res.Outcome != Delivered || res.Code != "http_2xx" {
		t.Fatalf("got %+v", res)
	}
	var body map[string]any
	if err := json.Unmarshal(c.body, &body); err != nil || len(body) != 1 || body["text"] != text {
		t.Fatalf("body = %s", c.body)
	}
	if c.headers.Get("Content-Type") != "application/json" || c.n != 1 {
		t.Fatalf("headers %v, requests %d", c.headers, c.n)
	}
	if strings.Contains(string(c.body), "http") {
		t.Fatal("body contains a link")
	}
	if res := cl.Send(context.Background(), u, strings.Repeat("a", MaxSlackTextLength+1)); res.Outcome != Permanent || res.Code != "invalid_message" {
		t.Fatalf("over-long text: %+v", res)
	}
	if c.n != 1 {
		t.Fatal("an over-long text was sent")
	}
}

// SP-17 (unit, Slack): the classification table (generic rule; D-S2 adds
// no refinement) and Retry-After (SP-18 unit part).
func TestSP17_SlackClassification(t *testing.T) {
	for _, tc := range []struct {
		status  int
		outcome Outcome
		code    string
	}{
		{200, Delivered, "http_2xx"}, {204, Delivered, "http_2xx"},
		{400, Permanent, "http_4xx"}, {403, Permanent, "http_4xx"}, {404, Permanent, "http_4xx"}, {410, Permanent, "http_4xx"},
		{408, Transient, "http_408"}, {429, Transient, "http_429"}, {500, Transient, "http_5xx"}, {503, Transient, "http_5xx"},
		{302, Permanent, "http_3xx_redirect"}, {418, Permanent, "http_4xx"},
	} {
		u, _, cl := slackReceiver(t, tc.status, func(w http.ResponseWriter) {
			if tc.status == 302 {
				w.Header().Set("Location", "https://example.com/")
			}
		})
		if res := cl.Send(context.Background(), u, "x"); res.Outcome != tc.outcome || res.Code != tc.code {
			t.Errorf("%d: got %+v, want %v %s", tc.status, res, tc.outcome, tc.code)
		}
	}
	u, _, cl := slackReceiver(t, 429, func(w http.ResponseWriter) { w.Header().Set("Retry-After", "120") })
	if res := cl.Send(context.Background(), u, "x"); !res.HasRetryAfter || res.RetryAfter != 120*time.Second {
		t.Fatalf("Retry-After not honoured: %+v", res)
	}
	u, _, cl = slackReceiver(t, 429, func(w http.ResponseWriter) { w.Header().Set("Retry-After", "86400") })
	if res := cl.Send(context.Background(), u, "x"); res.RetryAfter != MaxDelay {
		t.Fatalf("Retry-After not capped: %+v", res)
	}
}

// SP-22 (unit): a 3xx is not followed; an unknown CA is tls_error.
func TestSP22_SlackTransportFailures(t *testing.T) {
	u, c, cl := slackReceiver(t, 307, func(w http.ResponseWriter) { w.Header().Set("Location", "https://example.com/") })
	if res := cl.Send(context.Background(), u, "x"); res.Code != "http_3xx_redirect" || c.n != 1 {
		t.Fatalf("redirect: %+v (%d requests)", res, c.n)
	}
	t.Setenv(EnvironmentVar, "test")
	srv, _, _ := tlsReceiver(t, 200, nil)
	untrusted := NewSlackClient(EgressPolicy{TestOverride: true}) // system roots only
	if res := untrusted.Send(context.Background(), loopbackSlackURL(t, srv.URL), "x"); res.Outcome != Permanent || res.Code != "tls_error" {
		t.Fatalf("unknown CA: %+v", res)
	}
}

// SP-22 (outside the test environment): a DNS answer resolving
// hooks.slack.com to a private or loopback address is egress_blocked and
// no connection is made.
func TestSP22_SlackRebindingBlockedOutsideTestEnv(t *testing.T) {
	t.Setenv(EnvironmentVar, "")
	for _, ip := range [][4]byte{{10, 1, 2, 3}, {127, 0, 0, 1}, {169, 254, 169, 254}} {
		_, _, before := ProviderDialCounts()
		cl := NewSlackClient(EgressPolicy{Resolver: fakeDNS(t, ip)})
		res := cl.Send(context.Background(), synthSlackURL, "x")
		if res.Outcome != Permanent || res.Code != "egress_blocked" {
			t.Fatalf("%v: got %+v", ip, res)
		}
		if _, _, after := ProviderDialCounts(); after <= before {
			t.Fatalf("%v: the refusal was not counted", ip)
		}
	}
}

// SP-39: the provider address rule called directly (no connection).
func TestSP39_ProviderLockAddressRule(t *testing.T) {
	for _, a := range []string{"127.0.0.1", "127.9.9.9", "::1", "::ffff:127.0.0.1"} {
		if !ProviderAddressAllowed(netip.MustParseAddr(a), 9999, true) {
			t.Errorf("test env refused loopback %s", a)
		}
	}
	for _, a := range []string{"10.0.0.1", "192.168.1.1", "172.16.0.1", "100.64.0.1", "169.254.169.254", "52.0.0.1", "35.167.69.145", "2606:4700::1"} {
		if ProviderAddressAllowed(netip.MustParseAddr(a), 443, true) {
			t.Errorf("test env allowed %s", a)
		}
	}
	if !ProviderAddressAllowed(netip.MustParseAddr("35.167.69.145"), 443, false) {
		t.Error("production refused a public address on 443")
	}
	for _, c := range []struct {
		a    string
		port int
	}{{"35.167.69.145", 8443}, {"127.0.0.1", 443}, {"10.0.0.1", 443}} {
		if ProviderAddressAllowed(netip.MustParseAddr(c.a), c.port, false) {
			t.Errorf("production allowed %s:%d", c.a, c.port)
		}
	}
}

// SP-39: in the test environment a provider client resolving a public
// address refuses before connecting; loopback still works.
func TestSP39_ProviderLockRefusesPublicInTestEnv(t *testing.T) {
	t.Setenv(EnvironmentVar, "test")
	lb, nonLB, refused := ProviderDialCounts()
	cl := NewSlackClient(EgressPolicy{TestOverride: true, Resolver: fakeDNS(t, [4]byte{35, 167, 69, 145})})
	if res := cl.Send(context.Background(), synthSlackURL, "x"); res.Code != "egress_blocked" {
		t.Fatalf("public address in test env: %+v", res)
	}
	lb2, nonLB2, refused2 := ProviderDialCounts()
	if nonLB2 != nonLB || refused2 <= refused || lb2 != lb {
		t.Fatalf("counts %d/%d/%d -> %d/%d/%d", lb, nonLB, refused, lb2, nonLB2, refused2)
	}
	u, c, okc := slackReceiver(t, 200, nil)
	if res := okc.Send(context.Background(), u, "x"); res.Outcome != Delivered || c.n != 1 {
		t.Fatalf("loopback: %+v", res)
	}
	if l, _, _ := ProviderDialCounts(); l <= lb2 {
		t.Fatal("loopback dial not counted")
	}
	_ = strconv.Itoa
}
