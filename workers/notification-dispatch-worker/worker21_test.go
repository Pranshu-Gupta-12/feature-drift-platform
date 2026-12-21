package main

// Task 21 dispatch-worker tests (SP-15–SP-24, SP-39). Real disposable
// PostgreSQL; httptest TLS servers on 127.0.0.1 as the Slack and PagerDuty
// CONTRACT receivers (they emulate FDDP's reading of the documentation in
// ADR-0011; they are not Slack or PagerDuty). FDDP_ENVIRONMENT=test for
// every client (TestMain), so the provider lock is active.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	delivery "github.com/feature-drift-platform/packages/notification-delivery"
	eventsv1 "github.com/feature-drift-platform/workers/notification-dispatch-worker/gen/eventsv1"
)

// Sentinels seeded into every non-permitted field (SP-15/SP-16).
const (
	sentinelFeature = "sentinel_feature_7c41"
	sentinelMetric  = "sentinel_metric_7c41"
	sentinelRule    = "sentinel_rule_7c41"
	sentinelValue   = 0.734159
	sentinelThresh  = 0.271828
)

var sentinels = []string{sentinelFeature, sentinelMetric, sentinelRule, "0.734159", "0.271828", "consecutive", "threshold", "observed", "psi"}

type env21 struct {
	*env20
	slackRcv *receiver
	pdRcv    *receiver
}

func newEnv21(t *testing.T) *env21 {
	t.Helper()
	e := &env21{env20: newEnv(t), slackRcv: newReceiver(t), pdRcv: newReceiver(t)}
	e.pdRcv.set(http.StatusAccepted, 0, nil)
	eg, err := delivery.NewEgressPolicy("", true)
	if err != nil {
		t.Fatal(err)
	}
	pool := e.slackRcv.pool
	pool.AddCert(e.pdRcv.srv.Certificate())
	eg.RootCAs = pool
	pd, err := delivery.NewPagerDutyClient(eg, "https://127.0.0.1:"+e.pdRcv.port()+delivery.PagerDutyEventsPath)
	if err != nil {
		t.Fatal(err)
	}
	w := *e.w
	w.slack, w.pagerduty = delivery.NewSlackClient(eg), pd
	e.w = &w
	return e
}

// providerChannel inserts a verified slack or pagerduty channel whose
// sealed credential is cred (sealed for sealFor's binding when given).
func (e *env21) providerChannel(typ, cred string, sealFor string) string {
	e.t.Helper()
	id := uuid4()
	binding := id
	if sealFor != "" {
		binding = sealFor
	}
	ct, kid, err := e.keys.Seal(e.tenant, binding, []byte(cred))
	if err != nil {
		e.t.Fatal(err)
	}
	cfg := `{}`
	if typ == "slack" {
		cfg = `{"url_host":"127.0.0.1"}`
	}
	mustExec(e.t, e.owner, `INSERT INTO notification_channels (id, tenant_id, type, config, verified, secret_ciphertext, secret_key_id)
		VALUES ($1::uuid, $2::uuid, $3, $4::jsonb, true, $5, $6)`, id, e.tenant, typ, cfg, ct, kid)
	return id
}

func (e *env21) slackURL() string { return e.slackRcv.srv.URL + synthSlackPath }

// sentinelDispatch inserts an alert whose rule carries sentinels, and a
// pending dispatch whose snapshot carries sentinels in every field except
// the permitted ones.
func (e *env21) sentinelDispatch(channel, typ string) dispatchRow {
	e.t.Helper()
	alert, rule := uuid4(), uuid4()
	mustExec(e.t, e.owner, `INSERT INTO alert_rules (id, model_version_id, tenant_id, feature_name, metric_type, threshold, comparison, enabled)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, 'psi', $5, 'gt', true)`, rule, e.ver, e.tenant, sentinelFeature, sentinelThresh)
	mustExec(e.t, e.owner, `INSERT INTO alerts (id, alert_rule_id, tenant_id, severity, status, last_observed_value, threshold_at_trigger)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'critical', 'new', $4, $5)`, alert, rule, e.tenant, sentinelValue, sentinelThresh)
	d := dispatchRow{alertEvent: uuid4(), alert: alert, channel: channel, typ: typ, tenant: e.tenant}
	d.nid = delivery.NotificationID(d.alertEvent, channel)
	snap, _ := json.Marshal(map[string]any{"event_id": d.alertEvent, "alert_id": alert, "alert_rule_id": rule, "model_id": uuid4(),
		"model_version_id": e.ver, "feature_name": sentinelFeature, "metric_type": sentinelMetric, "threshold": sentinelThresh,
		"observed_value": sentinelValue, "consecutive_breach_count": 7413, "severity": "critical", "status": "new",
		"occurred_at": "2026-10-07T12:05:00Z", "rule_name": sentinelRule})
	mustExec(e.t, e.owner, `INSERT INTO notification_dispatches (id, tenant_id, alert_id, alert_event_id, notification_channel_id, channel_type, alert_snapshot)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6, $7::jsonb)`, d.nid, e.tenant, alert, d.alertEvent, channel, typ, snap)
	return d
}

func providerRecord(t *testing.T, d dispatchRow, attempt int) *kgo.Record {
	t.Helper()
	ct := eventsv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK
	if d.typ == "pagerduty" {
		ct = eventsv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_PAGERDUTY
	}
	ev := &eventsv1.NotificationDispatchEvent{
		Metadata:       &eventsv1.EventMetadata{EventId: delivery.DispatchEventID(d.nid, attempt), TenantId: d.tenant, OccurredAt: timestamppb.Now()},
		NotificationId: d.nid, AlertId: d.alert, NotificationChannelId: d.channel, ChannelType: ct, AttemptNumber: int32(attempt),
	}
	b, err := proto.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	return &kgo.Record{Topic: DispatchTopic, Offset: int64(attempt), Key: delivery.DispatchRecordKey(d.tenant, d.channel), Value: b}
}

func assertNoSentinels(t *testing.T, r received) {
	t.Helper()
	all := string(r.Body)
	for k, vs := range r.Header {
		all += k + ":" + strings.Join(vs, ",")
	}
	for _, s := range sentinels {
		if strings.Contains(all, s) {
			t.Fatalf("sentinel %q leaked into the request", s)
		}
	}
	if strings.Contains(string(r.Body), "http://") || strings.Contains(string(r.Body), "https://") {
		t.Fatal("the body contains a link")
	}
}

// SP-15: Slack delivery content.
func TestSP15_SlackDeliveryContent(t *testing.T) {
	e := newEnv21(t)
	ch := e.providerChannel("slack", e.slackURL(), "")
	d := e.sentinelDispatch(ch, "slack")
	e.handle(providerRecord(t, d, 1))
	reqs := e.slackRcv.requests()
	if len(reqs) != 1 || e.state(d.nid).status != "delivered" {
		t.Fatalf("%d requests, state %+v", len(reqs), e.state(d.nid))
	}
	var body map[string]any
	if err := json.Unmarshal(reqs[0].Body, &body); err != nil || len(body) != 1 {
		t.Fatalf("body = %s", reqs[0].Body)
	}
	want := "FDDP drift alert. Severity: critical. Alert ID: " + d.alert + ". Notification ID: " + d.nid + "."
	if body["text"] != want || len(body["text"].(string)) > delivery.MaxSlackTextLength {
		t.Fatalf("text = %q, want %q", body["text"], want)
	}
	assertNoSentinels(t, reqs[0])
	if len(e.pdRcv.requests()) != 0 {
		t.Fatal("PagerDuty was contacted for a Slack dispatch")
	}
}

// SP-16: PagerDuty delivery content.
func TestSP16_PagerDutyDeliveryContent(t *testing.T) {
	e := newEnv21(t)
	ch := e.providerChannel("pagerduty", synthRoutingKey, "")
	d := e.sentinelDispatch(ch, "pagerduty")
	e.handle(providerRecord(t, d, 1))
	reqs := e.pdRcv.requests()
	if len(reqs) != 1 || e.state(d.nid).status != "delivered" {
		t.Fatalf("%d requests, state %+v", len(reqs), e.state(d.nid))
	}
	var got map[string]any
	if err := json.Unmarshal(reqs[0].Body, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"routing_key": synthRoutingKey, "event_action": "trigger", "dedup_key": "fddp-alert-" + d.alert,
		"payload": map[string]any{"summary": "FDDP drift alert. Severity: critical. Alert ID: " + d.alert + ".", "source": "fddp",
			"severity": "critical", "custom_details": map[string]any{"alert_id": d.alert, "notification_id": d.nid}}}
	if !reflect.DeepEqual(got, want) || len(reqs[0].Body) > delivery.MaxPagerDutyBody {
		t.Fatalf("body = %s", reqs[0].Body)
	}
	assertNoSentinels(t, reqs[0])
	if len(e.slackRcv.requests()) != 0 {
		t.Fatal("Slack was contacted for a PagerDuty dispatch")
	}
}

// SP-17: the classification table, end to end through Tx B.
func TestSP17_ClassificationRecorded(t *testing.T) {
	for _, tc := range []struct {
		typ    string
		status int
		state  string
		code   string
	}{
		{"slack", 200, "delivered", "http_2xx"}, {"slack", 400, "failed_permanent", "http_4xx"}, {"slack", 404, "failed_permanent", "http_4xx"},
		{"slack", 410, "failed_permanent", "http_4xx"}, {"slack", 429, "pending", "http_429"}, {"slack", 500, "pending", "http_5xx"},
		{"slack", 408, "pending", "http_408"}, {"slack", 302, "failed_permanent", "http_3xx_redirect"},
		{"pagerduty", 202, "delivered", "http_2xx"}, {"pagerduty", 400, "failed_permanent", "http_4xx"}, {"pagerduty", 429, "pending", "http_429"},
		{"pagerduty", 502, "pending", "http_5xx"}, {"pagerduty", 403, "failed_permanent", "http_4xx"},
	} {
		e := newEnv21(t)
		rc, cred := e.slackRcv, e.slackURL()
		if tc.typ == "pagerduty" {
			rc, cred = e.pdRcv, synthRoutingKey
		}
		var hdr http.Header
		if tc.status == 302 {
			hdr = http.Header{"Location": {"https://example.com/"}}
		}
		rc.set(tc.status, 0, hdr)
		d := e.sentinelDispatch(e.providerChannel(tc.typ, cred, ""), tc.typ)
		e.handle(providerRecord(t, d, 1))
		st := e.state(d.nid)
		if st.status != tc.state || st.code != tc.code || len(rc.requests()) != 1 {
			t.Errorf("%s %d: %+v (%d requests)", tc.typ, tc.status, st, len(rc.requests()))
		}
		if tc.state == "pending" && e.outboxRows(d.nid) != 1 {
			t.Errorf("%s %d: no attempt-2 outbox row", tc.typ, tc.status)
		}
	}
}

// SP-18: 429 with Retry-After: 120 → next_attempt_at at least 120 s after
// the attempt; over 1 hour → capped at 1 hour.
func TestSP18_RetryAfter(t *testing.T) {
	for _, tc := range []struct {
		typ, ra  string
		min, max time.Duration
	}{{"slack", "120", 120 * time.Second, 125 * time.Second}, {"pagerduty", "120", 120 * time.Second, 125 * time.Second},
		{"slack", "86400", time.Hour - 5*time.Second, time.Hour + 5*time.Second}} {
		e := newEnv21(t)
		e.w.rnd = func(int64) int64 { return 0 } // jitter 0: the delay is the Retry-After
		rc, cred := e.slackRcv, e.slackURL()
		if tc.typ == "pagerduty" {
			rc, cred = e.pdRcv, synthRoutingKey
		}
		rc.set(http.StatusTooManyRequests, 0, http.Header{"Retry-After": {tc.ra}})
		d := e.sentinelDispatch(e.providerChannel(tc.typ, cred, ""), tc.typ)
		before := time.Now()
		e.handle(providerRecord(t, d, 1))
		st := e.state(d.nid)
		if st.status != "pending" || st.next == nil {
			t.Fatalf("%+v", st)
		}
		if delay := st.next.Sub(before); delay < tc.min || delay > tc.max {
			t.Fatalf("%s Retry-After %s: next attempt in %s", tc.typ, tc.ra, delay)
		}
	}
}

// SP-19: a transient result on attempt 8 → dead_lettered, exactly one
// notification_dead_lettered log event.
func TestSP19_DeadLetter(t *testing.T) {
	for _, typ := range []string{"slack", "pagerduty"} {
		e := newEnv21(t)
		rc, cred := e.slackRcv, e.slackURL()
		if typ == "pagerduty" {
			rc, cred = e.pdRcv, synthRoutingKey
		}
		rc.set(http.StatusServiceUnavailable, 0, nil)
		d := e.sentinelDispatch(e.providerChannel(typ, cred, ""), typ)
		mustExec(t, e.owner, `UPDATE notification_dispatches SET attempts = 7 WHERE id = $1::uuid`, d.nid)
		e.handle(providerRecord(t, d, 8))
		if st := e.state(d.nid); st.status != "dead_lettered" || st.attempts != 8 {
			t.Fatalf("%s: %+v", typ, st)
		}
		if n := len(e.logs.lines("notification_dead_lettered")); n != 1 {
			t.Fatalf("%s: %d dead-letter events", typ, n)
		}
		if e.outboxRows(d.nid) != 0 {
			t.Fatalf("%s: a retry was scheduled after attempt 8", typ)
		}
	}
}

// SP-20: crash between the send and Tx B → one re-send after the claim
// expires; identical dedup_key (PagerDuty) / notification id (Slack);
// never concurrent.
func TestSP20_CrashResend(t *testing.T) {
	for _, typ := range []string{"slack", "pagerduty"} {
		t.Run(typ, func(t *testing.T) {
			e := newEnv21(t)
			rc, cred := e.slackRcv, e.slackURL()
			if typ == "pagerduty" {
				rc, cred = e.pdRcv, synthRoutingKey
			}
			d := e.sentinelDispatch(e.providerChannel(typ, cred, ""), typ)
			e.w.afterSend = func(*dispatchEvent, delivery.Result) error { return errors.New("simulated crash") }
			if err := e.w.handle(context.Background(), providerRecord(t, d, 1)); !errors.Is(err, errStopping) {
				t.Fatalf("crash: %v", err)
			}
			e.w.afterSend = nil
			done := make(chan error, 1)
			go func() { done <- e.w.handle(context.Background(), providerRecord(t, d, 1)) }()
			time.Sleep(300 * time.Millisecond)
			if len(rc.requests()) != 1 {
				t.Fatal("re-sent while the claim was live")
			}
			mustExec(t, e.owner, `UPDATE notification_dispatches SET claimed_until = now() - interval '1 second' WHERE id = $1::uuid`, d.nid)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			reqs := rc.requests()
			if len(reqs) != 2 || e.state(d.nid).status != "delivered" {
				t.Fatalf("%d requests, %+v", len(reqs), e.state(d.nid))
			}
			if string(reqs[0].Body) != string(reqs[1].Body) {
				t.Fatal("the re-send differs from the first send")
			}
			key := d.nid
			if typ == "pagerduty" {
				key = `"dedup_key":"fddp-alert-` + d.alert + `"`
			}
			if !strings.Contains(string(reqs[1].Body), key) {
				t.Fatal("the idempotency key changed")
			}
			e.handle(providerRecord(t, d, 1))
			if len(rc.requests()) != 2 {
				t.Fatal("more than one re-send")
			}
		})
	}
}

// SP-21 (and SP-14 worker side): a credential that cannot be decrypted →
// failed_permanent secret_unavailable, 0 requests.
func TestSP21_SecretUnavailable(t *testing.T) {
	for _, typ := range []string{"slack", "pagerduty"} {
		e := newEnv21(t)
		cred := e.slackURL()
		if typ == "pagerduty" {
			cred = synthRoutingKey
		}
		ch := e.providerChannel(typ, cred, uuid4()) // sealed for another channel's binding
		d := e.sentinelDispatch(ch, typ)
		e.handle(providerRecord(t, d, 1))
		if st := e.state(d.nid); st.status != "failed_permanent" || st.code != "secret_unavailable" || st.attempts != 0 {
			t.Fatalf("%s: %+v", typ, st)
		}
		if len(e.slackRcv.requests())+len(e.pdRcv.requests()) != 0 || !e.logs.has("notification_secret_error") {
			t.Fatalf("%s: sent without the credential, or no secret-error event", typ)
		}
	}
}

// SP-22: transport failures are permanent with no request beyond the
// first: a 3xx is not followed (above, SP-17); an unknown certificate
// authority gives tls_error. (DNS answers resolving to private or loopback
// addresses outside the test environment: delivery unit test
// TestSP22_SlackRebindingBlockedOutsideTestEnv.)
func TestSP22_UnknownCA(t *testing.T) {
	e := newEnv21(t)
	untrusted := newReceiverWithCert(t)
	ch := e.providerChannel("slack", untrusted.srv.URL+synthSlackPath, "")
	d := e.sentinelDispatch(ch, "slack")
	e.handle(providerRecord(t, d, 1))
	if st := e.state(d.nid); st.status != "failed_permanent" || st.code != "tls_error" {
		t.Fatalf("%+v", st)
	}
}

// pagerduty_not_configured: in the test environment with no
// PAGERDUTY_EVENTS_URL, PagerDuty delivery fails closed without sending.
func TestPagerDutyNotConfiguredFailsClosed(t *testing.T) {
	e := newEnv21(t)
	e.w.pagerduty = nil
	d := e.sentinelDispatch(e.providerChannel("pagerduty", synthRoutingKey, ""), "pagerduty")
	e.handle(providerRecord(t, d, 1))
	if st := e.state(d.nid); st.status != "failed_permanent" || st.code != "pagerduty_not_configured" || len(e.pdRcv.requests()) != 0 {
		t.Fatalf("%+v", st)
	}
}

// SP-23: worker configuration fails, naming the variable, for a
// PAGERDUTY_EVENTS_URL outside OD-7 A.
func TestSP23_PagerDutyEventsURLConfig(t *testing.T) {
	for _, tc := range []struct {
		env, url string
		ok       bool
	}{
		{"test", "https://127.0.0.1:9443/v2/enqueue", true},
		{"test", "", true}, // disabled in the test environment
		{"test", delivery.DefaultPagerDutyEventsURL, false},
		{"test", "https://10.0.0.1/v2/enqueue", false},
		{"", "", true}, // production default
		{"", "https://events.eu.pagerduty.com/v2/enqueue", true},
		{"", "https://evil.example.com/v2/enqueue", false},
		{"", "https://127.0.0.1:9443/v2/enqueue", false},
		{"production", "https://10.1.2.3/v2/enqueue", false},
	} {
		validWorkerEnv(t)
		t.Setenv("FDDP_ENVIRONMENT", tc.env)
		t.Setenv("PAGERDUTY_EVENTS_URL", tc.url)
		c, err := loadConfig()
		named := err != nil && strings.Contains(err.Error(), "PAGERDUTY_EVENTS_URL")
		if tc.ok && err != nil {
			t.Errorf("env=%q url=%q rejected: %v", tc.env, tc.url, err)
		}
		if !tc.ok && !named {
			t.Errorf("env=%q url=%q accepted or not named: %v", tc.env, tc.url, err)
		}
		if tc.ok && tc.env == "" && tc.url == "" && c.PagerDutyEventsURL != delivery.DefaultPagerDutyEventsURL {
			t.Errorf("production default = %q", c.PagerDutyEventsURL)
		}
		if err != nil && strings.Contains(err.Error(), "evil.example.com") {
			t.Error("the error echoes the URL")
		}
	}
	t.Setenv("FDDP_ENVIRONMENT", "test")
}

// SP-24 (worker side): 0 credential, URL path, key or body text in the
// captured logs or in last_result_code / last_error.
func TestSP24_NoSecretsInLogsOrRows(t *testing.T) {
	e := newEnv21(t)
	e.slackRcv.set(http.StatusInternalServerError, 0, nil)
	e.pdRcv.set(http.StatusBadRequest, 0, nil)
	ds := e.sentinelDispatch(e.providerChannel("slack", e.slackURL(), ""), "slack")
	dp := e.sentinelDispatch(e.providerChannel("pagerduty", synthRoutingKey, ""), "pagerduty")
	e.handle(providerRecord(t, ds, 1))
	e.handle(providerRecord(t, dp, 1))
	logs := e.logs.String()
	for _, s := range []string{synthSlackPath, "synthetictokenvalue0003", synthRoutingKey, "FDDP drift alert", "127.0.0.1:" + e.slackRcv.port(), "dedup_key"} {
		if strings.Contains(logs, s) {
			t.Fatalf("logs contain %q", s)
		}
	}
	rows, _ := e.owner.Query(context.Background(), `SELECT coalesce(last_result_code, '') FROM notification_dispatches WHERE tenant_id = $1::uuid
		UNION ALL SELECT coalesce(last_error, '') FROM notification_outbox WHERE tenant_id = $1::uuid`, e.tenant)
	defer rows.Close()
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		if strings.Contains(s, "services") || strings.Contains(s, "synth") || strings.Contains(s, "http") && !strings.HasPrefix(s, "http_") {
			t.Fatalf("stored error text %q", s)
		}
	}
}

// SP-39 (static): no Slack URL or routing-key literal in this module's
// tests outside the synthetic-credentials helper; SP-39 (run): in this
// process the provider clients attempted 0 connections to non-loopback
// addresses.
func TestSP39_ProviderIsolation(t *testing.T) {
	files, _ := filepath.Glob("*_test.go")
	slackRE := regexp.MustCompile(`hooks\.slack\.com/services/[A-Z0-9]{9,}/[A-Z0-9]{9,}/[A-Za-z0-9]{20,}`)
	keyRE := regexp.MustCompile(`"synthPD[!-~]{25}"`)
	for _, f := range files {
		if f == "provider_testcreds_test.go" {
			continue
		}
		b, _ := os.ReadFile(f)
		if slackRE.Match(b) || keyRE.Match(b) {
			t.Errorf("%s contains a credential literal", f)
		}
	}
	if _, nonLoopback, _ := delivery.ProviderDialCounts(); nonLoopback != 0 {
		t.Fatalf("%d provider connections to non-loopback addresses", nonLoopback)
	}
}
