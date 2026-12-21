package main

// Outbox relay (ADR-0008 D11): publishes alert_event_outbox rows to
// alerts.triggered as fddp_alert_relay, which may read every tenant's rows
// and update only the delivery columns.
//
// Each row is handled in its own transaction: lock the next deliverable row
// in (attempts, seq) order with FOR UPDATE SKIP LOCKED (concurrent relays
// never hold the same row), produce it with acks=all, and record the
// outcome. A row is marked published only after the broker acknowledged
// it; a crash between the acknowledgement and the mark re-publishes the
// row with the SAME event_id (consumers deduplicate on it). Delivery is
// at-least-once, never exactly-once. A row that can never be delivered is
// quarantined in place (quarantined_at) and skipped; any other failure is
// transient: the row's attempts grow, the pass stops and the relay backs
// off. Evaluation never waits for the relay.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/feature-drift-platform/workers/alert-engine/gen/eventsv1"
)

type producer interface {
	Produce(ctx context.Context, rec *kgo.Record) error
}

type relay struct {
	db       *pgxpool.Pool
	prod     producer
	log      *slog.Logger
	interval time.Duration
	timeout  time.Duration
	maxIdle  time.Duration

	// crashAfterProduce, when set (tests only), runs after a successful
	// produce and before the row is marked; returning an error rolls the
	// row's transaction back exactly as a crash would.
	crashAfterProduce func() error
}

var errRowSpecific = errors.New("row-specific delivery failure")

// alertRecordKey: lowercase hex SHA-256 of lower(tenant) ":" lower(model) —
// the tenant-aware partition-key convention of EDD §17.2.
func alertRecordKey(tenantID, modelID string) []byte {
	sum := sha256.Sum256([]byte(strings.ToLower(tenantID) + ":" + strings.ToLower(modelID)))
	return []byte(hex.EncodeToString(sum[:]))
}

type relayCursor struct{ attempts, seq int64 }

// run publishes until ctx is canceled. A pass delivers rows until none is
// left or a transient failure stops it; the relay then waits interval
// (doubling after consecutive failing passes, up to maxIdle).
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
		if published > 0 && failed == 0 && err == nil {
			continue // more may be waiting
		}
		if sleepCtx(ctx, wait) != nil {
			return nil
		}
	}
}

// pass delivers deliverable rows in (attempts, seq) order, each at most
// once per pass. It stops at the first transient failure.
func (r *relay) pass(ctx context.Context) (published, failed int, err error) {
	var cur relayCursor
	for ctx.Err() == nil {
		found, at, derr, err := r.processNext(ctx, cur)
		if err != nil {
			return published, failed, err
		}
		if !found {
			return published, failed, nil
		}
		cur = at
		switch {
		case derr == nil:
			published++
		case errors.Is(derr, errRowSpecific):
			// quarantined; continue with the next row
		default:
			failed++
			return published, failed, nil
		}
	}
	return published, failed, nil
}

func (r *relay) processNext(ctx context.Context, cur relayCursor) (found bool, at relayCursor, deliveryErr, err error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return false, at, nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var seq, attempts int64
	var eventID, tenantID, alertID string
	var payload []byte
	err = tx.QueryRow(ctx, `SELECT seq, event_id::text, tenant_id::text, alert_id::text, payload, attempts
		  FROM alert_event_outbox
		 WHERE published_at IS NULL AND quarantined_at IS NULL AND (attempts, seq) > ($1, $2)
		 ORDER BY attempts, seq LIMIT 1 FOR UPDATE SKIP LOCKED`, cur.attempts, cur.seq).Scan(
		&seq, &eventID, &tenantID, &alertID, &payload, &attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, at, nil, nil
	}
	if err != nil {
		return false, at, nil, err
	}
	at = relayCursor{attempts: attempts, seq: seq}
	attrs := []any{"event_id", eventID, "tenant_id", tenantID, "alert_id", alertID, "seq", seq}

	derr := r.deliver(ctx, eventID, tenantID, alertID, payload)
	if derr == nil && r.crashAfterProduce != nil {
		if cerr := r.crashAfterProduce(); cerr != nil {
			return true, at, cerr, nil // rolled back: the row stays unpublished
		}
	}
	switch {
	case errors.Is(derr, errRowSpecific):
		r.log.Error("alert event can never be delivered; quarantined in alert_event_outbox", append(attrs, "event", "outbox_row_quarantined", "error", errorClass(derr))...)
		if _, err := tx.Exec(ctx, `UPDATE alert_event_outbox SET attempts = attempts + 1, last_error = $2, quarantined_at = now() WHERE seq = $1`,
			seq, bounded(errorClass(derr))); err != nil {
			return true, at, derr, err
		}
	case derr != nil:
		r.log.Warn("alert event not published; will be retried", append(attrs, "event", "transient_failure", "stage", "publish", "error", errorClass(derr))...)
		if _, err := tx.Exec(ctx, `UPDATE alert_event_outbox SET attempts = attempts + 1, last_error = $2 WHERE seq = $1`,
			seq, bounded(errorClass(derr))); err != nil {
			return true, at, derr, err
		}
	default:
		if _, err := tx.Exec(ctx, `UPDATE alert_event_outbox SET published_at = now(), last_error = NULL WHERE seq = $1`, seq); err != nil {
			return true, at, nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return true, at, derr, err
	}
	if derr == nil {
		r.log.Info("alert event published", append(attrs, "event", "alert_event_published", "topic", AlertsTopic)...)
	}
	return true, at, derr, nil
}

func bounded(s string) string {
	if len(s) > 512 {
		return s[:512]
	}
	return s
}

// deliver verifies the stored payload and produces it.
func (r *relay) deliver(ctx context.Context, eventID, tenantID, alertID string, payload []byte) error {
	var ev eventsv1.AlertTriggeredEvent
	if err := proto.Unmarshal(payload, &ev); err != nil {
		return fmt.Errorf("%w: undecodable payload", errRowSpecific)
	}
	md := ev.GetMetadata()
	if md == nil || !strings.EqualFold(md.GetEventId(), eventID) || !strings.EqualFold(md.GetTenantId(), tenantID) ||
		!strings.EqualFold(ev.GetAlertId(), alertID) || !isUUID(ev.GetModelId()) {
		return fmt.Errorf("%w: payload does not match its outbox row", errRowSpecific)
	}
	rec := &kgo.Record{Topic: AlertsTopic, Key: alertRecordKey(tenantID, ev.GetModelId()), Value: payload}
	if t := md.GetTraceId(); t != "" {
		rec.Headers = []kgo.RecordHeader{{Key: "trace_id", Value: []byte(t)}}
	}
	pctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	if err := r.prod.Produce(pctx, rec); err != nil {
		if isPermanentProduceError(err) {
			return fmt.Errorf("%w: %w", errRowSpecific, err)
		}
		return err
	}
	return nil
}
