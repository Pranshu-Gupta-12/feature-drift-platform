package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/feature-drift-platform/apps/audit-service/gen/eventsv1"
)

var (
	uuidPattern     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	actionPattern   = regexp.MustCompile(`^[a-z][a-z_]*\.[a-z][a-z_]*$`)
	resourcePattern = regexp.MustCompile(`^[a-z][a-z_]*$`)
	sha256Pattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	tracePattern    = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	actorTypes      = map[string]bool{"oidc": true, "api_key": true, "system": true}
)

// errMalformed marks an event the sink can never store. It is quarantined
// durably (audit_sink_quarantine), logged with coordinates and reason only
// (never content), counted, and only then is its offset committed, so it
// can neither stall the partition nor disappear without evidence.
var errMalformed = errors.New("malformed audit event")

// storedEvent is a validated AuditEvent, ready to insert.
type storedEvent struct {
	EventID, TenantID, TraceID         string
	OccurredAt                         time.Time
	ActorSubject, ActorType            string
	Action, ResourceType, ResourceID   string
	Summary, PayloadRef, PayloadSHA256 string
}

func textOK(s string, max int) bool {
	if s == "" || len(s) > max || !utf8.ValidString(s) {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] == 0 {
			return false
		}
	}
	return true
}

// decodeAuditEvent decodes and validates one record value with the same
// rules packages/audit and the audit_outbox CHECK constraints apply.
func decodeAuditEvent(b []byte) (storedEvent, error) {
	var ev eventsv1.AuditEvent
	if err := proto.Unmarshal(b, &ev); err != nil {
		return storedEvent{}, fmt.Errorf("%w: undecodable protobuf", errMalformed)
	}
	md := ev.GetMetadata()
	if md == nil {
		return storedEvent{}, fmt.Errorf("%w: missing metadata", errMalformed)
	}
	s := storedEvent{
		EventID: md.GetEventId(), TenantID: md.GetTenantId(), TraceID: md.GetTraceId(),
		ActorSubject: ev.GetActorId(), ActorType: ev.GetActorType(),
		Action: ev.GetAction(), ResourceType: ev.GetResourceType(), ResourceID: ev.GetResourceId(),
		Summary: ev.GetSummary(), PayloadRef: ev.GetPayloadRef(), PayloadSHA256: ev.GetPayloadSha256(),
	}
	switch {
	case !uuidPattern.MatchString(s.EventID):
		return storedEvent{}, fmt.Errorf("%w: event_id is not a lower-case UUID", errMalformed)
	case !uuidPattern.MatchString(s.TenantID):
		return storedEvent{}, fmt.Errorf("%w: tenant_id is not a lower-case UUID", errMalformed)
	case md.GetOccurredAt() == nil || md.GetOccurredAt().CheckValid() != nil:
		return storedEvent{}, fmt.Errorf("%w: occurred_at missing or invalid", errMalformed)
	case s.TraceID != "" && !tracePattern.MatchString(s.TraceID):
		return storedEvent{}, fmt.Errorf("%w: invalid trace_id", errMalformed)
	case !actionPattern.MatchString(s.Action) || len(s.Action) > 64:
		return storedEvent{}, fmt.Errorf("%w: invalid action", errMalformed)
	case !resourcePattern.MatchString(s.ResourceType) || len(s.ResourceType) > 64:
		return storedEvent{}, fmt.Errorf("%w: invalid resource_type", errMalformed)
	case !textOK(s.ResourceID, 128):
		return storedEvent{}, fmt.Errorf("%w: invalid resource_id", errMalformed)
	case !textOK(s.ActorSubject, 256):
		return storedEvent{}, fmt.Errorf("%w: invalid actor_id", errMalformed)
	case !actorTypes[s.ActorType]:
		return storedEvent{}, fmt.Errorf("%w: invalid actor_type", errMalformed)
	case !textOK(s.Summary, 512):
		return storedEvent{}, fmt.Errorf("%w: invalid summary", errMalformed)
	case !sha256Pattern.MatchString(s.PayloadSHA256):
		return storedEvent{}, fmt.Errorf("%w: invalid payload_sha256", errMalformed)
	}
	s.OccurredAt = md.GetOccurredAt().AsTime()
	if s.PayloadRef != objectKey(s.TenantID, s.EventID, s.OccurredAt) {
		return storedEvent{}, fmt.Errorf("%w: payload_ref does not match the event's object key", errMalformed)
	}
	return s, nil
}

// committer commits consumed records (offset = highest + 1 per partition).
type committer interface {
	CommitRecords(ctx context.Context, rs ...*kgo.Record) error
}

// pollClient is the subset of *kgo.Client the run loop needs.
type pollClient interface {
	PollFetches(ctx context.Context) kgo.Fetches
	AllowRebalance()
}

// sink stores audit events in audit_log_pointers as fddp_audit_writer,
// through the 0031 definer functions (Task 30: no table privilege).
type sink struct {
	db             TxBeginner
	topic          string
	logf           func(format string, args ...any)
	sleep          func(ctx context.Context, d time.Duration) error
	backoffInitial time.Duration
	backoffMax     time.Duration
	commitTimeout  time.Duration
	pollWait       time.Duration

	// skipped counts records quarantined in audit_sink_quarantine.
	stored, duplicates, skipped atomic.Int64

	// Test hook, nil in production: called inside the transaction just
	// before COMMIT. Returning an error aborts the transaction.
	beforeCommit func(ev storedEvent) error
}

func newSink(cfg config, db TxBeginner) *sink {
	return &sink{
		db: db, topic: cfg.Topic, logf: log.Printf, sleep: sleepCtx,
		backoffInitial: sinkBackoffInitial, backoffMax: sinkBackoffMax,
		commitTimeout: cfg.DeliveryTimeout, pollWait: time.Second,
	}
}

// store inserts one event. inserted=false means the event_id was already
// stored (re-delivery), which is success.
func (s *sink) store(ctx context.Context, ev storedEvent) (inserted bool, err error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	// Task 30 (0031): the writer's login has no table privilege; the
	// definer function resolves the OIDC actor among the tenant's users and
	// inserts the pointer (false: the event_id was already stored).
	err = tx.QueryRow(ctx, `SELECT audit_pointer_add($1::uuid, $2, $3, $4::uuid, $5, $6, $7, $8, $9, $10, $11)`,
		ev.TenantID, ev.PayloadRef, ev.Summary, ev.EventID, ev.Action, ev.ResourceType, ev.ResourceID,
		ev.ActorSubject, ev.ActorType, ev.PayloadSHA256, ev.OccurredAt).Scan(&inserted)
	if err != nil {
		return false, err
	}
	if s.beforeCommit != nil {
		if err := s.beforeCommit(ev); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return inserted, nil
}

// maxQuarantineValue is the most of a record value kept as evidence
// (audit_sink_quarantine.record_value; Kafka's default message limit).
const maxQuarantineValue = 1 << 20

// quarantine durably records a record the sink can never store, in its own
// transaction, retrying database failures until it commits or ctx ends.
// Only after it returns nil may the record's offset be committed, so no
// record disappears without evidence. Re-quarantining the same record
// (same topic/partition/offset and bytes) after a redelivery is a no-op.
func (s *sink) quarantine(ctx context.Context, rec *kgo.Record, reason string, ev *storedEvent) error {
	value := rec.Value
	sum := sha256Hex(value)
	if len(value) > maxQuarantineValue {
		value = value[:maxQuarantineValue]
		reason += " (record value truncated to 1 MiB; record_sha256 covers the full value)"
	}
	if len(reason) > 512 {
		reason = reason[:509] + "..."
		for !utf8.ValidString(reason) {
			reason = reason[:len(reason)-4] + "..."
		}
	}
	var eventID, tenantID *string
	if ev != nil {
		eventID, tenantID = &ev.EventID, &ev.TenantID
	}
	backoff := s.backoffInitial
	for {
		err := func() error {
			tx, err := s.db.Begin(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
			if _, err := tx.Exec(ctx, `SELECT audit_sink_quarantine_add($1, $2, $3, $4, $5, $6, $7, $8)`,
				rec.Topic, rec.Partition, rec.Offset, reason, value, sum, eventID, tenantID); err != nil {
				return err
			}
			return tx.Commit(ctx)
		}()
		if err == nil {
			s.skipped.Add(1)
			s.logf("audit-service: sink: QUARANTINED record %s/%d@%d: %s", rec.Topic, rec.Partition, rec.Offset, reason)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.logf("audit-service: sink: record %s/%d@%d could not be quarantined (stage=database): %s; retrying in %s (offset not committed)",
			rec.Topic, rec.Partition, rec.Offset, errorClass(err), backoff)
		if err := s.sleep(ctx, backoff); err != nil {
			return err
		}
		if backoff *= 2; backoff > s.backoffMax {
			backoff = s.backoffMax
		}
	}
}

// handleRecord stores one record, retrying transient database failures
// with backoff until it succeeds or ctx ends. A record that can never be
// stored — undecodable, invalid, or refused by a permanent database error
// such as an unknown tenant — is quarantined durably instead. It returns
// nil when the record is done (stored, duplicate or quarantined) and its
// offset may be committed.
func (s *sink) handleRecord(ctx context.Context, rec *kgo.Record) error {
	ev, err := decodeAuditEvent(rec.Value)
	if err != nil {
		return s.quarantine(ctx, rec, errorClass(err), nil)
	}
	backoff := s.backoffInitial
	for {
		inserted, err := s.store(ctx, ev)
		if err == nil {
			if inserted {
				s.stored.Add(1)
			} else {
				s.duplicates.Add(1)
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if permanentDBError(err) {
			return s.quarantine(ctx, rec, "permanent database error: "+errorClass(err), &ev)
		}
		s.logf("audit-service: sink: event %s at %s/%d@%d not stored (stage=database): %s; retrying in %s",
			ev.EventID, rec.Topic, rec.Partition, rec.Offset, errorClass(err), backoff)
		if err := s.sleep(ctx, backoff); err != nil {
			return err
		}
		if backoff *= 2; backoff > s.backoffMax {
			backoff = s.backoffMax
		}
	}
}

// permanentDBError reports SQLSTATE classes 22 (data exception) and 23
// (integrity constraint violation): retrying the same event cannot
// succeed. Everything else (connection loss, privilege errors after a
// misconfiguration, serialization failures) is retried.
func permanentDBError(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && (strings.HasPrefix(pe.Code, "22") || strings.HasPrefix(pe.Code, "23"))
}

// run is the poll loop. Offsets are committed only for records whose
// database transaction committed (or that were skipped as malformed), and
// only after that commit. It returns nil on a clean shutdown.
func (s *sink) run(ctx context.Context, cl pollClient, cm committer) error {
	for ctx.Err() == nil {
		pctx, cancel := context.WithTimeout(ctx, s.pollWait)
		fetches := cl.PollFetches(pctx)
		cancel()
		if fetches.IsClientClosed() {
			return nil
		}
		fetches.EachError(func(topic string, p int32, err error) {
			if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
				s.logf("audit-service: sink: fetch error %s/%d: %s", topic, p, errorClass(err))
			}
		})
		var done []*kgo.Record
		fetches.EachRecord(func(r *kgo.Record) {
			if ctx.Err() != nil || r.Topic != s.topic {
				return
			}
			if err := s.handleRecord(ctx, r); err == nil {
				done = append(done, r)
			}
		})
		if len(done) > 0 {
			// A partition's records arrive in order and processing stops
			// only on shutdown, so done is a per-partition prefix.
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.commitTimeout)
			if err := cm.CommitRecords(cctx, done...); err != nil {
				s.logf("audit-service: sink: offset commit failed (records will be re-delivered and deduplicated): %s", errorClass(err))
			}
			cancel()
		}
		cl.AllowRebalance()
	}
	return nil
}
