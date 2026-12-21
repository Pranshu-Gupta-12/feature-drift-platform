package main

// Validation of notifications.dispatch records (approved scope §7.4 step 1).
// The payload carries ids only. Its tenant is trustworthy only to the
// extent that produce access to notifications.dispatch is controlled
// (broker authentication and ACLs are production prerequisites, §8.1).

import (
	"strings"

	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	delivery "github.com/feature-drift-platform/packages/notification-delivery"
	eventsv1 "github.com/feature-drift-platform/workers/notification-dispatch-worker/gen/eventsv1"
)

const (
	reasonDecodeError     = "decode_error"
	reasonInvalidMetadata = "invalid_metadata"
	reasonUnknownDispatch = "unknown_dispatch"
	reasonMismatch        = "dispatch_mismatch"
)

type dispatchEvent struct {
	EventID        string
	TenantID       string
	TraceID        string
	NotificationID string
	AlertID        string
	ChannelID      string
	ChannelType    string
	Attempt        int
}

type decodeError struct {
	reason            string
	eventID, tenantID string
}

func (e *decodeError) Error() string { return "invalid record: " + e.reason }

func decodeDispatchEvent(r *kgo.Record) (*dispatchEvent, error) {
	var ev eventsv1.NotificationDispatchEvent
	if err := proto.Unmarshal(r.Value, &ev); err != nil {
		return nil, &decodeError{reason: reasonDecodeError}
	}
	md := ev.GetMetadata()
	out := &dispatchEvent{
		EventID: strings.ToLower(md.GetEventId()), TenantID: strings.ToLower(md.GetTenantId()),
		NotificationID: strings.ToLower(ev.GetNotificationId()), AlertID: strings.ToLower(ev.GetAlertId()),
		ChannelID: strings.ToLower(ev.GetNotificationChannelId()), Attempt: int(ev.GetAttemptNumber()),
	}
	bad := &decodeError{reason: reasonInvalidMetadata, eventID: out.EventID, tenantID: out.TenantID}
	if md == nil || !delivery.IsUUID(out.EventID) || !delivery.IsUUID(out.TenantID) || !delivery.IsUUID(out.NotificationID) ||
		!delivery.IsUUID(out.AlertID) || !delivery.IsUUID(out.ChannelID) || out.Attempt < 1 || out.Attempt > delivery.MaxAttempts ||
		out.EventID != delivery.DispatchEventID(out.NotificationID, out.Attempt) {
		return nil, bad
	}
	switch ev.GetChannelType() {
	case eventsv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL:
		out.ChannelType = "email"
	case eventsv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK:
		out.ChannelType = "webhook"
	case eventsv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK:
		out.ChannelType = "slack"
	case eventsv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_PAGERDUTY:
		out.ChannelType = "pagerduty"
	default:
		return nil, bad
	}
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
	return out, nil
}
