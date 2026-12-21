package delivery

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Webhook header names (approved scope §5.4).
const (
	HeaderNotificationID = "X-FDDP-Notification-Id"
	HeaderEventID        = "X-FDDP-Event-Id"
	HeaderAttempt        = "X-FDDP-Delivery-Attempt"
	HeaderTraceID        = "X-FDDP-Trace-Id"
	HeaderSignature      = "X-FDDP-Signature"
	UserAgent            = "FDDP-Notifications/1"
	// SignatureTolerance is the timestamp tolerance advised to receivers.
	SignatureTolerance = 5 * time.Minute
)

// Sign returns the X-FDDP-Signature value:
// t=<unix seconds>,v1=<hex HMAC-SHA-256(secret, t + "." + body)>.
func Sign(secret []byte, ts time.Time, body []byte) string {
	t := strconv.FormatInt(ts.Unix(), 10)
	return "t=" + t + ",v1=" + hex.EncodeToString(mac(secret, t, body))
}

func mac(secret []byte, t string, body []byte) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(t))
	m.Write([]byte("."))
	m.Write(body)
	return m.Sum(nil)
}

// VerifySignature checks a header produced by Sign: the MAC must match in
// constant time and the timestamp must be within tolerance of now.
func VerifySignature(header string, secret, body []byte, now time.Time, tolerance time.Duration) bool {
	var t, v1 string
	for _, part := range strings.Split(header, ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			return false
		}
		switch k {
		case "t":
			t = v
		case "v1":
			v1 = v
		}
	}
	sec, err := strconv.ParseInt(t, 10, 64)
	if err != nil || v1 == "" {
		return false
	}
	if d := now.Sub(time.Unix(sec, 0)); d > tolerance || d < -tolerance {
		return false
	}
	got, err := hex.DecodeString(v1)
	if err != nil {
		return false
	}
	return hmac.Equal(got, mac(secret, t, body))
}

// Outcome classifies one delivery attempt.
type Outcome int

const (
	Delivered Outcome = iota + 1
	Transient
	Permanent
)

func (o Outcome) String() string {
	switch o {
	case Delivered:
		return "delivered"
	case Transient:
		return "transient"
	case Permanent:
		return "permanent"
	}
	return "unknown"
}

// Result of one attempt. Code is a fixed lower-case token (no values).
type Result struct {
	Outcome    Outcome
	Code       string
	RetryAfter time.Duration
	// HasRetryAfter: the receiver sent a usable Retry-After.
	HasRetryAfter bool
}

// WebhookRequest is one signed POST.
type WebhookRequest struct {
	URL            string
	Secret         []byte
	Body           []byte
	NotificationID string
	EventID        string
	TraceID        string
	Attempt        int
}

// WebhookClient sends signed webhook requests under an EgressPolicy.
type WebhookClient struct {
	policy EgressPolicy
	client *http.Client
	now    func() time.Time
}

// NewWebhookClient returns a client using policy.NewHTTPClient().
func NewWebhookClient(policy EgressPolicy) *WebhookClient {
	return &WebhookClient{policy: policy, client: policy.NewHTTPClient(), now: time.Now}
}

// Send validates the URL, signs and POSTs the body, reads at most 64 KiB
// of the response (discarded, never returned or logged) and classifies:
// 2xx delivered; 408, 429, 5xx, timeouts and connection errors transient;
// any other status (including 3xx, never followed), a blocked destination,
// an invalid URL and TLS verification failures permanent.
func (c *WebhookClient) Send(ctx context.Context, req WebhookRequest) Result {
	u, err := c.policy.ValidateURL(req.URL)
	if err != nil {
		return Result{Outcome: Permanent, Code: "invalid_url"}
	}
	now := c.now()
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(req.Body))
	if err != nil {
		return Result{Outcome: Permanent, Code: "invalid_url"}
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("User-Agent", UserAgent)
	hr.Header.Set(HeaderNotificationID, req.NotificationID)
	hr.Header.Set(HeaderEventID, req.EventID)
	hr.Header.Set(HeaderAttempt, strconv.Itoa(req.Attempt))
	if req.TraceID != "" && validTraceID(req.TraceID) {
		hr.Header.Set(HeaderTraceID, req.TraceID)
	}
	hr.Header.Set(HeaderSignature, Sign(req.Secret, now, req.Body))
	resp, err := c.client.Do(hr)
	if err != nil {
		return classifyTransportError(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, MaxResponseBytes))
	return classifyStatus(resp.StatusCode, resp.Header.Get("Retry-After"), now)
}

func classifyStatus(code int, retryAfter string, now time.Time) Result {
	switch {
	case code >= 200 && code < 300:
		return Result{Outcome: Delivered, Code: "http_2xx"}
	case code == http.StatusRequestTimeout:
		return Result{Outcome: Transient, Code: "http_408"}
	case code == http.StatusTooManyRequests || code == http.StatusServiceUnavailable:
		r := Result{Outcome: Transient, Code: "http_429"}
		if code == http.StatusServiceUnavailable {
			r.Code = "http_5xx"
		}
		if d, ok := ParseRetryAfter(retryAfter, now); ok {
			r.RetryAfter, r.HasRetryAfter = d, true
		}
		return r
	case code >= 500 && code < 600:
		return Result{Outcome: Transient, Code: "http_5xx"}
	case code >= 300 && code < 400:
		return Result{Outcome: Permanent, Code: "http_3xx_redirect"}
	default:
		return Result{Outcome: Permanent, Code: "http_4xx"}
	}
}

func classifyTransportError(err error) Result {
	var ce *tls.CertificateVerificationError
	var ua x509.UnknownAuthorityError
	var hn x509.HostnameError
	var ci x509.CertificateInvalidError
	switch {
	case errors.Is(err, ErrBlockedDestination):
		return Result{Outcome: Permanent, Code: "egress_blocked"}
	case errors.As(err, &ce), errors.As(err, &ua), errors.As(err, &hn), errors.As(err, &ci):
		return Result{Outcome: Permanent, Code: "tls_error"}
	case errors.Is(err, context.DeadlineExceeded):
		return Result{Outcome: Transient, Code: "timeout"}
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return Result{Outcome: Transient, Code: "timeout"}
	}
	return Result{Outcome: Transient, Code: "connect_error"}
}

func validTraceID(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == ':' || r == '-') {
			return false
		}
	}
	return true
}

// ValidTraceID reports whether s is safe to propagate as a trace id.
func ValidTraceID(s string) bool { return validTraceID(s) }
