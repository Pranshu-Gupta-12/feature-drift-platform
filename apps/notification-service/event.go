package main

// Decoding and validation of alerts.triggered records (approved scope
// §7.2 step 1) and construction of the dispatch payload (§7.3).
//
// The tenant comes ONLY from the validated metadata.tenant_id. It is
// trustworthy only to the extent that produce access to alerts.triggered is
// controlled (broker authentication and ACLs are production prerequisites,
// §8.1); the router's alert-visibility check is a consistency check, not
// proof of authenticity.

import (
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/feature-drift-platform/apps/notification-service/gen/eventsv1"
	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

// Quarantine reasons of the router (§7.2).
const (
	reasonDecodeError       = "decode_error"
	reasonInvalidMetadata   = "invalid_metadata"
	reasonUnsupportedStatus = "unsupported_status"
	reasonUnknownAlert      = "unknown_alert"
)

// maxTextField bounds tenant-derived strings copied into the snapshot.
const maxTextField = 256

// alertEvent is a validated AlertTriggeredEvent.
type alertEvent struct {
	EventID    string
	TenantID   string
	TraceID    string
	AlertID    string
	OccurredAt *time.Time
	Snapshot   alertSnapshot
}

// alertSnapshot is notification_dispatches.alert_snapshot: the alert
// fields of the §5.4 body. It is tenant data under RLS and is never put on
// Kafka (dispatch events carry ids only).
type alertSnapshot struct {
	EventID                string   `json:"event_id"`
	AlertID                string   `json:"alert_id"`
	AlertRuleID            string   `json:"alert_rule_id"`
	ModelID                string   `json:"model_id"`
	ModelVersionID         string   `json:"model_version_id"`
	FeatureName            string   `json:"feature_name"`
	MetricType             string   `json:"metric_type"`
	Threshold              *float64 `json:"threshold"`
	ObservedValue          *float64 `json:"observed_value"`
	ConsecutiveBreachCount int32    `json:"consecutive_breach_count"`
	Severity               string   `json:"severity"`
	Status                 string   `json:"status"`
	OccurredAt             *string  `json:"occurred_at"`
}

// decodeError carries the quarantine reason and whatever ids could be
// decoded (stored as untrusted text).
type decodeError struct {
	reason            string
	eventID, tenantID string
}

func (e *decodeError) Error() string { return "invalid record: " + e.reason }

func finite(f float64) *float64 {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	return &f
}

// boundText strips control characters and bounds length (runes are never
// split).
func boundText(s string) string {
	s = delivery.SanitizeText(strings.ToValidUTF8(s, ""))
	if len(s) <= maxTextField {
		return s
	}
	cut := maxTextField
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func optionalUUID(s string) bool { return s == "" || delivery.IsUUID(s) }

func decodeAlertEvent(r *kgo.Record) (*alertEvent, error) {
	var ev eventsv1.AlertTriggeredEvent
	if err := proto.Unmarshal(r.Value, &ev); err != nil {
		return nil, &decodeError{reason: reasonDecodeError}
	}
	md := ev.GetMetadata()
	eid, tid := strings.ToLower(md.GetEventId()), strings.ToLower(md.GetTenantId())
	bad := func(reason string) error { return &decodeError{reason: reason, eventID: eid, tenantID: tid} }
	if md == nil || !delivery.IsUUID(eid) || !delivery.IsUUID(tid) || !delivery.IsUUID(ev.GetAlertId()) ||
		!optionalUUID(ev.GetAlertRuleId()) || !optionalUUID(ev.GetModelId()) || !optionalUUID(ev.GetModelVersionId()) {
		return nil, bad(reasonInvalidMetadata)
	}
	var status string
	switch ev.GetStatus() {
	case eventsv1.AlertStatus_ALERT_STATUS_NEW:
		status = "new"
	case eventsv1.AlertStatus_ALERT_STATUS_ESCALATED:
		status = "escalated"
	default:
		return nil, bad(reasonUnsupportedStatus)
	}
	severity := "unspecified"
	switch ev.GetSeverity() {
	case eventsv1.AlertSeverity_ALERT_SEVERITY_WARNING:
		severity = "warning"
	case eventsv1.AlertSeverity_ALERT_SEVERITY_CRITICAL:
		severity = "critical"
	}
	out := &alertEvent{EventID: eid, TenantID: tid, AlertID: strings.ToLower(ev.GetAlertId())}
	// Prefer the payload trace id (it survives header loss), then the
	// Task 19 relay's trace_id header; only well-formed ids propagate.
	trace := md.GetTraceId()
	if trace == "" {
		for _, h := range r.Headers {
			if h.Key == "trace_id" {
				trace = string(h.Value)
			}
		}
	}
	if delivery.ValidTraceID(trace) {
		out.TraceID = trace
	}
	var occurred *string
	if ts := md.GetOccurredAt(); ts != nil && ts.IsValid() {
		t := ts.AsTime().UTC()
		out.OccurredAt = &t
		occurred = rfc3339(t)
	}
	out.Snapshot = alertSnapshot{
		EventID: eid, AlertID: out.AlertID,
		AlertRuleID: strings.ToLower(ev.GetAlertRuleId()), ModelID: strings.ToLower(ev.GetModelId()),
		ModelVersionID: strings.ToLower(ev.GetModelVersionId()),
		FeatureName:    boundText(ev.GetFeatureName()), MetricType: boundText(ev.GetMetricType()),
		Threshold: finite(ev.GetThreshold()), ObservedValue: finite(ev.GetObservedValue()),
		ConsecutiveBreachCount: ev.GetConsecutiveBreachCount(),
		Severity:               severity, Status: status, OccurredAt: occurred,
	}
	return out, nil
}

func channelTypeEnum(t string) eventsv1.NotificationChannelType {
	switch t {
	case typeEmail:
		return eventsv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL
	case typeWebhook:
		return eventsv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK
	case typeSlack:
		return eventsv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK
	case typePagerDuty:
		return eventsv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_PAGERDUTY
	}
	return eventsv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED
}

// dispatchPayload builds the NotificationDispatchEvent of one attempt: ids
// only (§8.4), event id UUIDv5(notification_id, attempt).
func dispatchPayload(tenantID, traceID, notificationID, alertID, channelID, channelType string, attempt int, now time.Time) (eventID string, payload []byte, err error) {
	eventID = delivery.DispatchEventID(notificationID, attempt)
	ev := &eventsv1.NotificationDispatchEvent{
		Metadata: &eventsv1.EventMetadata{EventId: eventID, TenantId: tenantID, TraceId: traceID,
			OccurredAt: timestamppb.New(now)},
		NotificationId: notificationID, AlertId: alertID, NotificationChannelId: channelID,
		ChannelType: channelTypeEnum(channelType), AttemptNumber: int32(attempt),
	}
	payload, err = proto.Marshal(ev)
	return eventID, payload, err
}
