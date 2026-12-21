// Package audit is the producer library of the Platform Audit Capability
// (ADR-0006). A producing service calls Record inside the same tenant
// transaction as its mutation; Record writes exactly one row into
// audit_outbox (migration 0016). apps/audit-service relays outbox rows to
// object storage and the audit.events Kafka topic, and its sink stores
// them in the append-only audit_log_pointers table (migration 0017).
//
// Guarantee G-1: because the outbox row is written in the caller's
// transaction, a committed mutation always has exactly one audit event and
// a rolled-back mutation has none. If Record fails, the caller must return
// the error so its transaction rolls back.
//
// This package deliberately does not import packages/auth-middleware;
// callers map their authenticated principal into Principal.
package audit

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// ActorType records how the actor was authenticated.
type ActorType string

const (
	ActorOIDC   ActorType = "oidc"
	ActorAPIKey ActorType = "api_key"
	ActorSystem ActorType = "system"
)

// Principal identifies who performed the mutation and for which tenant.
// Map it from authmiddleware.Principal: TenantID, Subject and AuthMethod
// ("oidc" or "api_key") are copied as-is. A "system" principal can only be
// built with NewSystemPrincipal.
type Principal struct {
	TenantID   string
	Subject    string
	AuthMethod string
	system     bool
}

// NewSystemPrincipal builds a principal for a mutation performed by the
// platform itself (no human or API key). subject names the component.
func NewSystemPrincipal(tenantID, subject string) Principal {
	return Principal{TenantID: tenantID, Subject: subject, AuthMethod: string(ActorSystem), system: true}
}

// Event describes one successful mutation.
//
//   - Action is "<resource>.<verb>", e.g. "model.created",
//     "model_version.status_updated", "alert_rule.deleted".
//   - Before / After are JSON objects. A verb ending in "created" requires
//     After only; one ending in "deleted" requires Before only; any other
//     verb requires both (the changed fields before and after).
//   - Summary is a short human-readable sentence without secrets.
type Event struct {
	Action       string
	ResourceType string
	ResourceID   string
	Summary      string
	Before       []byte
	After        []byte
}

// Writer is the interface producing services depend on, so tests can use
// audittest.FakeRecorder instead of a database.
type Writer interface {
	Record(ctx context.Context, tx pgx.Tx, p Principal, e Event) (eventID string, err error)
}

var (
	// ErrInvalidEvent: the event or principal failed validation. This is a
	// programming error in the caller (never caused by client input after
	// the caller's own validation); callers return 500 and roll back.
	ErrInvalidEvent = errors.New("audit: invalid event")
	// ErrTenantMismatch: the principal's tenant differs from the
	// transaction's app.tenant_id, or app.tenant_id is unset (G-7).
	ErrTenantMismatch = errors.New("audit: principal tenant does not match the transaction tenant")
	// ErrWrite: the outbox insert or the tenant lookup failed.
	ErrWrite = errors.New("audit: outbox write failed")
	// ErrSensitiveContent (r7) also wraps ErrInvalidEvent. It marks an
	// event refused because a tenant-supplied value (a name, description,
	// schema field, ...) looks like a credential, so services can answer
	// 400 instead of 500: the request, not the service, is at fault.
	ErrSensitiveContent = errors.New("audit: payload contains credential-like content")
)

// Limits (guarantee G-9).
const (
	MaxPayloadBytes  = 64 * 1024
	MaxSummaryBytes  = 512
	MaxResourceID    = 128
	MaxSubjectBytes  = 256
	MaxActionBytes   = 64
	MaxTraceIDLength = 128
)

// Recorder is the production Writer.
type Recorder struct {
	newID func() (string, error)
}

// Option configures a Recorder (tests only).
type Option func(*Recorder)

// WithIDGenerator replaces the UUID generator (tests only).
func WithIDGenerator(f func() (string, error)) Option { return func(r *Recorder) { r.newID = f } }

// NewRecorder returns a Recorder.
func NewRecorder(opts ...Option) *Recorder {
	r := &Recorder{newID: newUUIDv4}
	for _, o := range opts {
		o(r)
	}
	return r
}

type traceKey struct{}

// WithTraceID attaches a trace id to ctx; Record copies it into the event.
// Ids that are not 1–128 characters of [A-Za-z0-9._:-] are ignored.
func WithTraceID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, traceKey{}, id)
}

func traceIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(traceKey{}).(string)
	if !validTraceID(id) {
		return ""
	}
	return id
}

// Record validates p and e, checks that the transaction's tenant context
// equals p.TenantID, and inserts exactly one audit_outbox row in tx.
// Validation happens before any SQL is issued. The insert carries no
// RETURNING clause: producers (fddp_app) have INSERT but no SELECT on
// audit_outbox.
func (r *Recorder) Record(ctx context.Context, tx pgx.Tx, p Principal, e Event) (string, error) {
	actor, err := validatePrincipal(p)
	if err != nil {
		return "", err
	}
	payload, digest, err := validateEvent(e)
	if err != nil {
		return "", err
	}
	if tx == nil {
		return "", fmt.Errorf("%w: nil transaction", ErrInvalidEvent)
	}

	var current string
	if err := tx.QueryRow(ctx, `SELECT coalesce(current_setting('app.tenant_id', true), '')`).Scan(&current); err != nil {
		return "", fmt.Errorf("%w: read tenant context: %v", ErrWrite, err)
	}
	if current == "" || !strings.EqualFold(current, p.TenantID) {
		return "", ErrTenantMismatch
	}

	id, err := r.newID()
	if err != nil {
		return "", fmt.Errorf("%w: generate event id: %v", ErrWrite, err)
	}
	_, err = tx.Exec(ctx,
		`INSERT INTO audit_outbox
		   (event_id, tenant_id, action, resource_type, resource_id,
		    actor_subject, actor_type, summary, payload, payload_sha256, trace_id)
		 VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		id, strings.ToLower(p.TenantID), e.Action, e.ResourceType, e.ResourceID,
		p.Subject, string(actor), e.Summary, payload, digest, traceIDFrom(ctx))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrWrite, err)
	}
	return id, nil
}

// Prepared is one validated audit record, ready to be written by a caller
// that has no INSERT on audit_outbox (Task 31: the alert engine writes it
// through its own definer function, alert_engine_audit_add).
type Prepared struct {
	EventID       string
	TenantID      string
	Action        string
	ResourceType  string
	ResourceID    string
	ActorSubject  string
	ActorType     ActorType
	Summary       string
	Payload       []byte
	PayloadSHA256 string
	TraceID       string
}

// Prepare applies every check Record makes before SQL (principal, registered
// action, field allowlist, credential scan, sizes) and returns the record
// Record would insert, with a new event id. It issues no SQL and does not
// check a transaction tenant: the caller's write path must check the tenant
// itself. Record is unchanged.
func (r *Recorder) Prepare(ctx context.Context, p Principal, e Event) (Prepared, error) {
	actor, err := validatePrincipal(p)
	if err != nil {
		return Prepared{}, err
	}
	payload, digest, err := validateEvent(e)
	if err != nil {
		return Prepared{}, err
	}
	id, err := r.newID()
	if err != nil {
		return Prepared{}, fmt.Errorf("%w: generate event id: %v", ErrWrite, err)
	}
	return Prepared{
		EventID: id, TenantID: strings.ToLower(p.TenantID), Action: e.Action, ResourceType: e.ResourceType,
		ResourceID: e.ResourceID, ActorSubject: p.Subject, ActorType: actor, Summary: e.Summary,
		Payload: payload, PayloadSHA256: digest, TraceID: traceIDFrom(ctx),
	}, nil
}

// newUUIDv4 returns a random RFC 4122 version-4 UUID.
func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
