package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/feature-drift-platform/apps/ingestion-service/gen/eventsv1"
)

// toProtoFeatureValue applies the exact HTTP → protobuf mapping:
// number→numeric, string→categorical, boolean→boolean,
// number-array→embedding.
func toProtoFeatureValue(v featureValue) *eventsv1.FeatureValue {
	switch v.kind {
	case kindNumber:
		return &eventsv1.FeatureValue{Kind: &eventsv1.FeatureValue_NumericValue{NumericValue: v.num}}
	case kindString:
		return &eventsv1.FeatureValue{Kind: &eventsv1.FeatureValue_CategoricalValue{CategoricalValue: v.str}}
	case kindBoolean:
		return &eventsv1.FeatureValue{Kind: &eventsv1.FeatureValue_BooleanValue{BooleanValue: v.b}}
	case kindNumberArray:
		vals := make([]float64, len(v.arr))
		copy(vals, v.arr)
		return &eventsv1.FeatureValue{Kind: &eventsv1.FeatureValue_EmbeddingValue{EmbeddingValue: &eventsv1.EmbeddingValue{Values: vals}}}
	}
	return nil
}

func toProtoValueMap(m map[string]featureValue) map[string]*eventsv1.FeatureValue {
	out := make(map[string]*eventsv1.FeatureValue, len(m))
	for k, v := range m {
		out[k] = toProtoFeatureValue(v)
	}
	return out
}

// buildPredictionEvent constructs the predictions.raw payload.
//
//   - metadata.event_id: generated server-side (UUIDv4), never client-supplied.
//   - metadata.tenant_id: the authenticated Principal.TenantID only.
//   - metadata.trace_id: from the caller's W3C traceparent header when
//     present and valid, otherwise freshly generated (EDD §29).
//   - metadata.occurred_at: server ingestion time — the HTTP contract
//     carries no client event timestamp.
//   - ground_truth.observed_at: the same server ingestion time. The HTTP
//     contract has no ground-truth timestamp field, and Task 12 does not
//     add one; inline ground truth is therefore "observed" when ingested.
func buildPredictionEvent(eventID, tenantID, traceID string, now time.Time, req *ingestRequest) *eventsv1.PredictionEvent {
	ts := timestamppb.New(now)
	ev := &eventsv1.PredictionEvent{
		Metadata: &eventsv1.EventMetadata{
			EventId:    eventID,
			TenantId:   tenantID,
			TraceId:    traceID,
			OccurredAt: ts,
		},
		ModelId:        req.ModelID,
		ModelVersionId: req.ModelVersionID,
		Features:       toProtoValueMap(req.Features),
		Prediction:     toProtoValueMap(req.Prediction),
	}
	if req.GroundTruth != nil {
		ev.GroundTruth = &eventsv1.GroundTruth{
			Labels:     toProtoValueMap(req.GroundTruth),
			ObservedAt: timestamppb.New(now),
		}
	}
	return ev
}

func newEventID() string {
	return uuid.NewString()
}

// partitionKey is the deterministic Kafka record key for
// hash(tenant_id, model_id) (EDD §17.2): hex SHA-256 over
// "<tenant_id>:<model_id>". Both inputs are validated UUIDs, so the ':'
// separator is unambiguous. It is NOT keyed on model_version_id or
// event_id, so all versions of one tenant's model share an ordering
// partition. The producer's key partitioner (murmur2, Java-compatible)
// maps this key to a partition deterministically.
func partitionKey(tenantID, modelID string) []byte {
	sum := sha256.Sum256([]byte(strings.ToLower(tenantID) + ":" + strings.ToLower(modelID)))
	return []byte(hex.EncodeToString(sum[:]))
}

var traceparentPattern = regexp.MustCompile(`^[0-9a-f]{2}-([0-9a-f]{32})-[0-9a-f]{16}-[0-9a-f]{2}$`)

// traceIDFromRequest extracts the trace-id from a W3C traceparent
// header, or generates a new random 16-byte trace id.
func traceIDFromRequest(r *http.Request) string {
	if m := traceparentPattern.FindStringSubmatch(strings.TrimSpace(r.Header.Get("traceparent"))); m != nil {
		if m[1] != strings.Repeat("0", 32) {
			return m[1]
		}
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
