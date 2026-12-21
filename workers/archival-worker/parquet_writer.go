package main

import (
	"bytes"
	"fmt"
	"sort"
	"time"

	"github.com/parquet-go/parquet-go"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/feature-drift-platform/workers/archival-worker/gen/eventsv1"
)

// archiveFormatVersion is written into every file's key/value metadata
// so future readers can detect layout changes.
const archiveFormatVersion = "1"

// FeatureValue kinds as stored in the "kind" column. They name the
// protobuf FeatureValue oneof arms (events/v1/common.proto) exactly;
// "unset" records a FeatureValue whose oneof was empty.
const (
	kindNumeric     = "numeric"
	kindCategorical = "categorical"
	kindBoolean     = "boolean"
	kindEmbedding   = "embedding"
	kindUnset       = "unset"
)

// namedValue is one entry of a protobuf map<string, FeatureValue>,
// stored as an element of a Parquet LIST sorted by name (sorting makes
// file contents deterministic; Go map iteration order is random).
// Exactly one of Numeric/Categorical/Boolean/Embedding is meaningful,
// selected by Kind — the oneof is preserved without coercion.
type namedValue struct {
	Name        string    `parquet:"name"`
	Kind        string    `parquet:"kind"`
	Numeric     *float64  `parquet:"numeric,optional"`
	Categorical *string   `parquet:"categorical,optional"`
	Boolean     *bool     `parquet:"boolean,optional"`
	Embedding   []float64 `parquet:"embedding,list"`
}

// archiveRow is one archived PredictionEvent. Top-level columns expose
// the queryable identity/time fields; features, prediction and ground
// truth labels are nested lists of namedValue; event_protobuf holds the
// exact record bytes from Kafka as a byte-for-byte lossless copy
// (including any fields added to the contract in future). The Kafka
// coordinates let readers de-duplicate at-least-once replays.
//
// Presence is explicit, never inferred from a sentinel value:
// has_ground_truth says whether ground_truth was set, and
// ground_truth_has_observed_at says whether its observed_at was set
// (when false, ground_truth_observed_at holds the Unix epoch and must
// be ignored).
type archiveRow struct {
	EventID                string       `parquet:"event_id"`
	TenantID               string       `parquet:"tenant_id"`
	TraceID                string       `parquet:"trace_id"`
	OccurredAt             time.Time    `parquet:"occurred_at,timestamp(nanosecond)"`
	ModelID                string       `parquet:"model_id"`
	ModelVersionID         string       `parquet:"model_version_id"`
	Features               []namedValue `parquet:"features,list"`
	Prediction             []namedValue `parquet:"prediction,list"`
	HasGroundTruth         bool         `parquet:"has_ground_truth"`
	GroundTruthLabels      []namedValue `parquet:"ground_truth_labels,list"`
	GroundTruthHasObserved bool         `parquet:"ground_truth_has_observed_at"`
	GroundTruthObservedAt  time.Time    `parquet:"ground_truth_observed_at,timestamp(nanosecond)"`
	KafkaTopic             string       `parquet:"kafka_topic"`
	KafkaPartition         int32        `parquet:"kafka_partition"`
	KafkaOffset            int64        `parquet:"kafka_offset"`
	EventProtobuf          []byte       `parquet:"event_protobuf"`
}

// toRow converts a validated event plus its Kafka coordinates and raw
// bytes into an archive row. tenant_id is the event's own value.
func toRow(ev *eventsv1.PredictionEvent, raw []byte, topic string, partition int32, offset int64) archiveRow {
	md := ev.GetMetadata()
	r := archiveRow{
		EventID:               md.GetEventId(),
		TenantID:              md.GetTenantId(),
		TraceID:               md.GetTraceId(),
		OccurredAt:            md.GetOccurredAt().AsTime().UTC(),
		ModelID:               ev.GetModelId(),
		ModelVersionID:        ev.GetModelVersionId(),
		Features:              toNamedValues(ev.GetFeatures()),
		Prediction:            toNamedValues(ev.GetPrediction()),
		GroundTruthObservedAt: time.Unix(0, 0).UTC(),
		KafkaTopic:            topic,
		KafkaPartition:        partition,
		KafkaOffset:           offset,
		EventProtobuf:         append([]byte(nil), raw...),
	}
	if gt := ev.GetGroundTruth(); gt != nil {
		r.HasGroundTruth = true
		r.GroundTruthLabels = toNamedValues(gt.GetLabels())
		if gt.GetObservedAt() != nil {
			r.GroundTruthHasObserved = true
			r.GroundTruthObservedAt = gt.GetObservedAt().AsTime().UTC()
		}
	}
	return r
}

func toNamedValues(m map[string]*eventsv1.FeatureValue) []namedValue {
	if len(m) == 0 {
		return nil
	}
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]namedValue, 0, len(m))
	for _, name := range names {
		nv := namedValue{Name: name, Kind: kindUnset}
		switch k := m[name].GetKind().(type) {
		case *eventsv1.FeatureValue_NumericValue:
			v := k.NumericValue
			nv.Kind, nv.Numeric = kindNumeric, &v
		case *eventsv1.FeatureValue_CategoricalValue:
			v := k.CategoricalValue
			nv.Kind, nv.Categorical = kindCategorical, &v
		case *eventsv1.FeatureValue_BooleanValue:
			v := k.BooleanValue
			nv.Kind, nv.Boolean = kindBoolean, &v
		case *eventsv1.FeatureValue_EmbeddingValue:
			nv.Kind = kindEmbedding
			nv.Embedding = append([]float64{}, k.EmbeddingValue.GetValues()...)
		}
		out = append(out, nv)
	}
	return out
}

// encodeParquet writes rows (all belonging to tenantID) as one Snappy-
// compressed Parquet file. A row from any other tenant is a programming
// error and is refused, so a file can never mix tenants.
func encodeParquet(rows []archiveRow, tenantID string) ([]byte, error) {
	if len(rows) == 0 {
		return nil, fmt.Errorf("refusing to write an empty archive file")
	}
	for i := range rows {
		if rows[i].TenantID != tenantID && !equalFoldASCII(rows[i].TenantID, tenantID) {
			return nil, fmt.Errorf("tenant isolation violation: row %d does not belong to the file's tenant", i)
		}
	}
	var buf bytes.Buffer
	w := parquet.NewGenericWriter[archiveRow](&buf,
		parquet.Compression(&parquet.Snappy),
		parquet.KeyValueMetadata("fddp.archive.format_version", archiveFormatVersion),
		parquet.KeyValueMetadata("fddp.archive.tenant_id", tenantID),
	)
	if _, err := w.Write(rows); err != nil {
		return nil, fmt.Errorf("write parquet rows: %w", err)
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("close parquet writer: %w", err)
	}
	return buf.Bytes(), nil
}

func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// decodeParquet reads an archive file back into rows. Used by tests and
// documented in README.md as the reference reader.
func decodeParquet(data []byte) ([]archiveRow, error) {
	return parquet.Read[archiveRow](bytes.NewReader(data), int64(len(data)))
}

// rowToEvent rebuilds a PredictionEvent from the structured columns
// alone (not from event_protobuf), proving those columns are lossless.
func rowToEvent(r archiveRow) (*eventsv1.PredictionEvent, error) {
	ev := &eventsv1.PredictionEvent{
		Metadata: &eventsv1.EventMetadata{
			EventId:    r.EventID,
			TenantId:   r.TenantID,
			TraceId:    r.TraceID,
			OccurredAt: timestamppb.New(r.OccurredAt),
		},
		ModelId:        r.ModelID,
		ModelVersionId: r.ModelVersionID,
	}
	var err error
	if ev.Features, err = fromNamedValues(r.Features); err != nil {
		return nil, err
	}
	if ev.Prediction, err = fromNamedValues(r.Prediction); err != nil {
		return nil, err
	}
	if r.HasGroundTruth {
		labels, err := fromNamedValues(r.GroundTruthLabels)
		if err != nil {
			return nil, err
		}
		ev.GroundTruth = &eventsv1.GroundTruth{Labels: labels}
		if r.GroundTruthHasObserved {
			ev.GroundTruth.ObservedAt = timestamppb.New(r.GroundTruthObservedAt)
		}
	}
	return ev, nil
}

func fromNamedValues(vals []namedValue) (map[string]*eventsv1.FeatureValue, error) {
	if len(vals) == 0 {
		return nil, nil
	}
	m := make(map[string]*eventsv1.FeatureValue, len(vals))
	for _, nv := range vals {
		fv := &eventsv1.FeatureValue{}
		switch nv.Kind {
		case kindNumeric:
			if nv.Numeric == nil {
				return nil, fmt.Errorf("%s: numeric value missing", nv.Name)
			}
			fv.Kind = &eventsv1.FeatureValue_NumericValue{NumericValue: *nv.Numeric}
		case kindCategorical:
			if nv.Categorical == nil {
				return nil, fmt.Errorf("%s: categorical value missing", nv.Name)
			}
			fv.Kind = &eventsv1.FeatureValue_CategoricalValue{CategoricalValue: *nv.Categorical}
		case kindBoolean:
			if nv.Boolean == nil {
				return nil, fmt.Errorf("%s: boolean value missing", nv.Name)
			}
			fv.Kind = &eventsv1.FeatureValue_BooleanValue{BooleanValue: *nv.Boolean}
		case kindEmbedding:
			fv.Kind = &eventsv1.FeatureValue_EmbeddingValue{EmbeddingValue: &eventsv1.EmbeddingValue{Values: append([]float64{}, nv.Embedding...)}}
		case kindUnset:
		default:
			return nil, fmt.Errorf("%s: unknown kind %q", nv.Name, nv.Kind)
		}
		m[nv.Name] = fv
	}
	return m, nil
}
