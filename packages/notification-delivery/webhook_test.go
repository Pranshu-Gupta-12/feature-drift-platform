package delivery

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type captured struct {
	mu      sync.Mutex
	headers http.Header
	body    []byte
	n       int
}

func tlsReceiver(t *testing.T, status int, extra func(w http.ResponseWriter)) (*httptest.Server, *captured, EgressPolicy) {
	t.Helper()
	c := &captured{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.headers, c.body = r.Header.Clone(), b
		c.n++
		c.mu.Unlock()
		if extra != nil {
			extra(w)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte("receiver response body that must never be logged"))
	}))
	t.Cleanup(srv.Close)
	pool := srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	return srv, c, EgressPolicy{TestOverride: true, RootCAs: pool}
}

// NS-39 / NS-40: a signed delivery carries the scope headers and a
// signature over the exact body.
func TestWebhookDeliveredAndSigned(t *testing.T) {
	srv, c, p := tlsReceiver(t, 204, nil)
	secret := []byte("whsec_test-secret")
	body := []byte(`{"notification_id":"n1","test":false}`)
	res := NewWebhookClient(p).Send(context.Background(), WebhookRequest{URL: srv.URL + "/hook", Secret: secret, Body: body,
		NotificationID: "11111111-1111-5111-8111-111111111111", EventID: "22222222-2222-5222-8222-222222222222", TraceID: "trace-1", Attempt: 3})
	if res.Outcome != Delivered || res.Code != "http_2xx" {
		t.Fatalf("result %+v", res)
	}
	h := c.headers
	if h.Get(HeaderNotificationID) != "11111111-1111-5111-8111-111111111111" || h.Get(HeaderEventID) != "22222222-2222-5222-8222-222222222222" ||
		h.Get(HeaderAttempt) != "3" || h.Get(HeaderTraceID) != "trace-1" || h.Get("User-Agent") != UserAgent ||
		h.Get("Content-Type") != "application/json" {
		t.Fatalf("headers %v", h)
	}
	if string(c.body) != string(body) || !VerifySignature(h.Get(HeaderSignature), secret, c.body, time.Now(), SignatureTolerance) {
		t.Fatal("signature does not verify over the exact body")
	}
}

// NS-40: tampered body, timestamp or secret fail verification.
func TestSignatureVerification(t *testing.T) {
	secret, body := []byte("whsec_a"), []byte(`{"a":1}`)
	now := time.Unix(1_800_000_000, 0)
	h := Sign(secret, now, body)
	if !VerifySignature(h, secret, body, now.Add(time.Minute), SignatureTolerance) {
		t.Fatal("valid signature rejected")
	}
	cases := map[string]func() bool{
		"other secret":  func() bool { return VerifySignature(h, []byte("whsec_b"), body, now, SignatureTolerance) },
		"tampered body": func() bool { return VerifySignature(h, secret, []byte(`{"a":2}`), now, SignatureTolerance) },
		"tampered t": func() bool {
			return VerifySignature(strings.Replace(h, "t=1800000000", "t=1800000001", 1), secret, body, now, SignatureTolerance)
		},
		"stale":          func() bool { return VerifySignature(h, secret, body, now.Add(6*time.Minute), SignatureTolerance) },
		"malformed":      func() bool { return VerifySignature("garbage", secret, body, now, SignatureTolerance) },
		"missing mac":    func() bool { return VerifySignature("t=1800000000", secret, body, now, SignatureTolerance) },
		"non-hex mac":    func() bool { return VerifySignature("t=1800000000,v1=zz", secret, body, now, SignatureTolerance) },
		"future too far": func() bool { return VerifySignature(h, secret, body, now.Add(-6*time.Minute), SignatureTolerance) },
	}
	for name, f := range cases {
		if f() {
			t.Errorf("%s accepted", name)
		}
	}
}

// NS-41 / NS-42: status classification, including bounded Retry-After.
func TestWebhookClassification(t *testing.T) {
	type tc struct {
		status  int
		ra      string
		outcome Outcome
		code    string
		hasRA   bool
	}
	for _, c := range []tc{
		{200, "", Delivered, "http_2xx", false}, {202, "", Delivered, "http_2xx", false},
		{408, "", Transient, "http_408", false}, {429, "120", Transient, "http_429", true},
		{429, "-5", Transient, "http_429", false}, {503, "7200", Transient, "http_5xx", true},
		{500, "", Transient, "http_5xx", false}, {502, "", Transient, "http_5xx", false},
		{400, "", Permanent, "http_4xx", false}, {401, "", Permanent, "http_4xx", false},
		{404, "", Permanent, "http_4xx", false}, {410, "", Permanent, "http_4xx", false},
	} {
		srv, _, p := tlsReceiver(t, c.status, func(w http.ResponseWriter) {
			if c.ra != "" {
				w.Header().Set("Retry-After", c.ra)
			}
		})
		res := NewWebhookClient(p).Send(context.Background(), WebhookRequest{URL: srv.URL, Secret: []byte("s"), Body: []byte(`{}`), Attempt: 1})
		if res.Outcome != c.outcome || res.Code != c.code || res.HasRetryAfter != c.hasRA {
			t.Errorf("status %d: %+v", c.status, res)
		}
		if res.HasRetryAfter && res.RetryAfter > MaxDelay {
			t.Errorf("Retry-After not bounded: %v", res.RetryAfter)
		}
	}
}

// NS-42 / NS-44: redirects are never followed and are permanent.
func TestWebhookRedirectNotFollowed(t *testing.T) {
	var followed atomic.Int64
	target := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Add(1) }))
	defer target.Close()
	srv, _, p := tlsReceiver(t, http.StatusFound, func(w http.ResponseWriter) { w.Header().Set("Location", target.URL) })
	res := NewWebhookClient(p).Send(context.Background(), WebhookRequest{URL: srv.URL, Secret: []byte("s"), Body: []byte(`{}`)})
	if res.Outcome != Permanent || res.Code != "http_3xx_redirect" || followed.Load() != 0 {
		t.Fatalf("result %+v followed=%d", res, followed.Load())
	}
}

// NS-42 / NS-76: certificate verification is enforced.
func TestWebhookTLSVerificationEnforced(t *testing.T) {
	srv, c, p := tlsReceiver(t, 200, nil)
	p.RootCAs = nil // system roots do not trust the test certificate
	res := NewWebhookClient(p).Send(context.Background(), WebhookRequest{URL: srv.URL, Secret: []byte("s"), Body: []byte(`{}`)})
	if res.Outcome != Permanent || res.Code != "tls_error" || c.n != 0 {
		t.Fatalf("result %+v received=%d", res, c.n)
	}
}

// NS-41: a timeout is transient.
func TestWebhookTimeoutTransient(t *testing.T) {
	release := make(chan struct{})
	srv, _, p := tlsReceiver(t, 200, func(http.ResponseWriter) { <-release })
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	res := NewWebhookClient(p).Send(ctx, WebhookRequest{URL: srv.URL, Secret: []byte("s"), Body: []byte(`{}`)})
	if res.Outcome != Transient || res.Code != "timeout" {
		t.Fatalf("result %+v", res)
	}
}

// NS-41: connection refused is transient.
func TestWebhookConnectErrorTransient(t *testing.T) {
	srv, _, p := tlsReceiver(t, 200, nil)
	url := srv.URL
	srv.Close()
	res := NewWebhookClient(p).Send(context.Background(), WebhookRequest{URL: url, Secret: []byte("s"), Body: []byte(`{}`)})
	if res.Outcome != Transient || res.Code != "connect_error" {
		t.Fatalf("result %+v", res)
	}
}

// NS-55: the response body is read up to 64 KiB only (an endless body
// does not keep the client reading) and never surfaces in the result.
func TestWebhookResponseBodyCapped(t *testing.T) {
	var written atomic.Int64
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		chunk := []byte(strings.Repeat("x", 32<<10))
		for i := 0; i < 4096; i++ { // up to 128 MiB
			n, err := w.Write(chunk)
			written.Add(int64(n))
			if err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	p := EgressPolicy{TestOverride: true, RootCAs: srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs}
	start := time.Now()
	res := NewWebhookClient(p).Send(context.Background(), WebhookRequest{URL: srv.URL, Secret: []byte("s"), Body: []byte(`{}`)})
	if res.Outcome != Delivered || time.Since(start) > 5*time.Second {
		t.Fatalf("result %+v after %v", res, time.Since(start))
	}
	if written.Load() >= 64<<20 {
		t.Fatalf("client kept reading: %d bytes written", written.Load())
	}
}

func TestValidTraceID(t *testing.T) {
	if !ValidTraceID("abc-123:x.y_z") || ValidTraceID("") || ValidTraceID("a b") || ValidTraceID("a\r\nb") || ValidTraceID(strings.Repeat("a", 129)) {
		t.Fatal("trace id validation")
	}
}
