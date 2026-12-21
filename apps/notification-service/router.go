package main

// Router (approved scope §7.2): consumer group notification-router on
// alerts.triggered. One transaction (Tx R) per record, as the router's login
// (fddp_notification_router), through the 0031 definer functions, each given
// the validated event tenant (Task 30: the login has no table privilege):
//
//  1. the alert must be visible in that context (else quarantine
//     unknown_alert);
//  2. select the tenant's verified, enabled email/webhook channels, and
//     (Task 21) its verified, enabled slack/pagerduty channels that have a
//     stored credential (tenant-wide routing, OD-5 A — every such channel
//     receives every alert of the tenant);
//  3. insert one notification_dispatches row per channel (id =
//     UUIDv5(event_id, channel_id), ON CONFLICT DO NOTHING) and, for each
//     newly inserted row, one attempt-1 notification_outbox row.
//
// Commit, then commit the offset. Database outages and other transient
// errors are retried indefinitely (never quarantined, offset not
// committed); ADR-0008 D15 permanent classes are quarantined. No network
// I/O happens inside Tx R.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kgo"

	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

type router struct {
	pool          *pgxpool.Pool
	log           *slog.Logger
	timeout       time.Duration
	commitTimeout time.Duration
	maxPoll       int
	backoffMin    time.Duration
	backoffMax    time.Duration
	sleep         func(ctx context.Context, d time.Duration) error
	now           func() time.Time
}

type routeResult struct {
	Channels int // routable channels found
	New      int // dispatch rows inserted by this transaction
}

func (rt *router) run(ctx context.Context, cl pollClient) error {
	return consume(ctx, cl, rt.log, rt.maxPoll, func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(ctx), rt.commitTimeout)
	}, rt.handle)
}

// route is Tx R.
func (rt *router) route(ctx context.Context, ev *alertEvent) (routeResult, error) {
	var res routeResult
	snapshot, err := json.Marshal(ev.Snapshot)
	if err != nil {
		return res, invalidRecord("snapshot_encoding")
	}
	err = withEventTenantTx(ctx, rt.pool, rt.timeout, ev.TenantID, func(ctx context.Context, tx pgx.Tx) error {
		res = routeResult{}
		// Task 30 (0031): the router's login has no table privilege; each
		// step is a definer function that checks the event tenant against
		// the stored rows.
		var visible bool
		if err := tx.QueryRow(ctx, `SELECT router_alert_known($1::uuid, $2::uuid)`, ev.TenantID, ev.AlertID).Scan(&visible); err != nil {
			return err
		}
		if !visible {
			return invalidRecord(reasonUnknownAlert)
		}
		rows, err := tx.Query(ctx, `SELECT id, type FROM router_alert_channels($1::uuid, $2::uuid)`, ev.TenantID, ev.AlertID)
		if err != nil {
			return err
		}
		type ch struct{ id, typ string }
		var chans []ch
		for rows.Next() {
			var c ch
			if err := rows.Scan(&c.id, &c.typ); err != nil {
				rows.Close()
				return err
			}
			chans = append(chans, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		res.Channels = len(chans)
		now := rt.now().UTC()
		for _, c := range chans {
			nid := delivery.NotificationID(ev.EventID, c.id)
			eid, payload, err := dispatchPayload(ev.TenantID, ev.TraceID, nid, ev.AlertID, c.id, c.typ, 1, now)
			if err != nil {
				return invalidRecord("payload_encoding")
			}
			// One dispatch row and, when it is new, its attempt-1 outbox row.
			var inserted bool
			if err := tx.QueryRow(ctx, `SELECT router_create_dispatch($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6, $7::jsonb, $8::uuid, $9)`,
				nid, ev.TenantID, ev.AlertID, ev.EventID, c.id, c.typ, snapshot, eid, payload).Scan(&inserted); err != nil {
				return err
			}
			if !inserted {
				continue // redelivery: already routed
			}
			res.New++
		}
		return nil
	})
	return res, err
}

// handle makes one record done, or returns errStopping on shutdown.
func (rt *router) handle(ctx context.Context, r *kgo.Record) error {
	ev, err := decodeAlertEvent(r)
	if err != nil {
		var de *decodeError
		if errors.As(err, &de) {
			return rt.quarantine(ctx, r, de.reason, de.eventID, de.tenantID)
		}
		return rt.quarantine(ctx, r, reasonDecodeError, "", "")
	}
	attrs := append(recordAttrs(r), "event_id", ev.EventID, "tenant_id", ev.TenantID, "alert_id", ev.AlertID, "trace_id", ev.TraceID)
	backoff := rt.backoffMin
	for attempt := 1; ; attempt++ {
		// Not canceled by shutdown: the transaction commits or rolls back
		// within its own timeout.
		res, err := rt.route(context.WithoutCancel(ctx), ev)
		if err == nil {
			if res.Channels == 0 {
				rt.log.Info("alert event has no routable channel", append(attrs, "event", "notification_unrouted")...)
			} else {
				rt.log.Info("alert event routed", append(attrs, "event", "notification_routed", "channels", res.Channels, "new_dispatches", res.New)...)
			}
			return nil
		}
		retryable, reason := classify(err)
		if !retryable {
			return rt.quarantine(ctx, r, reason, ev.EventID, ev.TenantID)
		}
		rt.log.Warn("transient failure; alert event will be retried", append(attrs, "event", "transient_failure", "stage", "route",
			"attempt", attempt, "retry_in", backoff.String(), "error", errorClass(err))...)
		if rt.sleep(ctx, backoff) != nil {
			return errStopping
		}
		backoff = min(backoff*2, rt.backoffMax)
	}
}

// quarantine retries the durable quarantine insert until it succeeds; the
// record is done (and its offset committable) only then.
func (rt *router) quarantine(ctx context.Context, r *kgo.Record, reason, eventID, tenantID string) error {
	backoff := rt.backoffMin
	for attempt := 1; ; attempt++ {
		qctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rt.timeout)
		err := insertQuarantine(qctx, rt.pool, quarantineSourceRouter, r.Topic, r.Partition, r.Offset, reason, r.Value, eventID, tenantID)
		cancel()
		if err == nil {
			rt.log.Error("alert record quarantined", append(recordAttrs(r), "event", "notification_quarantined", "source", quarantineSourceRouter,
				"reason", reason, "event_id", eventID)...)
			return nil
		}
		rt.log.Warn("quarantine failed; offset not committed, retrying", append(recordAttrs(r), "event", "transient_failure", "stage", "quarantine",
			"attempt", attempt, "retry_in", backoff.String(), "error", errorClass(err))...)
		if rt.sleep(ctx, backoff) != nil {
			return errStopping
		}
		backoff = min(backoff*2, rt.backoffMax)
	}
}
