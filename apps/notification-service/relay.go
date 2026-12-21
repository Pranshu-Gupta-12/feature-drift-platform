package main

// Outbox relay (approved scope §7.3): publishes notification_outbox rows
// to notifications.dispatch as fddp_notification_relay, which reads every
// tenant's rows (ids only) and may update only the delivery columns.
//
//	Tx L1   select due rows (published_at IS NULL, quarantined_at IS NULL,
//	        available_at <= now()) in (available_at, seq) order; commit.
//	Produce each row with acks=all — NO transaction is open.
//	Tx L2   mark published_at (only if still unpublished).
//
// Producing happens before marking, so a crash between the broker ack and
// Tx L2 re-publishes the row with the SAME event id (UUIDv5 of
// notification_id and attempt number); the worker's attempt check makes the
// duplicate a no-op. No row lock is held across the produce, so two relay
// instances may both publish a row: delivery to Kafka is at-least-once,
// never exactly-once. A failed produce increments attempts / last_error
// and stops the pass (rows behind it wait, preserving order). A row that
// can never be delivered (undecodable or inconsistent payload, or a
// permanent broker rejection — ADR-0008 D15) is quarantined in place
// (quarantined_at) and skipped.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/feature-drift-platform/apps/notification-service/gen/eventsv1"
	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

const relayBatch = 100

type relay struct {
	db       *pgxpool.Pool
	prod     producer
	log      *slog.Logger
	interval time.Duration
	timeout  time.Duration // produce timeout
	dbTO     time.Duration
	maxIdle  time.Duration

	// crashAfterProduce, when set (tests only), runs after a successful
	// produce and before Tx L2; a non-nil error skips the mark exactly as
	// a crash would.
	crashAfterProduce func() error
}

var errRowSpecific = errors.New("row-specific delivery failure")

type outboxRow struct {
	seq            int64
	eventID        string
	tenantID       string
	notificationID string
	attempt        int
	payload        []byte
}

func (r *relay) run(ctx context.Context) error {
	wait := r.interval
	for {
		published, failed, err := r.pass(ctx)
		if ctx.Err() != nil {
			return nil
		}
		switch {
		case err != nil:
			r.log.Warn("relay pass failed", "event", "transient_failure", "stage", "relay", "error", errorClass(err))
			wait = min(wait*2, r.maxIdle)
		case failed > 0:
			wait = min(wait*2, r.maxIdle)
		default:
			wait = r.interval
		}
		if published >= relayBatch && failed == 0 && err == nil {
			continue // a full batch: more may be due
		}
		if sleepCtx(ctx, wait) != nil {
			return nil
		}
	}
}

// pass runs one Tx L1 and delivers the selected rows in order, stopping at
// the first transient failure.
func (r *relay) pass(ctx context.Context) (published, failed int, err error) {
	rows, err := r.due(ctx)
	if err != nil {
		return 0, 0, err
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			return published, failed, nil
		}
		derr := r.deliver(ctx, row)
		if derr == nil && r.crashAfterProduce != nil {
			if cerr := r.crashAfterProduce(); cerr != nil {
				return published, failed + 1, nil
			}
		}
		attrs := []any{"event_id", row.eventID, "tenant_id", row.tenantID, "notification_id", row.notificationID,
			"attempt_number", row.attempt, "seq", row.seq}
		switch {
		case derr == nil:
			if err := r.exec(ctx, `UPDATE notification_outbox SET published_at = now(), last_error = NULL
				WHERE seq = $1 AND published_at IS NULL`, row.seq); err != nil {
				return published, failed, err
			}
			published++
			r.log.Info("dispatch event published", append(attrs, "event", "dispatch_event_published", "topic", DispatchTopic)...)
		case errors.Is(derr, errRowSpecific):
			r.log.Error("dispatch event can never be delivered; quarantined in notification_outbox",
				append(attrs, "event", "notification_quarantined", "source", "relay", "error", errorClass(derr))...)
			if err := r.exec(ctx, `UPDATE notification_outbox SET attempts = attempts + 1, last_error = $2, quarantined_at = now()
				WHERE seq = $1 AND published_at IS NULL`, row.seq, bounded(relayErrorText(derr))); err != nil {
				return published, failed, err
			}
		default:
			r.log.Warn("dispatch event not published; will be retried", append(attrs, "event", "transient_failure", "stage", "publish", "error", errorClass(derr))...)
			if err := r.exec(ctx, `UPDATE notification_outbox SET attempts = attempts + 1, last_error = $2
				WHERE seq = $1 AND published_at IS NULL`, row.seq, bounded(relayErrorText(derr))); err != nil {
				return published, failed, err
			}
			return published, failed + 1, nil
		}
	}
	return published, failed, nil
}

// due is Tx L1 (a single statement; the transaction ends before any
// produce).
func (r *relay) due(ctx context.Context) ([]outboxRow, error) {
	qctx, cancel := context.WithTimeout(ctx, r.dbTO)
	defer cancel()
	rs, err := r.db.Query(qctx, `SELECT seq, event_id::text, tenant_id::text, notification_id::text, attempt_number, payload
		  FROM notification_outbox
		 WHERE published_at IS NULL AND quarantined_at IS NULL AND available_at <= now()
		 ORDER BY available_at, seq LIMIT $1`, relayBatch)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []outboxRow
	for rs.Next() {
		var o outboxRow
		if err := rs.Scan(&o.seq, &o.eventID, &o.tenantID, &o.notificationID, &o.attempt, &o.payload); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rs.Err()
}

// exec is Tx L2 (or an attempts/quarantine update): one statement.
func (r *relay) exec(ctx context.Context, sql string, args ...any) error {
	ectx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.dbTO)
	defer cancel()
	_, err := r.db.Exec(ectx, sql, args...)
	return err
}

func bounded(s string) string {
	if len(s) > 512 {
		return s[:512]
	}
	return s
}

// relayErrorText is the classified, value-free text stored in last_error.
func relayErrorText(err error) string {
	switch {
	case errors.Is(err, errRowSpecific):
		return "permanent: " + strings.TrimPrefix(err.Error(), errRowSpecific.Error()+": ")
	case errors.Is(err, context.DeadlineExceeded):
		return "transient: timeout"
	}
	return "transient: produce failed"
}

// deliver checks the stored payload against its row and produces it.
func (r *relay) deliver(ctx context.Context, row outboxRow) error {
	var ev eventsv1.NotificationDispatchEvent
	if err := proto.Unmarshal(row.payload, &ev); err != nil {
		return fmt.Errorf("%w: undecodable payload", errRowSpecific)
	}
	md := ev.GetMetadata()
	if md == nil || !strings.EqualFold(md.GetEventId(), row.eventID) || !strings.EqualFold(md.GetTenantId(), row.tenantID) ||
		!strings.EqualFold(ev.GetNotificationId(), row.notificationID) || int(ev.GetAttemptNumber()) != row.attempt ||
		!delivery.IsUUID(ev.GetNotificationChannelId()) || !delivery.IsUUID(ev.GetAlertId()) ||
		!strings.EqualFold(delivery.DispatchEventID(row.notificationID, row.attempt), row.eventID) {
		return fmt.Errorf("%w: payload does not match its outbox row", errRowSpecific)
	}
	rec := &kgo.Record{Topic: DispatchTopic, Key: delivery.DispatchRecordKey(row.tenantID, ev.GetNotificationChannelId()), Value: row.payload}
	if t := md.GetTraceId(); t != "" && delivery.ValidTraceID(t) {
		rec.Headers = []kgo.RecordHeader{{Key: "trace_id", Value: []byte(t)}}
	}
	pctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	if err := r.prod.Produce(pctx, rec); err != nil {
		if isPermanentProduceError(err) {
			return fmt.Errorf("%w: broker rejected the record", errRowSpecific)
		}
		return err
	}
	return nil
}
