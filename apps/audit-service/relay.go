package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/twmb/franz-go/pkg/kerr"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/feature-drift-platform/apps/audit-service/gen/eventsv1"
)

// TxBeginner is satisfied by *pgxpool.Pool.
type TxBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// errRowSpecific marks a delivery failure that retrying can never fix,
// caused by this row itself: its payload no longer matches its digest, a
// different object already exists at its key, or the broker rejects the
// record as such (too large, invalid). The row is QUARANTINED: kept in
// audit_outbox, unpublished, with attempts, last_error and quarantined_at
// as durable evidence, logged, and skipped by later passes until an
// operator clears quarantined_at. Every other failure is transient (an
// outage): the row's attempts grow, the pass stops and the relay backs off.
var errRowSpecific = errors.New("row-specific delivery failure")

// permanentProduceErrors are broker rejections of one record that a retry
// cannot fix.
var permanentProduceErrors = []error{kerr.MessageTooLarge, kerr.RecordListTooLarge, kerr.InvalidRecord, kerr.CorruptMessage}

func isPermanentProduceError(err error) bool {
	for _, p := range permanentProduceErrors {
		if errors.Is(err, p) {
			return true
		}
	}
	return false
}

// errSimulatedCrash is returned by test hooks to simulate the process
// dying at a given stage: the row transaction is rolled back with no
// bookkeeping, exactly as if the connection had dropped.
var errSimulatedCrash = errors.New("simulated crash")

type outboxRow struct {
	Seq           int64
	EventID       string
	TenantID      string
	Action        string
	ResourceType  string
	ResourceID    string
	ActorSubject  string
	ActorType     string
	Summary       string
	Payload       []byte
	PayloadSHA256 string
	TraceID       string
	OccurredAt    time.Time
}

// objectKey is the deterministic storage key of an event's payload:
// audit/<tenant_id>/<yyyy>/<mm>/<dd>/<event_id>.json (UTC date of
// occurred_at). Same event → same key, so re-delivery is idempotent.
func objectKey(tenantID, eventID string, occurredAt time.Time) string {
	u := occurredAt.UTC()
	return fmt.Sprintf("audit/%s/%04d/%02d/%02d/%s.json", tenantID, u.Year(), int(u.Month()), u.Day(), eventID)
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// relay moves audit_outbox rows to object storage and Kafka. It runs as
// fddp_audit_relay, which may read every tenant's outbox rows and update
// only published_at, attempts and last_error.
type relay struct {
	db              TxBeginner
	store           ObjectStore
	pub             Publisher
	batch           int
	poll            time.Duration
	uploadTimeout   time.Duration
	deliveryTimeout time.Duration
	logf            func(format string, args ...any)
	sleep           func(ctx context.Context, d time.Duration) error
	backoffInitial  time.Duration
	backoffMax      time.Duration

	// Test hooks, nil in production. Returning errSimulatedCrash from one
	// abandons the row exactly as a process crash would.
	afterPut     func(row outboxRow) error
	afterPublish func(row outboxRow) error
}

func newRelay(cfg config, db TxBeginner, store ObjectStore, pub Publisher) *relay {
	return &relay{
		db: db, store: store, pub: pub,
		batch: cfg.RelayBatchSize, poll: cfg.RelayPollInterval,
		uploadTimeout: cfg.UploadTimeout, deliveryTimeout: cfg.DeliveryTimeout,
		logf: log.Printf, sleep: sleepCtx,
		backoffInitial: relayBackoffInitial, backoffMax: relayBackoffMax,
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// run loops until ctx ends: drain the backlog, idle for the poll interval
// when it is empty, and back off (1 s doubling to 30 s) after failures.
func (r *relay) run(ctx context.Context) error {
	backoff := r.backoffInitial
	for ctx.Err() == nil {
		published, failed, err := r.pass(ctx)
		var wait time.Duration
		switch {
		case err != nil || failed > 0:
			if err != nil && ctx.Err() == nil {
				r.logf("audit-service: relay: pass failed (stage=database): %s; retrying in %s", errorClass(err), backoff)
			}
			wait = backoff
			if backoff *= 2; backoff > r.backoffMax {
				backoff = r.backoffMax
			}
		case published == 0:
			backoff = r.backoffInitial
			wait = r.poll
		default:
			backoff = r.backoffInitial
			continue
		}
		if r.sleep(ctx, wait) != nil {
			break
		}
	}
	return nil
}

// pass processes up to batch deliverable rows (unpublished, not
// quarantined) ordered by (attempts, seq), one transaction per row. A row
// that keeps failing for a transient reason therefore moves behind newer
// rows instead of starving them. A row-specific failure quarantines the row
// and the pass continues; a transient failure ends the pass early.
func (r *relay) pass(ctx context.Context) (published, failed int, err error) {
	cur := cursor{attempts: -1}
	seen := map[int64]bool{}
	for i := 0; i < r.batch && ctx.Err() == nil; i++ {
		found, next, derr, err := r.processNext(ctx, cur)
		if err != nil {
			return published, failed, err
		}
		if !found || seen[next.seq] {
			break
		}
		seen[next.seq] = true
		cur = next
		if derr == nil {
			published++
			continue
		}
		failed++
		if !errors.Is(derr, errRowSpecific) {
			break
		}
	}
	return published, failed, nil
}

// cursor is the (attempts, seq) position of the last row a pass visited.
type cursor struct{ attempts, seq int64 }

// processNext locks the next deliverable row after cur in (attempts, seq)
// order (FOR UPDATE SKIP LOCKED, so concurrent relays never hold the same
// row), delivers it, and records the outcome in the same transaction. The
// row is marked published only after the object is stored and Kafka
// acknowledged the event; a crash before that leaves it unpublished.
func (r *relay) processNext(ctx context.Context, cur cursor) (found bool, at cursor, deliveryErr error, err error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return false, cursor{}, nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	var row outboxRow
	var attempts int64
	err = tx.QueryRow(ctx, `SELECT seq, event_id::text, tenant_id::text, action, resource_type, resource_id,
		actor_subject, actor_type, summary, payload, payload_sha256, trace_id, occurred_at, attempts
		FROM audit_outbox
		WHERE published_at IS NULL AND quarantined_at IS NULL AND (attempts, seq) > ($1, $2)
		ORDER BY attempts, seq LIMIT 1 FOR UPDATE SKIP LOCKED`, cur.attempts, cur.seq).Scan(
		&row.Seq, &row.EventID, &row.TenantID, &row.Action, &row.ResourceType, &row.ResourceID,
		&row.ActorSubject, &row.ActorType, &row.Summary, &row.Payload, &row.PayloadSHA256, &row.TraceID, &row.OccurredAt, &attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, cursor{}, nil, nil
	}
	if err != nil {
		return false, cursor{}, nil, err
	}
	at = cursor{attempts: attempts, seq: row.Seq}

	stage, derr := r.deliver(ctx, row)
	if errors.Is(derr, errSimulatedCrash) {
		return true, at, derr, nil // rolled back by the deferred Rollback
	}
	switch {
	case errors.Is(derr, errRowSpecific):
		msg := fmt.Sprintf("%s: %s", stage, errorClass(derr))
		r.logf("audit-service: relay: event %s seq %d QUARANTINED (stage=%s): %s; kept in audit_outbox for investigation", row.EventID, row.Seq, stage, errorClass(derr))
		if _, err := tx.Exec(ctx, `UPDATE audit_outbox SET attempts = attempts + 1, last_error = $2, quarantined_at = now() WHERE seq = $1`, row.Seq, msg); err != nil {
			return true, at, derr, err
		}
	case derr != nil:
		msg := fmt.Sprintf("%s: %s", stage, errorClass(derr))
		r.logf("audit-service: relay: event %s seq %d not published (stage=%s): %s", row.EventID, row.Seq, stage, errorClass(derr))
		if _, err := tx.Exec(ctx, `UPDATE audit_outbox SET attempts = attempts + 1, last_error = $2 WHERE seq = $1`, row.Seq, msg); err != nil {
			return true, at, derr, err
		}
	default:
		if _, err := tx.Exec(ctx, `UPDATE audit_outbox SET published_at = now(), last_error = NULL WHERE seq = $1`, row.Seq); err != nil {
			return true, at, nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return true, at, derr, err
	}
	return true, at, derr, nil
}

// deliver stores the payload object (idempotently, never overwriting
// different bytes) and publishes the event. It returns the failing stage.
func (r *relay) deliver(ctx context.Context, row outboxRow) (stage string, err error) {
	if sha256Hex(row.Payload) != row.PayloadSHA256 {
		return "verify", fmt.Errorf("%w: outbox payload does not match payload_sha256", errRowSpecific)
	}
	key := objectKey(row.TenantID, row.EventID, row.OccurredAt)

	octx, cancel := context.WithTimeout(ctx, r.uploadTimeout)
	existing, found, err := r.store.Get(octx, key)
	cancel()
	if err != nil {
		return "object_get", err
	}
	if found {
		if sha256Hex(existing) != row.PayloadSHA256 {
			return "object_verify", fmt.Errorf("%w: existing object differs from the outbox payload; refusing to overwrite", errRowSpecific)
		}
	} else {
		octx, cancel := context.WithTimeout(ctx, r.uploadTimeout)
		err := r.store.Put(octx, key, row.Payload, row.PayloadSHA256)
		cancel()
		if err != nil {
			return "object_put", err
		}
	}
	if r.afterPut != nil {
		if err := r.afterPut(row); err != nil {
			return "object_put", err
		}
	}

	value, err := proto.Marshal(toAuditEvent(row, key))
	if err != nil {
		return "encode", fmt.Errorf("%w: %v", errRowSpecific, err)
	}
	headers := map[string]string{}
	if row.TraceID != "" {
		headers["trace_id"] = row.TraceID
	}
	pctx, cancel := context.WithTimeout(ctx, r.deliveryTimeout)
	err = r.pub.Publish(pctx, []byte(row.TenantID), value, headers)
	cancel()
	if err != nil {
		if isPermanentProduceError(err) {
			return "kafka_produce", fmt.Errorf("%w: broker rejected the record: %v", errRowSpecific, err)
		}
		return "kafka_produce", err
	}
	if r.afterPublish != nil {
		if err := r.afterPublish(row); err != nil {
			return "kafka_produce", err
		}
	}
	return "", nil
}

func toAuditEvent(row outboxRow, key string) *eventsv1.AuditEvent {
	return &eventsv1.AuditEvent{
		Metadata: &eventsv1.EventMetadata{
			EventId: row.EventID, TenantId: row.TenantID, TraceId: row.TraceID,
			OccurredAt: timestamppb.New(row.OccurredAt),
		},
		ActorId:       row.ActorSubject,
		Action:        row.Action,
		ResourceType:  row.ResourceType,
		ResourceId:    row.ResourceID,
		Summary:       row.Summary,
		PayloadRef:    key,
		ActorType:     row.ActorType,
		PayloadSha256: row.PayloadSHA256,
	}
}
