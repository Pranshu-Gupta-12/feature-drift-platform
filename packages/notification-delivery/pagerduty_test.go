package delivery

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

// SP-04 (unit): the routing-key rule.
func TestSP04_RoutingKeyRule(t *testing.T) {
	if !ValidateRoutingKey(synthRoutingKey) {
		t.Fatal("a 32-character key was rejected")
	}
	for name, k := range map[string]string{
		"empty": "", "31 chars": synthRoutingKey[:31], "33 chars": synthRoutingKey + "x", "129 chars": strings.Repeat("a", 129),
		"space": "synthPDkey00000000000000000 test", "tab": "synthPDkey00000000000000000\ttest",
		"newline": "synthPDkey00000000000000000\ntest", "non-ascii": "synthPDkey0000000000000000é_test"[:32],
		"nul": "synthPDkey00000000000000000\x00test", "del": "synthPDkey00000000000000000\x7ftest",
	} {
		if ValidateRoutingKey(k) {
			t.Errorf("%s accepted", name)
		}
	}
}

// SP-23 (unit): the OD-7 A events-URL rule.
func TestSP23_PagerDutyEventsURLRule(t *testing.T) {
	for _, u := range []string{DefaultPagerDutyEventsURL, "https://events.eu.pagerduty.com/v2/enqueue", "https://events.pagerduty.com:443/v2/enqueue"} {
		if err := ValidatePagerDutyEventsURL(u, false); err != nil {
			t.Errorf("%s rejected in production", u)
		}
	}
	for _, u := range []string{
		"https://evil.example.com/v2/enqueue", "http://events.pagerduty.com/v2/enqueue", "https://events.pagerduty.com:8443/v2/enqueue",
		"https://events.pagerduty.com/v2/enqueue?x=1", "https://events.pagerduty.com/v2/enqueue#f", "https://u@events.pagerduty.com/v2/enqueue",
		"https://events.pagerduty.com/v1/enqueue", "https://127.0.0.1:9443/v2/enqueue", "https://10.0.0.1/v2/enqueue", "",
	} {
		if ValidatePagerDutyEventsURL(u, false) == nil {
			t.Errorf("%q accepted in production", u)
		}
	}
	if err := ValidatePagerDutyEventsURL("https://127.0.0.1:9443/v2/enqueue", true); err != nil {
		t.Error("loopback rejected in the test environment")
	}
	for _, u := range []string{DefaultPagerDutyEventsURL, "https://10.0.0.1/v2/enqueue", "http://127.0.0.1:9443/v2/enqueue", "https://127.0.0.1:9443/other"} {
		if ValidatePagerDutyEventsURL(u, true) == nil {
			t.Errorf("%q accepted in the test environment", u)
		}
	}
}

// SP-16 (unit): the trigger body carries only the §8.2 fields.
func TestSP16_PagerDutyTriggerBody(t *testing.T) {
	b, err := PagerDutyTriggerBody(synthRoutingKey, strings.ToUpper(synthAlertID), synthNotifID, "critical")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"routing_key": synthRoutingKey, "event_action": "trigger", "dedup_key": "fddp-alert-" + synthAlertID,
		"payload": map[string]any{"summary": "FDDP drift alert. Severity: critical. Alert ID: " + synthAlertID + ".", "source": "fddp",
			"severity": "critical", "custom_details": map[string]any{"alert_id": synthAlertID, "notification_id": synthNotifID}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("body = %s", b)
	}
	if strings.Contains(string(b), "http") || len(b) > MaxPagerDutyBody {
		t.Fatal("link or oversize")
	}
	for in, out := range map[string]string{"critical": "critical", "warning": "warning", "unspecified": "warning", "info": "warning", "": "warning"} {
		if PagerDutySeverity(in) != out {
			t.Errorf("severity %q -> %q", in, PagerDutySeverity(in))
		}
	}
	for _, bad := range [][3]string{{"short", synthAlertID, synthNotifID}, {synthRoutingKey, "x", synthNotifID}, {synthRoutingKey, synthAlertID, "y"}} {
		if _, err := PagerDutyTriggerBody(bad[0], bad[1], bad[2], "warning"); err == nil {
			t.Errorf("invalid input accepted: %v", bad)
		}
	}
}

func pdReceiver(t *testing.T, status int, extra func(w http.ResponseWriter)) (*captured, *PagerDutyClient) {
	t.Helper()
	t.Setenv(EnvironmentVar, "test")
	srv, c, p := tlsReceiver(t, status, extra)
	u, _ := url.Parse(srv.URL)
	cl, err := NewPagerDutyClient(p, "https://"+u.Host+PagerDutyEventsPath)
	if err != nil {
		t.Fatal(err)
	}
	return c, cl
}

// SP-16 / SP-17 (unit): one request; documented D-P3 statuses classify as
// the generic rule; Retry-After honoured.
func TestSP17_PagerDutyClientAndClassification(t *testing.T) {
	c, cl := pdReceiver(t, 202, nil)
	if res := cl.Send(context.Background(), synthRoutingKey, synthAlertID, synthNotifID, "warning"); res.Outcome != Delivered || c.n != 1 {
		t.Fatalf("202: %+v", res)
	}
	if c.headers.Get("Content-Type") != "application/json" {
		t.Fatal("content type")
	}
	for _, tc := range []struct {
		status  int
		outcome Outcome
		code    string
	}{{400, Permanent, "http_4xx"}, {403, Permanent, "http_4xx"}, {429, Transient, "http_429"}, {500, Transient, "http_5xx"}, {502, Transient, "http_5xx"}, {301, Permanent, "http_3xx_redirect"}} {
		_, cl := pdReceiver(t, tc.status, nil)
		if res := cl.Send(context.Background(), synthRoutingKey, synthAlertID, synthNotifID, "warning"); res.Outcome != tc.outcome || res.Code != tc.code {
			t.Errorf("%d: %+v", tc.status, res)
		}
	}
	_, cl = pdReceiver(t, 429, func(w http.ResponseWriter) { w.Header().Set("Retry-After", "120") })
	if res := cl.Send(context.Background(), synthRoutingKey, synthAlertID, synthNotifID, "warning"); res.RetryAfter != 120*time.Second {
		t.Fatalf("Retry-After: %+v", res)
	}
	c, cl = pdReceiver(t, 202, nil)
	if res := cl.Send(context.Background(), "bad", synthAlertID, synthNotifID, "warning"); res.Code != "invalid_message" || c.n != 0 {
		t.Fatalf("invalid key was sent: %+v", res)
	}
}

// SP-23 (unit): the client refuses a non-loopback URL in the test
// environment and a loopback URL in production.
func TestSP23_PagerDutyClientConstruction(t *testing.T) {
	t.Setenv(EnvironmentVar, "test")
	if _, err := NewPagerDutyClient(EgressPolicy{}, DefaultPagerDutyEventsURL); err == nil {
		t.Fatal("public endpoint accepted in the test environment")
	}
	t.Setenv(EnvironmentVar, "")
	if _, err := NewPagerDutyClient(EgressPolicy{}, "https://127.0.0.1:9/v2/enqueue"); err == nil {
		t.Fatal("loopback endpoint accepted in production")
	}
	if _, err := NewPagerDutyClient(EgressPolicy{}, DefaultPagerDutyEventsURL); err != nil {
		t.Fatal("default endpoint rejected in production")
	}
}
