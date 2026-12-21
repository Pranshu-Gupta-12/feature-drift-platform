package main

// Dispatch-worker integration tests (NS-39–NS-55, NS-62–NS-64, NS-78,
// NS-79 worker side): real PostgreSQL scratch database, httptest TLS
// receivers (NOT a real HTTPS endpoint), the smtptest responder (NOT a
// real SMTP server) and kfake (NOT a real broker).

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

// NS-39, NS-51, NS-62: webhook 2xx → delivered; the §5.4 headers; a
// signature that verifies over the exact body; no transaction open
// during the send; the trace id reaches X-FDDP-Trace-Id and the logs.
func TestNS39_WebhookDelivered(t *testing.T) {
	e := newEnv(t)
	ch, secret := e.webhookChannel("/deliver")
	d := e.dispatch(e.tenant, ch, "webhook")
	var open atomic.Int64
	open.Store(-1)
	e.rcv.mu.Lock()
	e.rcv.onReq = func() { open.Store(int64(openTxCount(e.owner))) }
	e.rcv.mu.Unlock()
	e.handle(d.record(t, 1, "trace-ns39-abc"))
	if open.Load() != 0 {
		t.Fatalf("NS-51: %d transaction(s) open during the webhook send", open.Load())
	}
	st := e.state(d.nid)
	if st.status != "delivered" || st.attempts != 1 || st.delivered == nil || st.code != "http_2xx" || st.claimed != nil {
		t.Fatalf("state: %+v", st)
	}
	reqs := e.rcv.requests()
	if len(reqs) != 1 {
		t.Fatalf("requests: %d", len(reqs))
	}
	h := reqs[0].Header
	want := map[string]string{
		"Content-Type": "application/json", "User-Agent": delivery.UserAgent, delivery.HeaderNotificationID: d.nid,
		delivery.HeaderEventID: d.alertEvent, delivery.HeaderAttempt: "1", delivery.HeaderTraceID: "trace-ns39-abc",
	}
	for k, v := range want {
		if h.Get(k) != v {
			t.Errorf("header %s = %q, want %q", k, h.Get(k), v)
		}
	}
	if !delivery.VerifySignature(h.Get(delivery.HeaderSignature), []byte(secret), reqs[0].Body, time.Now(), delivery.SignatureTolerance) {
		t.Fatal("signature does not verify over the exact body")
	}
	var body map[string]any
	if err := json.Unmarshal(reqs[0].Body, &body); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for k := range body {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	wantKeys := []string{"alert_id", "alert_rule_id", "consecutive_breach_count", "event_id", "feature_name", "metric_type", "model_id",
		"model_version_id", "notification_id", "observed_value", "occurred_at", "schema_version", "severity", "status", "test", "threshold"}
	if strings.Join(keys, ",") != strings.Join(wantKeys, ",") {
		t.Fatalf("body keys %v", keys)
	}
	if body["test"] != false || body["notification_id"] != d.nid || body["schema_version"] != float64(1) || body["event_id"] != d.alertEvent {
		t.Fatalf("body: %s", reqs[0].Body)
	}
	l := e.logs.lines("notification_delivered")
	if len(l) != 1 || l[0]["trace_id"] != "trace-ns39-abc" || l[0]["result_code"] != "http_2xx" {
		t.Fatalf("NS-62/64 log: %v", l)
	}
}

// NS-41: webhook 408, 429, 5xx, timeout → pending, attempts + 1, the §9
// delay (bounded Retry-After), a new outbox row with attempt + 1.
func TestNS41_WebhookTransientRetry(t *testing.T) {
	e := newEnv(t)
	cases := []struct {
		name   string
		status int
		delay  time.Duration
		hdr    http.Header
		code   string
		wantD  time.Duration
	}{
		{"408", 408, 0, nil, "http_408", 30 * time.Second},
		{"500", 500, 0, nil, "http_5xx", 30 * time.Second},
		{"503 retry-after", 503, 0, http.Header{"Retry-After": {"120"}}, "http_5xx", 120 * time.Second},
		{"429 retry-after capped", 429, 0, http.Header{"Retry-After": {"999999"}}, "http_429", time.Hour},
		{"429 bad retry-after", 429, 0, http.Header{"Retry-After": {"-5"}}, "http_429", 30 * time.Second},
		{"timeout", 200, 5 * time.Second, nil, "timeout", 30 * time.Second},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e.rcv.set(c.status, c.delay, c.hdr)
			ch, _ := e.webhookChannel("/t")
			d := e.dispatch(e.tenant, ch, "webhook")
			before := time.Now()
			e.handle(d.record(t, 1, ""))
			st := e.state(d.nid)
			if st.status != "pending" || st.attempts != 1 || st.code != c.code || st.next == nil {
				t.Fatalf("state: %+v\n%s", st, e.logs.String())
			}
			if got := st.next.Sub(before); got < c.wantD-2*time.Second || got > c.wantD+4*time.Second {
				t.Fatalf("delay %v, want ≈ %v", got, c.wantD)
			}
			var at time.Time
			var attempt int
			var eid string
			if err := e.owner.QueryRow(context.Background(), `SELECT attempt_number, available_at, event_id::text FROM notification_outbox
				WHERE notification_id = $1::uuid`, d.nid).Scan(&attempt, &at, &eid); err != nil {
				t.Fatal(err)
			}
			if attempt != 2 || !at.Equal(*st.next) || eid != delivery.DispatchEventID(d.nid, 2) {
				t.Fatalf("retry outbox row: attempt=%d at=%v", attempt, at)
			}
			if !e.logs.has("notification_retry_scheduled") {
				t.Fatal("retry not logged")
			}
		})
	}
	// Full jitter (unit): the delay after attempt n is within [0, min(1h, 30s·2^(n−1))].
	for n := 1; n <= 7; n++ {
		ceil := min(time.Hour, 30*time.Second<<(n-1))
		for i := 0; i < 50; i++ {
			if d := delivery.RetryDelay(n, 0, false, nil); d < 0 || d > ceil {
				t.Fatalf("attempt %d delay %v exceeds %v", n, d, ceil)
			}
		}
	}
}

// NS-42: other 4xx, 3xx, TLS failure → failed_permanent; no retry.
// NS-44: redirects are not followed.
func TestNS42_NS44_WebhookPermanent(t *testing.T) {
	e := newEnv(t)
	target := newReceiver(t)
	for _, c := range []struct {
		status int
		hdr    http.Header
		code   string
	}{
		{400, nil, "http_4xx"}, {404, nil, "http_4xx"}, {410, nil, "http_4xx"},
		{302, http.Header{"Location": {target.srv.URL + "/elsewhere"}}, "http_3xx_redirect"},
		{307, http.Header{"Location": {target.srv.URL + "/elsewhere"}}, "http_3xx_redirect"},
	} {
		e.rcv.set(c.status, 0, c.hdr)
		ch, _ := e.webhookChannel("/p")
		d := e.dispatch(e.tenant, ch, "webhook")
		e.handle(d.record(t, 1, ""))
		if st := e.state(d.nid); st.status != "failed_permanent" || st.code != c.code || st.attempts != 1 || e.outboxRows(d.nid) != 0 {
			t.Fatalf("%d: %+v", c.status, st)
		}
	}
	if len(target.requests()) != 0 {
		t.Fatal("NS-44: a redirect was followed")
	}
	// TLS verification failure: a receiver whose certificate is not trusted.
	untrusted := newReceiver(t)
	// httptest servers share one built-in certificate: give this one its
	// own, untrusted, certificate.
	untrusted.srv.Close()
	untrusted = newReceiverWithCert(t)
	ch, _ := e.channel(e.tenant, "webhook", untrusted.srv.URL+"/tls", true, false)
	d := e.dispatch(e.tenant, ch, "webhook")
	e.handle(d.record(t, 1, ""))
	if st := e.state(d.nid); st.status != "failed_permanent" || st.code != "tls_error" {
		t.Fatalf("TLS failure: %+v", st)
	}
	if len(untrusted.requests()) != 0 {
		t.Fatal("request reached an untrusted TLS endpoint")
	}
	if !e.logs.has("notification_failed_permanent") {
		t.Fatal("permanent failure not logged")
	}
}

// NS-44: a hostname that passed URL validation but resolves to a blocked
// address at connect time is refused (rebinding), with the production
// policy (no test override).
func TestNS44_RebindingBlockedAtConnect(t *testing.T) {
	e := newEnv(t)
	port, _ := strconv.Atoi(e.rcv.port())
	p := delivery.EgressPolicy{AllowedPorts: map[int]bool{port: true}, RootCAs: e.rcv.pool, Resolver: fakeDNS(t, [4]byte{127, 0, 0, 1})}
	u := "https://rebind.example.com:" + e.rcv.port() + "/hook"
	if _, err := p.ValidateURL(u); err != nil {
		t.Fatalf("URL must pass creation-time validation: %v", err)
	}
	e.w.webhook = delivery.NewWebhookClient(p)
	ch, _ := e.channel(e.tenant, "webhook", u, true, false)
	d := e.dispatch(e.tenant, ch, "webhook")
	e.handle(d.record(t, 1, ""))
	if st := e.state(d.nid); st.status != "failed_permanent" || st.code != "egress_blocked" {
		t.Fatalf("state: %+v", st)
	}
	if len(e.rcv.requests()) != 0 {
		t.Fatal("the blocked address was reached")
	}
	// The metadata address and private ranges are refused at connect too.
	for _, ip := range [][4]byte{{169, 254, 169, 254}, {10, 0, 0, 1}, {192, 168, 1, 1}} {
		p.Resolver = fakeDNS(t, ip)
		res := delivery.NewWebhookClient(p).Send(context.Background(), delivery.WebhookRequest{URL: u, Secret: []byte("s"), Body: []byte("{}"),
			NotificationID: d.nid, EventID: d.alertEvent, Attempt: 1})
		if res.Code != "egress_blocked" {
			t.Fatalf("%v: %s", ip, res.Code)
		}
	}
}

// NS-43: attempt 8 fails transiently → dead_lettered,
// notification_dead_lettered logged.
func TestNS43_DeadLetter(t *testing.T) {
	e := newEnv(t)
	e.rcv.set(503, 0, nil)
	ch, _ := e.webhookChannel("/dl")
	d := e.dispatch(e.tenant, ch, "webhook")
	mustExec(t, e.owner, `UPDATE notification_dispatches SET attempts = 7 WHERE id = $1::uuid`, d.nid)
	e.handle(d.record(t, 8, ""))
	st := e.state(d.nid)
	if st.status != "dead_lettered" || st.attempts != 8 || e.outboxRows(d.nid) != 0 {
		t.Fatalf("state: %+v outbox=%d", st, e.outboxRows(d.nid))
	}
	if l := e.logs.lines("notification_dead_lettered"); len(l) != 1 || l[0]["notification_id"] != d.nid {
		t.Fatal("dead-letter not logged")
	}
}

// Full retry chain: attempts 1..8 driven through the outbox rows the
// worker writes, ending dead_lettered after exactly 8 sends.
func TestRetryChainEightAttempts(t *testing.T) {
	e := newEnv(t)
	e.rcv.set(500, 0, nil)
	ch, _ := e.webhookChannel("/chain")
	d := e.dispatch(e.tenant, ch, "webhook")
	for n := 1; n <= 8; n++ {
		e.handle(d.record(t, n, ""))
	}
	reqs := e.rcv.requests()
	if len(reqs) != 8 || e.state(d.nid).status != "dead_lettered" || e.outboxRows(d.nid) != 7 {
		t.Fatalf("sends=%d state=%+v outbox=%d", len(reqs), e.state(d.nid), e.outboxRows(d.nid))
	}
	for i, r := range reqs {
		if r.Header.Get(delivery.HeaderAttempt) != strconv.Itoa(i+1) || r.Header.Get(delivery.HeaderNotificationID) != d.nid {
			t.Fatal("attempt header or idempotency key wrong")
		}
	}
}

// NS-45, NS-51 (email), NS-77: email accept → delivered; one recipient,
// fixed subject, deterministic Message-ID, plain text; no transaction open
// during the send; tenant text never reaches headers.
func TestNS45_NS77_EmailDelivered(t *testing.T) {
	e := newEnv(t)
	ch, _ := e.channel(e.tenant, "email", "oncall@example.com", true, false)
	d := e.dispatch(e.tenant, ch, "email")
	// Tenant-derived text with CR/LF and header-looking content.
	mustExec(t, e.owner, `UPDATE notification_dispatches SET alert_snapshot = alert_snapshot || jsonb_build_object('feature_name', E'age\r\nBcc: victim@example.com\r\nSubject: pwned')
		WHERE id = $1::uuid`, d.nid)
	var open atomic.Int64
	open.Store(-1)
	e.smtp.OnData(func() { open.Store(int64(openTxCount(e.owner))) })
	e.handle(d.record(t, 1, ""))
	if open.Load() != 0 {
		t.Fatalf("NS-51: %d transaction(s) open during the SMTP send", open.Load())
	}
	if st := e.state(d.nid); st.status != "delivered" || st.code != "smtp_2xx" {
		t.Fatalf("state: %+v", st)
	}
	msgs := e.smtp.Messages()
	if len(msgs) != 1 || len(msgs[0].To) != 1 || msgs[0].To[0] != "oncall@example.com" || !msgs[0].TLS {
		t.Fatalf("messages: %+v", msgs)
	}
	head, body, _ := strings.Cut(msgs[0].Data, "\r\n\r\n")
	if !strings.Contains(head, "Subject: [FDDP] Critical drift alert "+d.alert+"\r\n") ||
		!strings.Contains(head, "Message-ID: <"+d.nid+"@fddp.example>\r\n") ||
		!strings.Contains(head, "Content-Type: text/plain; charset=utf-8\r\n") || !strings.Contains(head, "Auto-Submitted: auto-generated\r\n") {
		t.Fatalf("headers:\n%s", head)
	}
	if strings.Contains(head, "Bcc") || strings.Contains(head, "pwned") || strings.Count(head, "Subject:") != 1 || strings.Contains(head, "victim") {
		t.Fatal("NS-77: tenant text reached the headers")
	}
	if !strings.Contains(body, "Notification: "+d.nid) || strings.Contains(body, "\r\nBcc: victim") {
		t.Fatalf("body must carry the fields with control characters stripped:\n%s", body)
	}
	// Redelivery after a recorded success: no second message.
	e.handle(d.record(t, 1, ""))
	if len(e.smtp.Messages()) != 1 {
		t.Fatal("duplicate send")
	}
}

// NS-46: SMTP 4xx → transient; SMTP 5xx → permanent.
func TestNS46_SMTPClassification(t *testing.T) {
	e := newEnv(t)
	for _, c := range []struct {
		stage, reply, status, code string
	}{
		{"RCPT", "451 4.3.0 try later", "pending", "smtp_4xx"},
		{"MAIL", "421 4.7.0 busy", "pending", "smtp_4xx"},
		{"DATA", "452 4.3.1 full", "pending", "smtp_4xx"},
		{"RCPT", "550 5.1.1 no such user", "failed_permanent", "smtp_5xx"},
		{"DATA", "554 5.6.0 rejected", "failed_permanent", "smtp_5xx"},
	} {
		e.smtp.SetReply("MAIL", "")
		e.smtp.SetReply("RCPT", "")
		e.smtp.SetReply("DATA", "")
		e.smtp.SetReply(c.stage, c.reply)
		ch, _ := e.channel(e.tenant, "email", "x@example.com", true, false)
		d := e.dispatch(e.tenant, ch, "email")
		e.handle(d.record(t, 1, ""))
		if st := e.state(d.nid); st.status != c.status || st.code != c.code {
			t.Fatalf("%s %s: %+v", c.stage, c.reply, st)
		}
		wantOutbox := 0
		if c.status == "pending" {
			wantOutbox = 1
		}
		if e.outboxRows(d.nid) != wantOutbox {
			t.Fatalf("%s: outbox rows %d", c.reply, e.outboxRows(d.nid))
		}
	}
}

// NS-47 (kfake): a duplicate or stale attempt_number → no send; offsets
// committed.
func TestNS47_DuplicateAndStaleNoSendOffsetCommitted(t *testing.T) {
	e := newEnv(t)
	ch, _ := e.webhookChannel("/dup")
	d := e.dispatch(e.tenant, ch, "webhook")
	k := newKafka(t)
	rec := d.record(t, 1, "")
	// A stale attempt first (attempt 3 while attempt 1 is expected), then
	// attempt 1 twice (a relay re-publish).
	stale := d.record(t, 3, "")
	k.produce(t, &kgo.Record{Key: stale.Key, Value: stale.Value})
	k.produce(t, &kgo.Record{Key: rec.Key, Value: rec.Value}, &kgo.Record{Key: rec.Key, Value: rec.Value})
	r := k.startWorker(t, e.w)
	waitFor(t, "all committed", func() bool { return k.allCommitted(t) })
	_ = r.stop(t)
	if len(e.rcv.requests()) != 1 || e.state(d.nid).status != "delivered" {
		t.Fatalf("sends=%d state=%+v", len(e.rcv.requests()), e.state(d.nid))
	}
	noops := e.logs.lines("dispatch_noop")
	reasons := map[any]int{}
	for _, l := range noops {
		reasons[l["reason"]]++
	}
	if reasons["final"] != 1 || reasons["stale_attempt"] != 1 {
		t.Fatalf("no-op reasons: %v", reasons)
	}
}

// NS-48: rows already delivered, failed_permanent or dead_lettered → no
// send.
func TestNS48_FinalRowsNoSend(t *testing.T) {
	e := newEnv(t)
	for _, st := range []string{"delivered", "failed_permanent", "dead_lettered"} {
		ch, _ := e.webhookChannel("/final")
		d := e.dispatch(e.tenant, ch, "webhook")
		mustExec(t, e.owner, `UPDATE notification_dispatches SET status = $2 WHERE id = $1::uuid`, d.nid, st)
		e.handle(d.record(t, 1, ""))
		if got := e.state(d.nid); got.status != st || got.attempts != 0 {
			t.Fatalf("%s changed: %+v", st, got)
		}
	}
	if len(e.rcv.requests()) != 0 {
		t.Fatal("a final row was sent")
	}
}

// NS-49: a live claim held elsewhere → no concurrent send; when the holder
// records, the event is a stale no-op.
func TestNS49_LiveClaimNoConcurrentSend(t *testing.T) {
	e := newEnv(t)
	ch, _ := e.webhookChannel("/claim")
	d := e.dispatch(e.tenant, ch, "webhook")
	mustExec(t, e.owner, `UPDATE notification_dispatches SET status = 'in_flight', claimed_until = now() + interval '1 minute' WHERE id = $1::uuid`, d.nid)
	done := make(chan error, 1)
	go func() { done <- e.w.handle(context.Background(), d.record(t, 1, "")) }()
	time.Sleep(400 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("the record was completed while another worker holds a live claim")
	default:
	}
	if len(e.rcv.requests()) != 0 {
		t.Fatal("NS-49: concurrent send")
	}
	// The holder records its delivery.
	mustExec(t, e.owner, `UPDATE notification_dispatches SET status = 'delivered', attempts = 1, claimed_until = NULL, delivered_at = now() WHERE id = $1::uuid`, d.nid)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("not re-evaluated after the holder recorded")
	}
	if len(e.rcv.requests()) != 0 || !e.logs.has("dispatch_claim_wait") {
		t.Fatal("sent after the holder recorded, or the wait was not logged")
	}
}

// NS-50: crash between send and Tx B → at most one re-send after the claim
// expires, with the same idempotency key (webhook) / Message-ID (email).
func TestNS50_CrashBetweenSendAndRecord(t *testing.T) {
	for _, typ := range []string{"webhook", "email"} {
		t.Run(typ, func(t *testing.T) {
			e := newEnv(t)
			var ch string
			if typ == "webhook" {
				ch, _ = e.webhookChannel("/crash")
			} else {
				ch, _ = e.channel(e.tenant, "email", "crash@example.com", true, false)
			}
			d := e.dispatch(e.tenant, ch, typ)
			e.w.afterSend = func(*dispatchEvent, delivery.Result) error { return errors.New("simulated crash") }
			if err := e.w.handle(context.Background(), d.record(t, 1, "")); !errors.Is(err, errStopping) {
				t.Fatalf("crash: %v", err)
			}
			if st := e.state(d.nid); st.status != "in_flight" || st.claimed == nil {
				t.Fatalf("after crash: %+v", st)
			}
			// A second worker receives the redelivered record while the claim
			// is live: it waits, then re-sends exactly once after expiry.
			e.w.afterSend = nil
			done := make(chan error, 1)
			go func() { done <- e.w.handle(context.Background(), d.record(t, 1, "")) }()
			time.Sleep(300 * time.Millisecond)
			sends := func() int {
				if typ == "webhook" {
					return len(e.rcv.requests())
				}
				return len(e.smtp.Messages())
			}
			if sends() != 1 {
				t.Fatal("re-sent before the claim expired")
			}
			mustExec(t, e.owner, `UPDATE notification_dispatches SET claimed_until = now() - interval '1 second' WHERE id = $1::uuid`, d.nid)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if sends() != 2 || e.state(d.nid).status != "delivered" {
				t.Fatalf("sends=%d state=%+v", sends(), e.state(d.nid))
			}
			e.handle(d.record(t, 1, ""))
			if sends() != 2 {
				t.Fatal("more than one re-send")
			}
			if typ == "webhook" {
				r := e.rcv.requests()
				if r[0].Header.Get(delivery.HeaderNotificationID) != r[1].Header.Get(delivery.HeaderNotificationID) {
					t.Fatal("idempotency key changed")
				}
			} else {
				m := e.smtp.Messages()
				id := "Message-ID: <" + d.nid + "@fddp.example>"
				if !strings.Contains(m[0].Data, id) || !strings.Contains(m[1].Data, id) {
					t.Fatal("Message-ID changed")
				}
			}
		})
	}
}

// NS-52: a database outage in Tx A or Tx B → retried; no quarantine;
// correct after recovery.
func TestNS52_DatabaseOutage(t *testing.T) {
	e := newEnv(t)
	px := newPGProxy(t)
	e.w.pool = px.pool(t)
	ch, _ := e.webhookChannel("/outage")
	// Tx A outage.
	d := e.dispatch(e.tenant, ch, "webhook")
	px.down()
	done := make(chan error, 1)
	go func() { done <- e.w.handle(context.Background(), d.record(t, 1, "")) }()
	waitFor(t, "claim retries", func() bool { return len(e.logs.lines("transient_failure")) >= 3 })
	px.up()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if st := e.state(d.nid); st.status != "delivered" || len(e.rcv.requests()) != 1 {
		t.Fatalf("after Tx A outage: %+v sends=%d", st, len(e.rcv.requests()))
	}
	// Tx B outage: the database goes away right after the send.
	d2 := e.dispatch(e.tenant, ch, "webhook")
	e.w.afterSend = func(*dispatchEvent, delivery.Result) error {
		px.down()
		go func() { time.Sleep(300 * time.Millisecond); px.up() }()
		return nil
	}
	e.handle(d2.record(t, 1, ""))
	if st := e.state(d2.nid); st.status != "delivered" || len(e.rcv.requests()) != 2 {
		t.Fatalf("after Tx B outage: %+v sends=%d", st, len(e.rcv.requests()))
	}
	if count(t, e.owner, `SELECT count(*) FROM notification_quarantine WHERE tenant_id = $1`, e.tenant) != 0 {
		t.Fatal("an outage quarantined a record")
	}
	stages := map[any]bool{}
	for _, l := range e.logs.lines("transient_failure") {
		stages[l["stage"]] = true
	}
	if !stages["claim"] || !stages["record"] {
		t.Fatalf("stages retried: %v", stages)
	}
}

// NS-53: the dispatch row is read with app.tenant_id from the event; a row
// not visible in that context → quarantined unknown_dispatch, no send.
// Malformed events are quarantined before the offset commit.
func TestNS53_TenantContextAndQuarantine(t *testing.T) {
	e := newEnv(t)
	ch, _ := e.webhookChannel("/tenant")
	d := e.dispatch(e.tenant, ch, "webhook")
	other := e.newTenant()
	forged := d
	forged.tenant = other // the event claims another tenant
	e.handle(forged.record(t, 1, ""))
	if len(e.rcv.requests()) != 0 || e.state(d.nid).status != "pending" {
		t.Fatal("a row of another tenant was processed")
	}
	if n := count(t, e.owner, `SELECT count(*) FROM notification_quarantine WHERE source = 'worker' AND reason = 'unknown_dispatch' AND tenant_id = $1`, other); n != 1 {
		t.Fatalf("unknown_dispatch quarantine rows: %d", n)
	}
	// Malformed records.
	bad := []*kgo.Record{
		{Topic: DispatchTopic, Offset: 101, Value: []byte("\xff garbage")},
		func() *kgo.Record { r := d.record(t, 9, ""); r.Offset = 102; return r }(),
	}
	mangled := d
	mangled.nid = uuid4() // event id no longer UUIDv5(notification, attempt)
	r := mangled.record(t, 1, "")
	r.Offset = 104
	bad = append(bad, r)
	for _, rec := range bad {
		e.handle(rec)
	}
	if n := count(t, e.owner, `SELECT count(*) FROM notification_quarantine WHERE source = 'worker' AND topic = $1 AND kafka_offset IN (101, 102, 104)`, DispatchTopic); n != 3 {
		t.Fatalf("malformed records quarantined: %d", n)
	}
	if len(e.rcv.requests()) != 0 || !e.logs.has("notification_quarantined") {
		t.Fatal("malformed record sent or not logged")
	}
}

// NS-54, NS-55: worker logs contain none of the §8.4 forbidden items; the
// webhook response body is never logged.
func TestNS54_NS55_WorkerLogScan(t *testing.T) {
	e := newEnv(t)
	plantedBody := "planted-response-body-" + randHex(6)
	e.rcv.mu.Lock()
	e.rcv.body = []byte(plantedBody + strings.Repeat("x", 100<<10))
	e.rcv.mu.Unlock()
	path := "/planted-path-" + randHex(4)
	ch, secret := e.webhookChannel(path)
	d := e.dispatch(e.tenant, ch, "webhook")
	e.handle(d.record(t, 1, "trace-scan"))
	e.rcv.set(500, 0, nil)
	d2 := e.dispatch(e.tenant, ch, "webhook")
	e.handle(d2.record(t, 1, "trace-scan"))
	recipient := "planted.person." + randHex(3) + "@planted-domain.example"
	ech, _ := e.channel(e.tenant, "email", recipient, true, false)
	d3 := e.dispatch(e.tenant, ech, "email")
	e.handle(d3.record(t, 1, ""))
	e.smtp.SetReply("RCPT", "550 5.1.1 no such user")
	d4 := e.dispatch(e.tenant, ech, "email")
	e.handle(d4.record(t, 1, ""))
	// Secret failure path.
	mustExec(t, e.owner, `UPDATE notification_channels SET secret_key_id = 'kX' WHERE id = $1::uuid`, ch)
	d5 := e.dispatch(e.tenant, ch, "webhook")
	e.handle(d5.record(t, 1, ""))
	logs := e.logs.String()
	_, pw := appCreds()
	for name, v := range map[string]string{
		"secret": secret, "secret body": strings.TrimPrefix(secret, "whsec_"), "url path": "planted-path", "receiver host": "127.0.0.1",
		"scheme": "https://", "recipient": recipient, "recipient local": "planted.person", "recipient domain": "planted-domain",
		"masked recipient": delivery.MaskEmail(recipient), "response body": plantedBody, "feature (payload)": plantedFeature,
		"db password": pw,
	} {
		if v != "" && strings.Contains(logs, v) {
			t.Errorf("forbidden item %q in worker logs", name)
		}
	}
	if !e.logs.has("notification_secret_error") || !e.logs.has("notification_delivered") || !e.logs.has("notification_retry_scheduled") ||
		!e.logs.has("notification_failed_permanent") {
		t.Fatal("NS-64: outcome log events missing")
	}
}

// NS-78: ciphertext moved to another channel's or tenant's row fails to
// decrypt (AAD); an unknown key id fails closed (secret_unavailable, no
// send).
func TestNS78_SecretFailClosed(t *testing.T) {
	e := newEnv(t)
	chA, _ := e.webhookChannel("/a")
	chB, _ := e.webhookChannel("/b")
	// Move A's ciphertext onto B (same tenant, other channel).
	mustExec(t, e.owner, `UPDATE notification_channels b SET secret_ciphertext = a.secret_ciphertext FROM notification_channels a
		WHERE a.id = $1::uuid AND b.id = $2::uuid`, chA, chB)
	d := e.dispatch(e.tenant, chB, "webhook")
	e.handle(d.record(t, 1, ""))
	if st := e.state(d.nid); st.status != "failed_permanent" || st.code != "secret_unavailable" {
		t.Fatalf("moved ciphertext: %+v", st)
	}
	// Another tenant's ciphertext.
	other := e.newTenant()
	chO, _ := e.channel(other, "webhook", e.rcv.srv.URL+"/o", true, false)
	chC, _ := e.webhookChannel("/c")
	mustExec(t, e.owner, `UPDATE notification_channels c SET secret_ciphertext = o.secret_ciphertext FROM notification_channels o
		WHERE o.id = $1::uuid AND c.id = $2::uuid`, chO, chC)
	d2 := e.dispatch(e.tenant, chC, "webhook")
	e.handle(d2.record(t, 1, ""))
	if st := e.state(d2.nid); st.code != "secret_unavailable" {
		t.Fatalf("cross-tenant ciphertext: %+v", st)
	}
	// Unknown key id.
	chD, _ := e.webhookChannel("/d")
	mustExec(t, e.owner, `UPDATE notification_channels SET secret_key_id = 'retired-key' WHERE id = $1::uuid`, chD)
	d3 := e.dispatch(e.tenant, chD, "webhook")
	e.handle(d3.record(t, 1, ""))
	if st := e.state(d3.nid); st.code != "secret_unavailable" {
		t.Fatalf("unknown key id: %+v", st)
	}
	if len(e.rcv.requests()) != 0 {
		t.Fatal("sent without a usable secret")
	}
	if len(e.logs.lines("notification_secret_error")) != 3 {
		t.Fatal("notification_secret_error not logged for each failure")
	}
}

// NS-79 (worker): the claim-time re-check prevents a send to a channel
// disabled (or unverified) after routing.
func TestNS79_WorkerRecheck(t *testing.T) {
	e := newEnv(t)
	ch, _ := e.webhookChannel("/dis")
	d := e.dispatch(e.tenant, ch, "webhook")
	mustExec(t, e.owner, `UPDATE notification_channels SET disabled_at = now() WHERE id = $1::uuid`, ch)
	e.handle(d.record(t, 1, ""))
	if st := e.state(d.nid); st.status != "failed_permanent" || st.code != "channel_disabled" {
		t.Fatalf("disabled: %+v", st)
	}
	ch2, _ := e.webhookChannel("/unv")
	d2 := e.dispatch(e.tenant, ch2, "webhook")
	mustExec(t, e.owner, `UPDATE notification_channels SET verified = false WHERE id = $1::uuid`, ch2)
	e.handle(d2.record(t, 1, ""))
	if st := e.state(d2.nid); st.status != "failed_permanent" || st.code != "channel_unverified" {
		t.Fatalf("unverified: %+v", st)
	}
	if len(e.rcv.requests()) != 0 {
		t.Fatal("sent to a disabled or unverified channel")
	}
}

// D-3 (unit): the live-claim wait doubles from the first wait, is capped,
// and never sleeps past the claim's expiry.
func TestD3_NextClaimWaitSchedule(t *testing.T) {
	var got []time.Duration
	prev := time.Duration(0)
	for i := 0; i < 8; i++ {
		prev = nextClaimWait(prev, time.Second, 15*time.Second, time.Hour)
		got = append(got, prev)
	}
	want := []time.Duration{1, 2, 4, 8, 15, 15, 15, 15}
	for i := range want {
		if got[i] != want[i]*time.Second {
			t.Fatalf("schedule %v", got)
		}
	}
	if d := nextClaimWait(8*time.Second, time.Second, 15*time.Second, 3*time.Second); d != 3*time.Second+claimExpirySlack {
		t.Fatalf("wait past expiry: %v", d)
	}
	if d := nextClaimWait(0, time.Second, 15*time.Second, 0); d != claimExpirySlack {
		t.Fatalf("expired claim wait: %v", d)
	}
}

// D-3 / NS-49 / NS-50: waits back off, are capped, end at the claim's
// expiry (one re-send, no concurrent send) and are few.
func TestD3_LiveClaimWaitIsBoundedAndBacksOff(t *testing.T) {
	e := newEnv(t)
	ch, _ := e.webhookChannel("/bounded")
	d := e.dispatch(e.tenant, ch, "webhook")
	mustExec(t, e.owner, `UPDATE notification_dispatches SET status = 'in_flight', claimed_until = now() + interval '1500 milliseconds' WHERE id = $1::uuid`, d.nid)
	var sleeps []time.Duration
	e.w.sleep = func(ctx context.Context, dur time.Duration) error {
		sleeps = append(sleeps, dur)
		return sleepCtx(ctx, dur)
	}
	start := time.Now()
	e.handle(d.record(t, 1, ""))
	elapsed := time.Since(start)
	if len(e.rcv.requests()) != 1 || e.state(d.nid).status != "delivered" {
		t.Fatal("not delivered exactly once after the claim expired")
	}
	if elapsed < 1400*time.Millisecond {
		t.Fatalf("sent before the claim expired (%v)", elapsed)
	}
	if len(sleeps) > 14 {
		t.Fatalf("aggressive polling: %d re-evaluations for a 1.5 s claim (%v)", len(sleeps), sleeps)
	}
	for i, s := range sleeps {
		if s > e.w.claimPollMax || (i > 0 && s < sleeps[i-1] && i != len(sleeps)-1) {
			t.Fatalf("wait schedule not backing off within the cap: %v", sleeps)
		}
	}
	if l := e.logs.lines("dispatch_claim_wait"); len(l) != 1 {
		t.Fatalf("dispatch_claim_wait logged %d times", len(l))
	}
}

// D-3: a claim no compliant worker could set (expiry beyond the maximum
// claim TTL) is quarantined, not waited on indefinitely nor sent.
func TestD3_ClaimAnomalyQuarantined(t *testing.T) {
	e := newEnv(t)
	ch, _ := e.webhookChannel("/anomaly")
	d := e.dispatch(e.tenant, ch, "webhook")
	mustExec(t, e.owner, `UPDATE notification_dispatches SET status = 'in_flight', claimed_until = now() + interval '1 day' WHERE id = $1::uuid`, d.nid)
	done := make(chan error, 1)
	go func() { done <- e.w.handle(context.Background(), d.record(t, 1, "")) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("waited on an anomalous claim")
	}
	if len(e.rcv.requests()) != 0 || e.state(d.nid).status != "in_flight" {
		t.Fatal("anomalous claim was sent or altered")
	}
	if n := count(t, e.owner, `SELECT count(*) FROM notification_quarantine WHERE source = 'worker' AND reason = 'claim_anomaly' AND tenant_id = $1`, e.tenant); n != 1 ||
		!e.logs.has("dispatch_claim_anomaly") {
		t.Fatalf("claim anomaly not quarantined and logged (%d)", n)
	}
}
