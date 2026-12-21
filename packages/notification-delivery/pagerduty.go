package delivery

// PagerDuty Events API v2 delivery (Task 21, ADR-0011, approved proposal
// revision 3 §8 and §10).
//
// Documented behaviour this file relies on (ADR-0011):
//   - D-P1/D-P2: POST application/json to https://events.pagerduty.com/v2/enqueue
//     (EU: events.eu.pagerduty.com, D-P4); required routing_key,
//     event_action, payload.summary (at most 1,024 characters),
//     payload.source and payload.severity (critical, error, warning,
//     info); optional dedup_key (at most 255 characters): a trigger with
//     the dedup_key of an open alert is applied to that alert.
//   - D-P3: 202 accepted ({"status":"success",...}); 400 bad request (do
//     not retry); 429 and 5xx retry later. This equals the generic
//     classification.
//   - D-P6: the routing key is "the 32 character Integration Key".
//
// The routing key is a credential: never returned, logged, audited or put
// on Kafka. No error text leaves this file.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// RoutingKeyLength is the documented integration-key length (D-P6), inside
// the OD-13 A bound of 1–128 printable ASCII characters.
const RoutingKeyLength = 32

// MaxPagerDutySummary is the documented payload.summary limit (D-P2);
// MaxPagerDutyBody caps the whole event far below the 512 KB limit.
const (
	MaxPagerDutySummary = 1024
	MaxPagerDutyBody    = 4096
)

// ValidateRoutingKey: exactly 32 printable ASCII characters, no whitespace
// (OD-13 A with the D-P6 rule).
func ValidateRoutingKey(k string) bool {
	if len(k) != RoutingKeyLength {
		return false
	}
	for i := 0; i < len(k); i++ {
		if k[i] < 0x21 || k[i] > 0x7e {
			return false
		}
	}
	return true
}

// ErrPagerDutyEventsURL: PAGERDUTY_EVENTS_URL violates OD-7 A.
var ErrPagerDutyEventsURL = errors.New("delivery: PAGERDUTY_EVENTS_URL is not allowed")

// ValidatePagerDutyEventsURL applies OD-7 A. Production: https, a host in
// PagerDutyEventsHosts, port 443, path /v2/enqueue, no userinfo, query or
// fragment. Test environment (testEnv): the host must be a loopback IP
// literal (any port), everything else as in production.
func ValidatePagerDutyEventsURL(raw string, testEnv bool) error {
	if len(raw) == 0 || len(raw) > MaxURLLength {
		return ErrPagerDutyEventsURL
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		strings.ContainsAny(raw, "?#") || u.Opaque != "" || u.Path != PagerDutyEventsPath || u.RawPath != "" {
		return ErrPagerDutyEventsURL
	}
	host := u.Hostname()
	ip, ipErr := netip.ParseAddr(host)
	if testEnv {
		if ipErr != nil || !ip.Unmap().IsLoopback() {
			return ErrPagerDutyEventsURL
		}
		return nil
	}
	if ipErr == nil {
		return ErrPagerDutyEventsURL
	}
	if p := u.Port(); p != "" && p != "443" {
		return ErrPagerDutyEventsURL
	}
	for _, h := range PagerDutyEventsHosts {
		if strings.EqualFold(host, h) {
			return nil
		}
	}
	return ErrPagerDutyEventsURL
}

// PagerDutySeverity maps the FDDP severity to an accepted PagerDuty value
// (D-P2): critical→critical, warning→warning; anything else (the router's
// "unspecified") → warning. Recorded in ADR-0011.
func PagerDutySeverity(s string) string {
	if SafeSeverity(s) == "critical" {
		return "critical"
	}
	return "warning"
}

// PagerDutyDedupKey is OD-6 A: fddp-alert-<alert_id>.
func PagerDutyDedupKey(alertID string) string { return "fddp-alert-" + strings.ToLower(alertID) }

// PagerDutySummary renders the §8.2 summary template.
func PagerDutySummary(severity, alertID string) string {
	return "FDDP drift alert. Severity: " + SafeSeverity(severity) + ". Alert ID: " + safeUUID(alertID) + "."
}

type pdCustomDetails struct {
	AlertID        string `json:"alert_id"`
	NotificationID string `json:"notification_id"`
}

type pdPayload struct {
	Summary       string          `json:"summary"`
	Source        string          `json:"source"`
	Severity      string          `json:"severity"`
	CustomDetails pdCustomDetails `json:"custom_details"`
}

type pdEvent struct {
	RoutingKey  string    `json:"routing_key"`
	EventAction string    `json:"event_action"`
	DedupKey    string    `json:"dedup_key"`
	Payload     pdPayload `json:"payload"`
}

// ErrPagerDutyEvent: the event cannot be built from permitted content.
var ErrPagerDutyEvent = errors.New("delivery: invalid PagerDuty event")

// PagerDutyTriggerBody builds the only body sent to PagerDuty (§8.2):
// routing_key, event_action=trigger, dedup_key, and a payload with the
// summary, the fixed source "fddp", the mapped severity and custom_details
// {alert_id, notification_id}. No links, images or client fields.
func PagerDutyTriggerBody(routingKey, alertID, notificationID, severity string) ([]byte, error) {
	if !ValidateRoutingKey(routingKey) || !IsUUID(alertID) || !IsUUID(notificationID) {
		return nil, ErrPagerDutyEvent
	}
	ev := pdEvent{RoutingKey: routingKey, EventAction: "trigger", DedupKey: PagerDutyDedupKey(alertID),
		Payload: pdPayload{Summary: PagerDutySummary(severity, alertID), Source: "fddp", Severity: PagerDutySeverity(severity),
			CustomDetails: pdCustomDetails{AlertID: strings.ToLower(alertID), NotificationID: strings.ToLower(notificationID)}}}
	if len(ev.Payload.Summary) > MaxPagerDutySummary {
		return nil, ErrPagerDutyEvent
	}
	b, err := json.Marshal(ev)
	if err != nil || len(b) > MaxPagerDutyBody {
		return nil, ErrPagerDutyEvent
	}
	return b, nil
}

// PagerDutyClient sends trigger events to one platform-configured Events
// API v2 endpoint through the provider HTTP client.
type PagerDutyClient struct {
	eventsURL string
	client    *http.Client
	now       func() time.Time
}

// NewPagerDutyClient validates eventsURL (OD-7 A, the test environment
// taken from FDDP_ENVIRONMENT) and returns a client.
func NewPagerDutyClient(policy EgressPolicy, eventsURL string) (*PagerDutyClient, error) {
	if err := ValidatePagerDutyEventsURL(eventsURL, IsTestEnvironment()); err != nil {
		return nil, err
	}
	return &PagerDutyClient{eventsURL: eventsURL, client: policy.newProviderHTTPClient(), now: time.Now}, nil
}

// Send posts one trigger event. Classification is the generic rule, which
// equals the documented D-P3 table (202 delivered; 400 permanent; 429 and
// 5xx transient, honouring Retry-After when present).
func (c *PagerDutyClient) Send(ctx context.Context, routingKey, alertID, notificationID, severity string) Result {
	body, err := PagerDutyTriggerBody(routingKey, alertID, notificationID, severity)
	if err != nil {
		return Result{Outcome: Permanent, Code: "invalid_message"}
	}
	now := c.now()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.eventsURL, bytes.NewReader(body))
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
