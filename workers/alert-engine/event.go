package main

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/feature-drift-platform/workers/alert-engine/gen/eventsv1"
)

// Metric vocabulary of the frozen drift engine (packages/drift-engine) and
// the Alert Rule Service, with each metric's value domain.
var metricDomains = map[string]struct{ min, max float64 }{
	"psi":           {0, math.Inf(1)},
	"chi_squared":   {0, math.Inf(1)},
	"ks":            {0, 1},
	"js_divergence": {0, 1},
}

const (
	computedByStream = "stream"
	computedByBatch  = "batch"
)

var tracePattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// invalidRecordError is a record that can never be processed. Reason is a
// fixed, payload-free description stored in alert_engine_quarantine.
type invalidRecordError struct{ reason string }

func (e *invalidRecordError) Error() string { return "invalid measurement record: " + e.reason }

func invalid(format string, args ...any) error {
	return &invalidRecordError{reason: fmt.Sprintf(format, args...)}
}

type measurement struct {
	FeatureName string
	MetricType  string
	Value       float64
	SampleCount int64
}

type measurementKey struct{ feature, metric string }

// measurementEvent is a validated DriftMetricsComputedEvent.
type measurementEvent struct {
	EventID        string
	TenantID       string // lowercase canonical UUID
	TraceID        string // "" when absent or not a valid trace id
	ModelVersionID string
	WindowStart    time.Time
	WindowEnd      time.Time
	ComputedBy     string
	ChunkIndex     int32
	ChunkCount     int32
	Measurements   map[measurementKey]measurement
	// Concept (Task 29, ADR-0019): a queued concept target-day (window =
	// the UTC day; measurements keyed by label and concept metric), not a
	// Kafka record. Its days are evaluated even when older than the rule's
	// watermark (owner decision M4) and use day suppression (M5).
	Concept bool
}

// decodedIDs extracts whatever identifiers an undecodable or invalid record
// carries, for the quarantine row only (untrusted, never used for access).
func decodedIDs(value []byte) (eventID, tenantID string) {
	var ev eventsv1.DriftMetricsComputedEvent
	if proto.Unmarshal(value, &ev) != nil || ev.GetMetadata() == nil {
		return "", ""
	}
	clip := func(s string) string {
		if len(s) > 64 || !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
			return ""
		}
		return s
	}
	return clip(ev.GetMetadata().GetEventId()), clip(ev.GetMetadata().GetTenantId())
}

// decodeEvent validates one record value. Every failure is an
// *invalidRecordError: the record is permanently unprocessable.
func decodeEvent(value []byte) (*measurementEvent, error) {
	if len(value) > MaxRecordBytes {
		return nil, invalid("record exceeds %d bytes", MaxRecordBytes)
	}
	var ev eventsv1.DriftMetricsComputedEvent
	if err := proto.Unmarshal(value, &ev); err != nil {
		return nil, invalid("undecodable protobuf")
	}
	md := ev.GetMetadata()
	if md == nil {
		return nil, invalid("metadata missing")
	}
	if !isUUID(md.GetEventId()) {
		return nil, invalid("event_id is not a UUID")
	}
	if !isUUID(md.GetTenantId()) {
		return nil, invalid("tenant_id is not a UUID")
	}
	if !isUUID(ev.GetModelVersionId()) {
		return nil, invalid("model_version_id is not a UUID")
	}
	if ev.GetWindowStart() == nil || ev.GetWindowStart().CheckValid() != nil ||
		ev.GetWindowEnd() == nil || ev.GetWindowEnd().CheckValid() != nil {
		return nil, invalid("window_start/window_end missing or invalid")
	}
	start, end := ev.GetWindowStart().AsTime().UTC(), ev.GetWindowEnd().AsTime().UTC()
	if !end.After(start) {
		return nil, invalid("window_end is not after window_start")
	}
	switch ev.GetComputedBy() {
	case computedByStream, computedByBatch:
	default:
		return nil, invalid("unknown computed_by")
	}
	if ev.GetChunkCount() < 1 || ev.GetChunkIndex() < 0 || ev.GetChunkIndex() >= ev.GetChunkCount() {
		return nil, invalid("invalid chunk_index/chunk_count")
	}
	ms := ev.GetMeasurements()
	if len(ms) == 0 || len(ms) > MaxMeasurementsPerEvent {
		return nil, invalid("measurement count must be 1-%d", MaxMeasurementsPerEvent)
	}
	out := &measurementEvent{
		EventID:        strings.ToLower(md.GetEventId()),
		TenantID:       strings.ToLower(md.GetTenantId()),
		ModelVersionID: strings.ToLower(ev.GetModelVersionId()),
		WindowStart:    start,
		WindowEnd:      end,
		ComputedBy:     ev.GetComputedBy(),
		ChunkIndex:     ev.GetChunkIndex(),
		ChunkCount:     ev.GetChunkCount(),
		Measurements:   make(map[measurementKey]measurement, len(ms)),
	}
	if tracePattern.MatchString(md.GetTraceId()) {
		out.TraceID = md.GetTraceId()
	}
	for _, m := range ms {
		name := m.GetFeatureName()
		if name == "" || !utf8.ValidString(name) || strings.ContainsRune(name, 0) {
			return nil, invalid("feature_name empty or not valid UTF-8")
		}
		d, ok := metricDomains[m.GetMetricType()]
		if !ok {
			return nil, invalid("unsupported metric_type")
		}
		v := m.GetValue()
		if math.IsNaN(v) || math.IsInf(v, 0) || v < d.min || v > d.max {
			return nil, invalid("value non-finite or outside the metric domain")
		}
		if m.GetSampleCount() < 0 {
			return nil, invalid("negative sample_count")
		}
		k := measurementKey{feature: name, metric: m.GetMetricType()}
		if _, dup := out.Measurements[k]; dup {
			return nil, invalid("duplicate (feature_name, metric_type)")
		}
		out.Measurements[k] = measurement{FeatureName: name, MetricType: k.metric, Value: v, SampleCount: m.GetSampleCount()}
	}
	return out, nil
}

// matchable returns the measurements that can match an alert rule: names
// longer than the Alert Rule Service limit never can, and are ignored.
func (e *measurementEvent) matchable() (features, metrics []string) {
	for k := range e.Measurements {
		if len(k.feature) <= maxFeatureNameBytes {
			features = append(features, k.feature)
			metrics = append(metrics, k.metric)
		}
	}
	return features, metrics
}
