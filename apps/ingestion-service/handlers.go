package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"google.golang.org/protobuf/proto"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// DefaultMaxBodyBytes bounds a single-event request body (1 MiB).
const DefaultMaxBodyBytes int64 = 1 << 20

// notFoundMessage is identical for "does not exist", "belongs to
// another tenant", and "belongs to a different model" so a response can
// never reveal cross-tenant existence.
const notFoundMessage = "model version not found"

// ingestScope is the API-key scope that allows sending predictions (r7).
// Before r7 any valid key could ingest, including a read-only
// "query:read" key; the ingestion fixtures already used "ingest".
const ingestScope = "ingest"

// deprecatedMessage is returned (400) for a version whose status is
// "deprecated" (Task 11): a deprecated version no longer accepts
// predictions.
const deprecatedMessage = "model version is deprecated and no longer accepts predictions"

func hasScope(scopes []string, want string) bool {
	for _, s := range scopes {
		if s == want {
			return true
		}
	}
	return false
}

type handlers struct {
	schemas      *schemaResolver
	publisher    EventPublisher
	labels       EventPublisher // ground_truth.raw (Task 27); nil → 503 on /v1/ground-truth
	batch        *batchAPI      // Task 38; nil → 503 on /v1/predictions/batch-upload
	rbac         authorizer     // Task 39E; nil → no signed-in person may upload
	maxBodyBytes int64
	now          func() time.Time
	newEventID   func() string
}

func newHandlers(schemas *schemaResolver, publisher EventPublisher, maxBodyBytes int64) *handlers {
	if maxBodyBytes <= 0 {
		maxBodyBytes = DefaultMaxBodyBytes
	}
	return &handlers{
		schemas:      schemas,
		publisher:    publisher,
		maxBodyBytes: maxBodyBytes,
		now:          time.Now,
		newEventID:   newEventID,
	}
}

// IngestPredictions handles POST /v1/predictions:
//
//	auth (middleware) → Principal.TenantID → decode + structural
//	validation → schema (Redis → PostgreSQL/RLS) → schema validation →
//	PredictionEvent protobuf → Kafka predictions.raw (acks=all) → 202
//
// Exactly one event per request is accepted in Task 12.
func (h *handlers) IngestPredictions(w http.ResponseWriter, r *http.Request) {
	principal, ok := authmiddleware.FromContext(r.Context())
	if !ok || principal == nil || principal.TenantID == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	// The ONLY tenant source. Nothing in the request body or headers
	// can influence it.
	tenantID := principal.TenantID
	if !isValidUUID(tenantID) {
		log.Printf("ingestion-service: principal has malformed tenant id (auth_method=%s)", principal.AuthMethod)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if code, msg := refuseIngest(principal); code != 0 {
		writeError(w, code, msg)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, h.maxBodyBytes)
	req, errs := decodeIngestRequest(r.Body)
	if len(errs) > 0 {
		writeValidationError(w, errs...)
		return
	}

	schema, err := h.schemas.Resolve(r.Context(), tenantID, req.ModelVersionID)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, notFoundMessage)
		return
	}
	if err != nil {
		log.Printf("ingestion-service: resolve schema failed (tenant=%s model_version=%s): %v", tenantID, req.ModelVersionID, err)
		writeError(w, http.StatusServiceUnavailable, "schema lookup unavailable")
		return
	}
	// A version id that exists for this tenant but under a different
	// model is "not found" for the requested model.
	if !uuidEqual(schema.ModelID, req.ModelID) {
		writeError(w, http.StatusNotFound, notFoundMessage)
		return
	}
	if schema.Status == statusDeprecated {
		writeValidationError(w, fieldError{Field: "model_version_id", Message: deprecatedMessage})
		return
	}

	verrs, err := validateEvent(req, schema)
	if err != nil {
		writeValidationError(w, fieldError{Field: "model_version_id", Message: "the model version's registered schema cannot be used for ingestion: " + err.Error()})
		return
	}
	if len(verrs) > 0 {
		writeValidationError(w, verrs...)
		return
	}

	eventID := h.newEventID()
	traceID := traceIDFromRequest(r)
	ev := buildPredictionEvent(eventID, tenantID, traceID, h.now().UTC(), req)
	payload, err := proto.Marshal(ev)
	if err != nil {
		log.Printf("ingestion-service: marshal event %s: %v", eventID, err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	// Durable acknowledgement before 202. Detached from client
	// cancellation so a disconnect cannot abort a produce mid-flight;
	// the producer's own delivery timeout still bounds it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
	defer cancel()
	headers := map[string]string{"trace_id": traceID}
	if err := h.publisher.Publish(ctx, partitionKey(tenantID, req.ModelID), payload, headers); err != nil {
		log.Printf("ingestion-service: publish event %s failed: %v", eventID, err)
		writeError(w, http.StatusServiceUnavailable, "event could not be durably accepted; retry later")
		return
	}

	writeJSON(w, http.StatusAccepted, ingestAcceptedBody{EventID: eventID})
}

func uuidEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'F' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'F' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}
