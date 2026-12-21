package main

// Task 27 (ADR-0017): POST /v1/ground-truth, delayed labels for concept
// drift. A label names the prediction it applies to by the event_id that
// POST /v1/predictions returned; the nightly batch job joins it to the
// archived prediction. Intake checks only what it can know now: the
// caller's tenant, the ingest scope, the model version (the tenant's, under
// the given model) and that every label is a declared prediction output of
// the same type. Whether the prediction exists is checked by the nightly
// join (labels travel through Kafka, so nothing here can look it up).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/feature-drift-platform/apps/ingestion-service/gen/eventsv1"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// GroundTruthRawTopic is the topic delayed labels are produced to (not in
// EDD §17.2; ADR-0017).
const GroundTruthRawTopic = "ground_truth.raw"

// noPredictionSchemaMessage: labels describe prediction outputs, so a
// version without a prediction_schema cannot take delayed labels.
const noPredictionSchemaMessage = "the model version has no prediction_schema, so labels cannot be checked"

// groundTruthRequest is a structurally valid POST /v1/ground-truth body.
type groundTruthRequest struct {
	ModelID        string
	ModelVersionID string
	EventID        string // the prediction's event_id
	Labels         map[string]featureValue
}

type rawGroundTruthRequest struct {
	ModelID        json.RawMessage `json:"model_id"`
	ModelVersionID json.RawMessage `json:"model_version_id"`
	EventID        json.RawMessage `json:"event_id"`
	Labels         json.RawMessage `json:"labels"`
}

// decodeGroundTruthRequest parses and structurally validates the body.
// Unknown fields (including any client-supplied tenant) are ignored.
func decodeGroundTruthRequest(body io.Reader) (*groundTruthRequest, []fieldError) {
	data, err := io.ReadAll(body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, []fieldError{{Field: "body", Message: fmt.Sprintf("request body exceeds the %d-byte limit", maxErr.Limit)}}
		}
		return nil, []fieldError{{Field: "body", Message: "request body could not be read"}}
	}
	if !json.Valid(data) {
		return nil, []fieldError{{Field: "body", Message: "request body must be valid JSON"}}
	}
	if !isJSONObject(data) {
		return nil, []fieldError{{Field: "body", Message: "request body must be a JSON object"}}
	}
	var raw rawGroundTruthRequest
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, []fieldError{{Field: "body", Message: "request body must be valid JSON"}}
	}
	var errs []fieldError
	req := &groundTruthRequest{}
	req.ModelID, errs = requireUUIDField(raw.ModelID, "model_id", errs)
	req.ModelVersionID, errs = requireUUIDField(raw.ModelVersionID, "model_version_id", errs)
	req.EventID, errs = requireUUIDField(raw.EventID, "event_id", errs)
	var fe []fieldError
	req.Labels, fe = decodeValueMap(raw.Labels, "labels", true, true)
	errs = append(errs, fe...)
	if len(errs) > 0 {
		return nil, errs
	}
	return req, nil
}

// buildGroundTruthEvent constructs the ground_truth.raw payload.
// metadata.event_id is the submission's own id (returned to the client);
// occurred_at and observed_at are the arrival time.
func buildGroundTruthEvent(eventID, tenantID, traceID string, now time.Time, req *groundTruthRequest) *eventsv1.GroundTruthEvent {
	ts := timestamppb.New(now)
	return &eventsv1.GroundTruthEvent{
		Metadata: &eventsv1.EventMetadata{
			EventId:    eventID,
			TenantId:   tenantID,
			TraceId:    traceID,
			OccurredAt: ts,
		},
		ModelId:           req.ModelID,
		ModelVersionId:    req.ModelVersionID,
		PredictionEventId: req.EventID,
		Labels:            toProtoValueMap(req.Labels),
		ObservedAt:        timestamppb.New(now),
	}
}

// SubmitGroundTruth handles POST /v1/ground-truth:
//
//	auth → Principal.TenantID → ingest scope → decode → schema (Redis →
//	PostgreSQL/RLS) → labels against prediction_schema →
//	GroundTruthEvent → Kafka ground_truth.raw (acks=all) → 202
//
// A deprecated version still takes labels: its earlier predictions may be
// labelled late.
func (h *handlers) SubmitGroundTruth(w http.ResponseWriter, r *http.Request) {
	principal, ok := authmiddleware.FromContext(r.Context())
	if !ok || principal == nil || principal.TenantID == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	tenantID := principal.TenantID
	if !isValidUUID(tenantID) {
		log.Printf("ingestion-service: principal has malformed tenant id (auth_method=%s)", principal.AuthMethod)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !hasScope(principal.Scopes, ingestScope) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	if h.labels == nil {
		writeError(w, http.StatusServiceUnavailable, "ground truth intake is not available")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, h.maxBodyBytes)
	req, errs := decodeGroundTruthRequest(r.Body)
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
	if !uuidEqual(schema.ModelID, req.ModelID) {
		writeError(w, http.StatusNotFound, notFoundMessage)
		return
	}
	predSpec, err := parseSchemaSpec(schema.PredictionSchema)
	if err != nil {
		writeValidationError(w, fieldError{Field: "model_version_id", Message: fmt.Sprintf("the model version's registered schema cannot be used for ingestion: %v: prediction_schema: %v", errUnsupportedSchema, err)})
		return
	}
	if predSpec == nil {
		writeValidationError(w, fieldError{Field: "model_version_id", Message: noPredictionSchemaMessage})
		return
	}
	if verrs := validateAgainstSchema(req.Labels, predSpec, "labels", false); len(verrs) > 0 {
		writeValidationError(w, verrs...)
		return
	}

	eventID := h.newEventID()
	traceID := traceIDFromRequest(r)
	ev := buildGroundTruthEvent(eventID, tenantID, traceID, h.now().UTC(), req)
	payload, err := proto.Marshal(ev)
	if err != nil {
		log.Printf("ingestion-service: marshal label %s: %v", eventID, err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
	defer cancel()
	headers := map[string]string{"trace_id": traceID}
	if err := h.labels.Publish(ctx, partitionKey(tenantID, req.ModelID), payload, headers); err != nil {
		log.Printf("ingestion-service: publish label %s failed: %v", eventID, err)
		writeError(w, http.StatusServiceUnavailable, "label could not be durably accepted; retry later")
		return
	}
	writeJSON(w, http.StatusAccepted, ingestAcceptedBody{EventID: eventID})
}
