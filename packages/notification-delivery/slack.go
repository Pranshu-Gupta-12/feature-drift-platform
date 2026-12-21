package delivery

// Slack incoming-webhook delivery (Task 21, ADR-0011, approved proposal
// revision 3 §8 and §10).
//
// Documented behaviour this file relies on (ADR-0011, "Provider
// documentation findings"):
//   - D-S1: POST application/json {"text": ...} to
//     https://hooks.slack.com/services/<a>/<b>/<c>; success is HTTP 200 with
//     the body "ok"; the URL contains a secret.
//   - D-S2: errors are 400, 403, 404, 410 and 500 (all covered by the
//     generic classification: 4xx permanent, 5xx transient).
//   - D-S3: '&', '<' and '>' must be escaped as &amp; &lt; &gt;.
//   - D-S4: rate limits answer 429 with Retry-After in seconds.
//   - D-S5: text is truncated at 40,000 characters; FDDP caps far below.
//
// The URL is a credential: it is never returned, logged, audited, put on
// Kafka or stored outside the sealed secret, and no error text (Go's
// *url.Error contains the URL) ever leaves this file. Results carry fixed
// codes only.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// MaxSlackTextLength caps a rendered Slack message (characters), far below
// the documented 40,000 (D-S5).
const MaxSlackTextLength = 4000

// SlackVerificationText is the only text a Slack verify request sends
// (proposal §8.2).
const SlackVerificationText = "FDDP test message. This Slack channel was connected to FDDP alert notifications by a tenant administrator."

var slackPathPattern = regexp.MustCompile(`^/services/[A-Za-z0-9_-]{1,128}/[A-Za-z0-9_-]{1,128}/[A-Za-z0-9_-]{1,128}$`)

// ValidateSlackURL applies the production OD-4 A rule (no test
// relaxation). It is a pure function: no network.
func ValidateSlackURL(raw string) error {
	_, err := EgressPolicy{}.ValidateSlackURL(raw)
	return err
}

// ValidateSlackURL applies the OD-4 A rule: https only; port 443; no
// userinfo, query, fragment or IP literal; at most 2,048 characters; host
// exactly hooks.slack.com; path /services/<a>/<b>/<c>. Under the Task 20
// test override (FDDP_ENVIRONMENT=test only) exactly two rules are relaxed,
// for loopback only: the host may be a loopback IP literal, and the port may
// be any port. Reason codes are fixed strings, never the URL.
func (p EgressPolicy) ValidateSlackURL(raw string) (*url.URL, error) {
	if len(raw) == 0 || len(raw) > MaxURLLength {
		return nil, &URLError{Reason: "length"}
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x21 || raw[i] > 0x7e {
			return nil, &URLError{Reason: "characters"}
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" {
		return nil, &URLError{Reason: "syntax"}
	}
	switch {
	case u.Scheme != "https":
		return nil, &URLError{Reason: "scheme"}
	case u.User != nil:
		return nil, &URLError{Reason: "userinfo"}
	case u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "?"):
		return nil, &URLError{Reason: "query"}
	case u.Fragment != "" || strings.Contains(raw, "#"):
		return nil, &URLError{Reason: "fragment"}
	}
	host := u.Hostname()
	ip, ipErr := netip.ParseAddr(host)
	loopbackOverride := p.TestOverride && ipErr == nil && ip.Unmap().IsLoopback()
	if !loopbackOverride {
		if ipErr == nil || strings.HasPrefix(u.Host, "[") {
			return nil, &URLError{Reason: "address"}
		}
		if !strings.EqualFold(host, SlackWebhookHost) {
			return nil, &URLError{Reason: "host"}
		}
		if ps := u.Port(); ps != "" && ps != "443" {
			return nil, &URLError{Reason: "port"}
		}
	} else if ps := u.Port(); ps != "" {
		if n, err := strconv.Atoi(ps); err != nil || n < 1 || n > 65535 {
			return nil, &URLError{Reason: "port"}
		}
	}
	if u.RawPath != "" || !slackPathPattern.MatchString(u.Path) {
		return nil, &URLError{Reason: "path"}
	}
	return u, nil
}

// SlackURLHost returns the lower-case host of a validated Slack URL (the
// only part of it that responses may show, OD-12 A).
func SlackURLHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// SlackEscape escapes the three Slack control characters (D-S3).
func SlackEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// SafeSeverity returns the FDDP severity vocabulary value (0008:
// warning, critical) or "unspecified"; nothing else ever reaches a provider.
func SafeSeverity(s string) string {
	switch s {
	case "warning", "critical":
		return s
	}
	return "unspecified"
}

func safeUUID(s string) string {
	if IsUUID(s) {
		return strings.ToLower(s)
	}
	return "unknown"
}

// SlackDeliveryText renders the §8.2 delivery template. Only the severity
// and two UUIDs are inserted; the result is escaped as defence in depth.
func SlackDeliveryText(severity, alertID, notificationID string) string {
	return SlackEscape("FDDP drift alert. Severity: " + SafeSeverity(severity) + ". Alert ID: " + safeUUID(alertID) +
		". Notification ID: " + safeUUID(notificationID) + ".")
}

// slackBody is the only JSON body sent to Slack (D-S1: one text field).
type slackBody struct {
	Text string `json:"text"`
}

// SlackClient posts messages to Slack incoming webhooks through the
// provider HTTP client.
type SlackClient struct {
	policy EgressPolicy
	client *http.Client
	now    func() time.Time
}

// NewSlackClient returns a client for policy (its TestOverride and RootCAs
// apply; the provider dial rule is fixed from FDDP_ENVIRONMENT).
func NewSlackClient(policy EgressPolicy) *SlackClient {
	return &SlackClient{policy: policy, client: policy.newProviderHTTPClient(), now: time.Now}
}

// Send posts one message. The URL is re-validated first; the text must be
// at most MaxSlackTextLength characters. Classification is the generic
// rule (2xx delivered; 408, 429, 5xx, timeouts and connection errors
// transient; other 4xx, 3xx, blocked egress and TLS failures permanent);
// Retry-After on 429/503 is honoured.
func (c *SlackClient) Send(ctx context.Context, webhookURL, text string) Result {
	u, err := c.policy.ValidateSlackURL(webhookURL)
	if err != nil {
		return Result{Outcome: Permanent, Code: "invalid_url"}
	}
	if text == "" || len([]rune(text)) > MaxSlackTextLength {
		return Result{Outcome: Permanent, Code: "invalid_message"}
	}
	body, err := json.Marshal(slackBody{Text: text})
	if err != nil {
		return Result{Outcome: Permanent, Code: "invalid_message"}
	}
	return c.post(ctx, u.String(), body)
}

func (c *SlackClient) post(ctx context.Context, target string, body []byte) Result {
	now := c.now()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return Result{Outcome: Permanent, Code: "invalid_url"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	resp, err := c.client.Do(req)
	if err != nil {
		return classifyTransportError(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, MaxResponseBytes))
	return classifyStatus(resp.StatusCode, resp.Header.Get("Retry-After"), now)
}
