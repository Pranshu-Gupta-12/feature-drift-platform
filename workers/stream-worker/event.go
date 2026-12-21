package main

import (
	"errors"
	"regexp"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/feature-drift-platform/workers/stream-worker/gen/eventsv1"
)

// valueKind is how a feature value is sent to the drift engine (§9).
// Embeddings and unset values have no kind: they are never buffered.
type valueKind uint8

const (
	kindNumeric valueKind = iota + 1
	kindCategorical
	kindBoolean
)

func (k valueKind) String() string {
	switch k {
	case kindNumeric:
		return "numeric"
	case kindCategorical:
		return "categorical"
	case kindBoolean:
		return "boolean"
	}
	return "unknown"
}

// featureValue is one supported feature value from a PredictionEvent.
type featureValue struct {
	kind valueKind
	num  float64
	str  string
	b    bool
}

// namedValue is a feature of one event. supported=false marks an
// embedding or an unset oneof, which the frozen engine cannot compare.
type namedValue struct {
	name      string
	supported bool
	value     featureValue
}

// decodedEvent is a validated record from predictions.raw.
type decodedEvent struct {
	TenantID       string    // canonical lowercase UUID, from metadata.tenant_id only
	ModelVersionID string    // canonical lowercase UUID
	OccurredAt     time.Time // metadata.occurred_at, UTC (server ingestion time, Task 12)
	TraceID        string
	Features       []namedValue
}

// poisonError marks a record that cannot be processed (D14). The reason is
// a fixed token; the message never contains the record's payload.
type poisonError struct{ reason string }

func (e *poisonError) Error() string { return "poison record: " + e.reason }

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func isUUID(s string) bool { return uuidPattern.MatchString(s) }

// maxTraceIDLen bounds the trace id copied into logs.
const maxTraceIDLen = 128

// decodeEvent decodes and validates one predictions.raw record value.
// Tenant identity comes exclusively from PredictionEvent.metadata.tenant_id
// (set server-side by Task 12 from the authenticated principal). The
// trace id prefers the Kafka "trace_id" header (Task 12), falling back to
// metadata.trace_id.
func decodeEvent(value []byte, headerTraceID string) (*decodedEvent, error) {
	var ev eventsv1.PredictionEvent
	if err := proto.Unmarshal(value, &ev); err != nil {
		return nil, &poisonError{"protobuf_decode_failed"}
	}
	md := ev.GetMetadata()
	if md == nil {
		return nil, &poisonError{"missing_metadata"}
	}
	tenant := md.GetTenantId()
	switch {
	case tenant == "":
		return nil, &poisonError{"missing_tenant_id"}
	case !isUUID(tenant):
		return nil, &poisonError{"invalid_tenant_id"}
	}
	version := ev.GetModelVersionId()
	switch {
	case version == "":
		return nil, &poisonError{"missing_model_version_id"}
	case !isUUID(version):
		return nil, &poisonError{"invalid_model_version_id"}
	}
	ts := md.GetOccurredAt()
	if ts == nil {
		return nil, &poisonError{"missing_occurred_at"}
	}
	if err := ts.CheckValid(); err != nil {
		return nil, &poisonError{"invalid_occurred_at"}
	}

	trace := headerTraceID
	if trace == "" {
		trace = md.GetTraceId()
	}
	if len(trace) > maxTraceIDLen {
		trace = trace[:maxTraceIDLen]
	}

	out := &decodedEvent{
		TenantID:       strings.ToLower(tenant),
		ModelVersionID: strings.ToLower(version),
		OccurredAt:     ts.AsTime().UTC(),
		TraceID:        trace,
		Features:       make([]namedValue, 0, len(ev.GetFeatures())),
	}
	for name, fv := range ev.GetFeatures() {
		out.Features = append(out.Features, mapFeatureValue(name, fv))
	}
	return out, nil
}

// mapFeatureValue applies the D8 mapping:
//
//	numeric     → numeric (float64)
//	categorical → categorical (string)
//	boolean     → boolean (bool; the engine treats it as categorical)
//	embedding   → unsupported (excluded: the frozen engine has no embedding detector)
//	unset oneof → unsupported (excluded)
func mapFeatureValue(name string, fv *eventsv1.FeatureValue) namedValue {
	switch k := fv.GetKind().(type) {
	case *eventsv1.FeatureValue_NumericValue:
		return namedValue{name: name, supported: true, value: featureValue{kind: kindNumeric, num: k.NumericValue}}
	case *eventsv1.FeatureValue_CategoricalValue:
		return namedValue{name: name, supported: true, value: featureValue{kind: kindCategorical, str: k.CategoricalValue}}
	case *eventsv1.FeatureValue_BooleanValue:
		return namedValue{name: name, supported: true, value: featureValue{kind: kindBoolean, b: k.BooleanValue}}
	default:
		return namedValue{name: name, supported: false}
	}
}

// isPoison reports whether err is a poisonError and returns its reason.
func isPoison(err error) (string, bool) {
	var pe *poisonError
	if errors.As(err, &pe) {
		return pe.reason, true
	}
	return "", false
}

// windowStartFor floors t (UTC) to its 5-minute boundary. Explicit floor
// division on Unix seconds, so negative timestamps also floor correctly.
func windowStartFor(t time.Time) time.Time {
	const step = int64(WindowLength / time.Second)
	sec := t.Unix()
	start := sec - ((sec%step)+step)%step
	return time.Unix(start, 0).UTC()
}
