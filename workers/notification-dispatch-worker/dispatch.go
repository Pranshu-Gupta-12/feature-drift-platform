package main

// Dispatch cycle (approved scope §7.4): two short transactions around one
// network call. NO database transaction is open during the send.
//
//	Tx A (claim)  as fddp_dispatch, through the 0031 definer functions given
//	              metadata.tenant_id (Task 30: no table privilege):
//	              lock the dispatch row FOR NO KEY UPDATE (not visible →
//	              quarantine unknown_dispatch); no-op when final or stale
//	              (attempt_number ≠ attempts + 1); disabled / unverified
//	              channel → failed_permanent without sending; secret that
//	              cannot be decrypted → failed_permanent secret_unavailable;
//	              otherwise in_flight with claimed_until = now() + claim TTL.
//	send          through the adapter (webhook or SMTP).
//	Tx B (record) delivered / pending + next outbox row / dead_lettered /
//	              failed_permanent; then the offset is committed.
//
// A live claim held by another worker is never sent concurrently (D-3).
// The record is re-evaluated (offset not committed) with bounded,
// backing-off waits — first claimPoll, doubling up to claimPollMax, never
// sleeping past the claim's expiry — until the holder records (stale or
// final no-op) or the claim expires (one re-send with the same
// X-FDDP-Notification-Id / Message-ID, §7.4 crash recovery). The total wait
// for one record is bounded by maxClaimWait; a claim that no compliant
// worker could have set (expiry beyond maxClaimTTL + claimSkew), or a
// wait that exceeds the bound, is quarantined (claim_anomaly) instead of
// being waited on indefinitely or sent concurrently. Delivery is at-least-once; email in
// particular can duplicate.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	delivery "github.com/feature-drift-platform/packages/notification-delivery"
	eventsv1 "github.com/feature-drift-platform/workers/notification-dispatch-worker/gen/eventsv1"
)

type webhookSender interface {
	Send(ctx context.Context, req delivery.WebhookRequest) delivery.Result
}

type mailSender interface {
	Send(ctx context.Context, msg delivery.EmailMessage) delivery.Result
}

// Task 21 adapters (ADR-0011): Slack incoming webhooks and PagerDuty
// Events API v2, inside the same Tx A / send / Tx B cycle.
type slackSender interface {
	Send(ctx context.Context, webhookURL, text string) delivery.Result
}

type pagerDutySender interface {
	Send(ctx context.Context, routingKey, alertID, notificationID, severity string) delivery.Result
}

type worker struct {
	pool          *pgxpool.Pool
	keys          *delivery.Keyring
	webhook       webhookSender
	mail          mailSender
	slack         slackSender
	pagerduty     pagerDutySender // nil: PAGERDUTY_EVENTS_URL not configured (test environment only)
	log           *slog.Logger
	dbTimeout     time.Duration
	claimTTL      time.Duration
	claimPoll     time.Duration // first live-claim wait
	claimPollMax  time.Duration // live-claim wait cap
	sendTO        time.Duration // adapter call bound (sendTimeout)
	commitTimeout time.Duration
	maxPoll       int
	backoffMin    time.Duration
	backoffMax    time.Duration
	sleep         func(ctx context.Context, d time.Duration) error
	now           func() time.Time
	rnd           func(n int64) int64

	// afterSend, when set (tests only), runs after the send and before
	// Tx B; a non-nil error abandons the record exactly as a crash would
	// (no Tx B, no offset commit).
	afterSend func(ev *dispatchEvent, res delivery.Result) error
}

// claim is what Tx A hands to the send step.
type claim struct {
	snapshot  alertSnapshot
	recipient string
	url       string
	secret    []byte
	alertEvID string
}

// claimOutcome of Tx A.
type claimOutcome int

const (
	claimSend      claimOutcome = iota // claimed; send now
	claimNoop                          // final or stale: done
	claimFinalized                     // recorded failed_permanent without sending
	claimBusy                          // a live claim elsewhere: re-evaluate later
)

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

// webhookBody is the §5.4 body, in the documented field order.
type webhookBody struct {
	SchemaVersion          int      `json:"schema_version"`
	NotificationID         string   `json:"notification_id"`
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
	Test                   bool     `json:"test"`
}

type channelRow struct {
	typ        string
	config     []byte
	verified   bool
	disabled   bool
	ciphertext []byte
	keyID      string
}

// claimTx is Tx A.
func (w *worker) claimTx(ctx context.Context, ev *dispatchEvent) (claimOutcome, *claim, string, time.Duration, error) {
	var outcome claimOutcome
	var cl *claim
	var note string
	var remaining time.Duration
	err := withTenantTx(ctx, w.pool, w.dbTimeout, ev.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		outcome, cl, note = claimNoop, nil, ""
		var alertID, channelID, channelType, status, alertEvID string
		var snapshot []byte
		var attempts int
		var live bool
		var remainingMS int64
		// Task 30 (0031): every step is a definer function given the event
		// tenant; a dispatch of another tenant is not found.
		err := tx.QueryRow(ctx, `SELECT alert_id, channel_id, channel_type, alert_snapshot, status, attempts, live, remaining_ms, alert_event_id
			  FROM dispatch_lock($1::uuid, $2::uuid)`, ev.TenantID, ev.NotificationID).Scan(
			&alertID, &channelID, &channelType, &snapshot, &status, &attempts, &live, &remainingMS, &alertEvID)
		if errors.Is(err, pgx.ErrNoRows) {
			return invalidRecord(reasonUnknownDispatch)
		}
		if err != nil {
			return err
		}
		if alertID != ev.AlertID || channelID != ev.ChannelID || channelType != ev.ChannelType {
			return invalidRecord(reasonMismatch)
		}
		switch {
		case status == "delivered" || status == "failed_permanent" || status == "dead_lettered":
			note = "final"
			return nil
		case ev.Attempt != attempts+1:
			note = "stale_attempt"
			return nil
		case status == "in_flight" && live:
			outcome, note, remaining = claimBusy, "live_claim", time.Duration(remainingMS)*time.Millisecond
			return nil
		}
		var ch channelRow
		if err := tx.QueryRow(ctx, `SELECT type, config, verified, disabled, secret_ciphertext, secret_key_id
			FROM dispatch_channel($1::uuid, $2::uuid)`, ev.TenantID, ev.NotificationID).Scan(&ch.typ, &ch.config, &ch.verified, &ch.disabled, &ch.ciphertext, &ch.keyID); err != nil {
			return err
		}
		finalize := func(code string) error {
			outcome, note = claimFinalized, code
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT dispatch_fail_unsent($1::uuid, $2::uuid, $3)`, ev.TenantID, ev.NotificationID, code).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return invalidRecord("state_changed")
			}
			return nil
		}
		switch {
		case ch.disabled:
			return finalize("channel_disabled")
		case !ch.verified:
			return finalize("channel_unverified")
		}
		c := &claim{alertEvID: alertEvID}
		if err := json.Unmarshal(snapshot, &c.snapshot); err != nil {
			return invalidRecord("snapshot_decode")
		}
		var cfg struct {
			Recipient string `json:"recipient"`
			URL       string `json:"url"`
		}
		if err := json.Unmarshal(ch.config, &cfg); err != nil {
			return finalize("invalid_config")
		}
		c.recipient, c.url = cfg.Recipient, cfg.URL
		if ch.typ != "email" {
			// webhook: the signing secret; slack: the incoming-webhook URL;
			// pagerduty: the routing key (Task 21). A row without a
			// decryptable credential is never sent to (SP-14, SP-21).
			secret, err := w.keys.Open(ch.keyID, ch.ciphertext, ev.TenantID, channelID)
			if err != nil {
				// Fail closed: no send without the verified secret.
				msg := "webhook signing secret unavailable; dispatch failed without sending"
				if ch.typ != "webhook" {
					msg = "channel credential unavailable; dispatch failed without sending"
				}
				w.log.Error(msg, "event", "notification_secret_error",
					"tenant_id", ev.TenantID, "notification_id", ev.NotificationID, "channel_id", channelID, "channel_type", ch.typ, "trace_id", ev.TraceID)
				return finalize("secret_unavailable")
			}
			c.secret = secret
		}
		var claimed bool
		if err := tx.QueryRow(ctx, `SELECT dispatch_claim($1::uuid, $2::uuid, $3)`, ev.TenantID, ev.NotificationID, w.claimTTL.Milliseconds()).Scan(&claimed); err != nil {
			return err
		}
		if !claimed {
			return invalidRecord("state_changed")
		}
		outcome, cl = claimSend, c
		return nil
	})
	return outcome, cl, note, remaining, err
}

// Live-claim waiting bounds (D-3).
const (
	// maxClaimTTL is the largest NOTIFICATION_CLAIM_TTL accepted at startup,
	// so no compliant worker sets a claim further in the future.
	maxClaimTTL = 10 * time.Minute
	// claimSkew tolerates clock and commit-latency differences.
	claimSkew = 30 * time.Second
	// maxClaimWait bounds the total wait for one record.
	maxClaimWait = maxClaimTTL + claimSkew
	// claimExpirySlack is added when sleeping up to a claim's expiry.
	claimExpirySlack = 250 * time.Millisecond
)

// nextClaimWait returns the next live-claim wait: the previous wait
// doubled (first: minWait), capped at maxWait, and never longer than the
// claim's remaining lifetime plus a small slack.
func nextClaimWait(prev, minWait, maxWait, remaining time.Duration) time.Duration {
	d := minWait
	if prev > 0 {
		d = prev * 2
	}
	d = min(d, maxWait)
	return max(min(d, remaining+claimExpirySlack), time.Millisecond)
}

// send performs the network call. No transaction is open.
func (w *worker) send(ctx context.Context, ev *dispatchEvent, c *claim) delivery.Result {
	to := w.sendTO
	if to <= 0 {
		to = sendTimeout
	}
	sctx, cancel := context.WithTimeout(ctx, to)
	defer cancel()
	s := c.snapshot
	switch ev.ChannelType {
	case "webhook":
		body, err := json.Marshal(webhookBody{SchemaVersion: 1, NotificationID: ev.NotificationID, EventID: s.EventID, AlertID: s.AlertID,
			AlertRuleID: s.AlertRuleID, ModelID: s.ModelID, ModelVersionID: s.ModelVersionID, FeatureName: s.FeatureName,
			MetricType: s.MetricType, Threshold: s.Threshold, ObservedValue: s.ObservedValue,
			ConsecutiveBreachCount: s.ConsecutiveBreachCount, Severity: s.Severity, Status: s.Status, OccurredAt: s.OccurredAt})
		if err != nil {
			return delivery.Result{Outcome: delivery.Permanent, Code: "invalid_message"}
		}
		return w.webhook.Send(sctx, delivery.WebhookRequest{URL: c.url, Secret: c.secret, Body: body, NotificationID: ev.NotificationID,
			EventID: c.alertEvID, TraceID: ev.TraceID, Attempt: ev.Attempt})
	case "slack":
		// §8.2: only the severity and two UUIDs, in a fixed link-free text.
		return w.slack.Send(sctx, string(c.secret), delivery.SlackDeliveryText(s.Severity, ev.AlertID, ev.NotificationID))
	case "pagerduty":
		if w.pagerduty == nil {
			return delivery.Result{Outcome: delivery.Permanent, Code: "pagerduty_not_configured"}
		}
		return w.pagerduty.Send(sctx, string(c.secret), ev.AlertID, ev.NotificationID, s.Severity)
	default:
		return w.mail.Send(sctx, delivery.EmailMessage{To: c.recipient, Subject: emailSubject(s), Body: emailBody(ev, s),
			MessageIDLocal: ev.NotificationID, Date: w.now()})
	}
}

// emailSubject is fixed text plus severity and alert id: no tenant text.
func emailSubject(s alertSnapshot) string {
	sev := "Unspecified"
	switch s.Severity {
	case "warning":
		sev = "Warning"
	case "critical":
		sev = "Critical"
	}
	alert := s.AlertID
	if !delivery.IsUUID(alert) {
		alert = "unknown"
	}
	return "[FDDP] " + sev + " drift alert " + alert
}

func num(f *float64) string {
	if f == nil {
		return "n/a"
	}
	return fmt.Sprintf("%g", *f)
}

func str(p *string) string {
	if p == nil {
		return "n/a"
	}
	return *p
}

// conceptMetrics are the daily accuracy metrics of the batch worker (Task 29,
// ADR-0019); each but label_count also has a cusum_ form. Their feature_name
// is a label and their window is one prediction day.
var conceptMetrics = map[string]bool{"accuracy": true, "f1": true, "auc": true, "brier": true, "ece": true, "macro_f1": true, "label_count": true,
	"mae": true, "rmse": true, "bias": true} // Task 39B

func isConceptMetric(m string) bool { return conceptMetrics[strings.TrimPrefix(m, "cusum_")] }

// predictionDay is the UTC day whose window ends at occurredAt (midnight
// after the day), or occurredAt itself when it is not a time.
func predictionDay(occurredAt *string) string {
	t, err := time.Parse(time.RFC3339, str(occurredAt))
	if err != nil {
		return str(occurredAt)
	}
	return t.UTC().Add(-time.Nanosecond).Format("2006-01-02")
}

// indianTime is the time as the dashboard shows it, in Indian Standard Time,
// or occurredAt itself when it is not a time.
func indianTime(occurredAt *string) string {
	t, err := time.Parse(time.RFC3339, str(occurredAt))
	if err != nil {
		return str(occurredAt)
	}
	return t.In(time.FixedZone("IST", 5*3600+30*60)).Format("2 Jan 2006, 3:04 pm MST")
}

// emailBody carries the §5.4 fields as plain text; tenant-derived values
// have control characters stripped. Accuracy alerts name the label and the
// prediction day (Task 39A, ADR-0029); every other text is unchanged.
func emailBody(ev *dispatchEvent, s alertSnapshot) string {
	clean := delivery.SanitizeText
	var b strings.Builder
	line := func(k, v string) { b.WriteString(k + ": " + clean(v) + "\n") }
	b.WriteString("A drift alert was triggered.\n\n")
	line("Severity", s.Severity)
	line("Status", s.Status)
	line("Alert", s.AlertID)
	line("Alert rule", s.AlertRuleID)
	line("Model", s.ModelID)
	line("Model version", s.ModelVersionID)
	concept := isConceptMetric(s.MetricType)
	if concept {
		line("Label", s.FeatureName)
	} else {
		line("Feature", s.FeatureName)
	}
	line("Metric", s.MetricType)
	line("Threshold", num(s.Threshold))
	line("Observed value", num(s.ObservedValue))
	line("Consecutive breaches", fmt.Sprint(s.ConsecutiveBreachCount))
	if concept {
		line("Day", predictionDay(s.OccurredAt))
	} else {
		line("Occurred at", indianTime(s.OccurredAt))
	}
	line("Event", s.EventID)
	line("Notification", ev.NotificationID)
	line("Schema version", "1")
	return b.String()
}

// recordTx is Tx B. It applies only to this worker's claim (the row is
// still in_flight at this attempt); otherwise it is a no-op.
func (w *worker) recordTx(ctx context.Context, ev *dispatchEvent, res delivery.Result) (status string, err error) {
	err = withTenantTx(ctx, w.pool, w.dbTimeout, ev.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		status = ""
		var cur string
		var attempts int
		if err := tx.QueryRow(ctx, `SELECT status, attempts FROM dispatch_lock($1::uuid, $2::uuid)`,
			ev.TenantID, ev.NotificationID).Scan(&cur, &attempts); err != nil {
			return err
		}
		if cur != "in_flight" || attempts != ev.Attempt-1 {
			status = "noop"
			return nil
		}
		code := res.Code
		if code == "" {
			code = "unknown"
		}
		record := func(st string, retryMS *int64) (*time.Time, error) {
			var nextAt *time.Time
			err := tx.QueryRow(ctx, `SELECT dispatch_record($1::uuid, $2::uuid, $3, $4, $5, $6)`,
				ev.TenantID, ev.NotificationID, st, ev.Attempt, code, retryMS).Scan(&nextAt)
			return nextAt, err
		}
		switch {
		case res.Outcome == delivery.Delivered:
			status = "delivered"
			_, err := record(status, nil)
			return err
		case res.Outcome == delivery.Permanent:
			status = "failed_permanent"
			_, err := record(status, nil)
			return err
		case ev.Attempt >= delivery.MaxAttempts:
			status = "dead_lettered"
			_, err := record(status, nil)
			return err
		default:
			status = "pending"
			delay := delivery.RetryDelay(ev.Attempt, res.RetryAfter, res.HasRetryAfter, w.rnd)
			next := ev.Attempt + 1
			ms := delay.Milliseconds()
			at, err := record(status, &ms)
			if err != nil {
				return err
			}
			if at == nil {
				return invalidRecord("state_changed")
			}
			nextAt := *at
			// Exactly one Tx B reaches this point per attempt (row lock +
			// the in_flight/attempts check above), so the UNIQUE
			// (notification_id, attempt_number) row cannot already exist.
			eid := delivery.DispatchEventID(ev.NotificationID, next)
			payload, err := proto.Marshal(&eventsv1.NotificationDispatchEvent{
				Metadata:       &eventsv1.EventMetadata{EventId: eid, TenantId: ev.TenantID, TraceId: ev.TraceID, OccurredAt: timestamppb.New(w.now())},
				NotificationId: ev.NotificationID, AlertId: ev.AlertID, NotificationChannelId: ev.ChannelID,
				ChannelType: channelTypeEnum(ev.ChannelType), AttemptNumber: int32(next),
			})
			if err != nil {
				return invalidRecord("payload_encoding")
			}
			_, err = tx.Exec(ctx, `SELECT dispatch_enqueue($1::uuid, $2::uuid, $3::uuid, $4, $5, $6)`,
				ev.TenantID, ev.NotificationID, eid, next, payload, nextAt)
			return err
		}
	})
	return status, err
}

func channelTypeEnum(t string) eventsv1.NotificationChannelType {
	switch t {
	case "email":
		return eventsv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL
	case "slack":
		return eventsv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK
	case "pagerduty":
		return eventsv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_PAGERDUTY
	}
	return eventsv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK
}

func defaultRand(n int64) int64 { return rand.Int64N(n) }

// handle makes one record done, or returns errStopping on shutdown.
func (w *worker) handle(ctx context.Context, r *kgo.Record) error {
	ev, err := decodeDispatchEvent(r)
	if err != nil {
		var de *decodeError
		if errors.As(err, &de) {
			return w.quarantine(ctx, r, de.reason, de.eventID, de.tenantID)
		}
		return w.quarantine(ctx, r, reasonDecodeError, "", "")
	}
	attrs := []any{"tenant_id", ev.TenantID, "notification_id", ev.NotificationID, "event_id", ev.EventID, "channel_id", ev.ChannelID,
		"channel_type", ev.ChannelType, "attempt_number", ev.Attempt, "trace_id", ev.TraceID}

	// Tx A, retried on transient failures and re-evaluated while a live
	// claim is held elsewhere.
	var c *claim
	backoff := w.backoffMin
	var claimWait, claimWaited time.Duration
	for attempt := 1; ; attempt++ {
		outcome, cl, note, remaining, err := w.claimTx(context.WithoutCancel(ctx), ev)
		if err == nil {
			switch outcome {
			case claimNoop:
				w.log.Info("dispatch event is a no-op", append(attrs, "event", "dispatch_noop", "reason", note)...)
				return nil
			case claimFinalized:
				w.log.Warn("dispatch failed permanently without sending", append(attrs, "event", "notification_failed_permanent", "result_code", note)...)
				return nil
			case claimBusy:
				if remaining > maxClaimTTL+claimSkew || claimWaited > maxClaimWait {
					// No compliant worker sets such a claim, or it never
					// ends: keep the evidence instead of waiting forever
					// or sending concurrently.
					w.log.Error("live claim outside the permitted bounds; quarantining", append(attrs, "event", "dispatch_claim_anomaly",
						"claim_remaining_ms", remaining.Milliseconds(), "waited_ms", claimWaited.Milliseconds())...)
					return w.quarantine(ctx, r, "claim_anomaly", ev.EventID, ev.TenantID)
				}
				claimWait = nextClaimWait(claimWait, w.claimPoll, w.claimPollMax, remaining)
				if claimWaited == 0 {
					w.log.Info("dispatch claimed elsewhere; waiting for the claim to be recorded or to expire", append(attrs, "event", "dispatch_claim_wait",
						"claim_remaining_ms", remaining.Milliseconds())...)
				}
				if w.sleep(ctx, claimWait) != nil {
					return errStopping
				}
				claimWaited += claimWait
				continue
			}
			c = cl
			break
		}
		retryable, reason := classify(err)
		if !retryable {
			return w.quarantine(ctx, r, reason, ev.EventID, ev.TenantID)
		}
		w.log.Warn("transient failure; dispatch will be retried", append(attrs, "event", "transient_failure", "stage", "claim",
			"attempt", attempt, "retry_in", backoff.String(), "error", errorClass(err))...)
		if w.sleep(ctx, backoff) != nil {
			return errStopping
		}
		backoff = min(backoff*2, w.backoffMax)
	}

	start := time.Now()
	// The send is not canceled by shutdown: it finishes within its own
	// timeout (or the process is killed and the claim expires).
	res := w.send(context.WithoutCancel(ctx), ev, c)
	attrs = append(attrs, "result_code", res.Code, "duration_ms", time.Since(start).Milliseconds())
	if w.afterSend != nil {
		if err := w.afterSend(ev, res); err != nil {
			return errStopping
		}
	}

	backoff = w.backoffMin
	for attempt := 1; ; attempt++ {
		status, err := w.recordTx(context.WithoutCancel(ctx), ev, res)
		if err == nil {
			switch status {
			case "delivered":
				w.log.Info("notification delivered", append(attrs, "event", "notification_delivered")...)
			case "failed_permanent":
				w.log.Warn("notification failed permanently", append(attrs, "event", "notification_failed_permanent")...)
			case "dead_lettered":
				w.log.Error("notification attempts exhausted; dead-lettered", append(attrs, "event", "notification_dead_lettered")...)
			case "pending":
				w.log.Info("notification send failed transiently; retry scheduled", append(attrs, "event", "notification_retry_scheduled")...)
			default:
				w.log.Info("delivery result superseded; not recorded", append(attrs, "event", "dispatch_noop", "reason", "claim_superseded")...)
			}
			return nil
		}
		retryable, reason := classify(err)
		if !retryable {
			return w.quarantine(ctx, r, reason, ev.EventID, ev.TenantID)
		}
		w.log.Warn("transient failure; delivery result will be recorded on retry", append(attrs, "event", "transient_failure", "stage", "record",
			"attempt", attempt, "retry_in", backoff.String(), "error", errorClass(err))...)
		if w.sleep(ctx, backoff) != nil {
			// Not recorded: the claim expires and the record is redelivered.
			return errStopping
		}
		backoff = min(backoff*2, w.backoffMax)
	}
}

func (w *worker) quarantine(ctx context.Context, r *kgo.Record, reason, eventID, tenantID string) error {
	backoff := w.backoffMin
	for attempt := 1; ; attempt++ {
		qctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), w.dbTimeout)
		err := insertQuarantine(qctx, w.pool, r.Topic, r.Partition, r.Offset, reason, r.Value, eventID, tenantID)
		cancel()
		if err == nil {
			w.log.Error("dispatch record quarantined", "event", "notification_quarantined", "source", quarantineSource, "topic", r.Topic,
				"partition", r.Partition, "offset", r.Offset, "reason", reason, "event_id", eventID)
			return nil
		}
		w.log.Warn("quarantine failed; offset not committed, retrying", "event", "transient_failure", "stage", "quarantine",
			"attempt", attempt, "retry_in", backoff.String(), "error", errorClass(err))
		if w.sleep(ctx, backoff) != nil {
			return errStopping
		}
		backoff = min(backoff*2, w.backoffMax)
	}
}
