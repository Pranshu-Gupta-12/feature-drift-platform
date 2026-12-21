package main

// Task 27 (ADR-0017): the ground_truth mode (ARCHIVE_SOURCE=ground_truth).
// The same worker archives GroundTruthEvent records from ground_truth.raw
// (consumer group archive-ground-truth) as Parquet under
//
//	ground_truth/tenant_id=<tenant>/date=<arrival date>/ground_truth.raw-p<partition>-<first>-<last>.parquet
//
// with the same ordering, commit, tenant-isolation and retention rules as
// predictions. Only the decoder, the row type and the key root differ.

import (
	"bytes"
	"fmt"
	"strings"
	"time"

	"github.com/parquet-go/parquet-go"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/feature-drift-platform/workers/archival-worker/gen/eventsv1"
)

// labelRow is one archived GroundTruthEvent. event_id is the label
// submission's own id; prediction_event_id is the prediction it labels.
// observed_at presence is explicit (has_observed_at), as in archiveRow.
type labelRow struct {
	EventID           string       `parquet:"event_id"`
	TenantID          string       `parquet:"tenant_id"`
	TraceID           string       `parquet:"trace_id"`
	OccurredAt        time.Time    `parquet:"occurred_at,timestamp(nanosecond)"`
	ModelID           string       `parquet:"model_id"`
	ModelVersionID    string       `parquet:"model_version_id"`
	PredictionEventID string       `parquet:"prediction_event_id"`
	Labels            []namedValue `parquet:"labels,list"`
	HasObservedAt     bool         `parquet:"has_observed_at"`
	ObservedAt        time.Time    `parquet:"observed_at,timestamp(nanosecond)"`
	KafkaTopic        string       `parquet:"kafka_topic"`
	KafkaPartition    int32        `parquet:"kafka_partition"`
	KafkaOffset       int64        `parquet:"kafka_offset"`
	EventProtobuf     []byte       `parquet:"event_protobuf"`
}

type decodedLabel struct {
	Event    *eventsv1.GroundTruthEvent
	TenantID string
	Date     string // YYYY-MM-DD of metadata.occurred_at (arrival), UTC
}

// decodeLabel decodes a ground_truth.raw record. Tenant identity comes only
// from metadata.tenant_id (set by the Ingestion Service from the
// authenticated principal); the folder date only from metadata.occurred_at.
// prediction_event_id must be a canonical UUID (the join key).
func decodeLabel(raw []byte) (*decodedLabel, error) {
	var ev eventsv1.GroundTruthEvent
	if err := proto.Unmarshal(raw, &ev); err != nil {
		return nil, fmt.Errorf("%w: protobuf decode failed: %v", errInvalidEvent, err)
	}
	md := ev.GetMetadata()
	if md == nil {
		return nil, fmt.Errorf("%w: metadata is missing", errInvalidEvent)
	}
	tenant := strings.ToLower(md.GetTenantId())
	if !tenantIDPattern.MatchString(tenant) {
		return nil, fmt.Errorf("%w: metadata.tenant_id is not a canonical UUID", errInvalidEvent)
	}
	occurred, err := archivableTime(md.GetOccurredAt())
	if err != nil {
		return nil, fmt.Errorf("%w: metadata.occurred_at %v", errInvalidEvent, err)
	}
	if !tenantIDPattern.MatchString(ev.GetPredictionEventId()) {
		return nil, fmt.Errorf("%w: prediction_event_id is not a canonical UUID", errInvalidEvent)
	}
	if ev.GetObservedAt() != nil {
		if _, err := archivableTime(ev.GetObservedAt()); err != nil {
			return nil, fmt.Errorf("%w: observed_at %v", errInvalidEvent, err)
		}
	}
	return &decodedLabel{Event: &ev, TenantID: tenant, Date: occurred.Format("2006-01-02")}, nil
}

func toLabelRow(ev *eventsv1.GroundTruthEvent, raw []byte, topic string, partition int32, offset int64) labelRow {
	md := ev.GetMetadata()
	r := labelRow{
		EventID:           md.GetEventId(),
		TenantID:          md.GetTenantId(),
		TraceID:           md.GetTraceId(),
		OccurredAt:        md.GetOccurredAt().AsTime().UTC(),
		ModelID:           ev.GetModelId(),
		ModelVersionID:    ev.GetModelVersionId(),
		PredictionEventID: ev.GetPredictionEventId(),
		Labels:            toNamedValues(ev.GetLabels()),
		ObservedAt:        time.Unix(0, 0).UTC(),
		KafkaTopic:        topic,
		KafkaPartition:    partition,
		KafkaOffset:       offset,
		EventProtobuf:     append([]byte(nil), raw...),
	}
	if ev.GetObservedAt() != nil {
		r.HasObservedAt = true
		r.ObservedAt = ev.GetObservedAt().AsTime().UTC()
	}
	return r
}

// encodeLabelParquet writes label rows (all of tenantID) as one file; a row
// of another tenant is refused.
func encodeLabelParquet(rows []labelRow, tenantID string) ([]byte, error) {
	if len(rows) == 0 {
		return nil, fmt.Errorf("refusing to write an empty archive file")
	}
	for i := range rows {
		if !equalFoldASCII(rows[i].TenantID, tenantID) {
			return nil, fmt.Errorf("tenant isolation violation: row %d does not belong to the file's tenant", i)
		}
	}
	var buf bytes.Buffer
	w := parquet.NewGenericWriter[labelRow](&buf,
		parquet.Compression(&parquet.Snappy),
		parquet.KeyValueMetadata("fddp.archive.format_version", archiveFormatVersion),
		parquet.KeyValueMetadata("fddp.archive.kind", "ground_truth"),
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

// decodeLabelParquet is the reference reader (tests).
func decodeLabelParquet(data []byte) ([]labelRow, error) {
	return parquet.Read[labelRow](bytes.NewReader(data), int64(len(data)))
}

// labelRowToEvent rebuilds the event from the structured columns alone.
func labelRowToEvent(r labelRow) (*eventsv1.GroundTruthEvent, error) {
	labels, err := fromNamedValues(r.Labels)
	if err != nil {
		return nil, err
	}
	ev := &eventsv1.GroundTruthEvent{
		Metadata: &eventsv1.EventMetadata{
			EventId:    r.EventID,
			TenantId:   r.TenantID,
			TraceId:    r.TraceID,
			OccurredAt: timestamppb.New(r.OccurredAt),
		},
		ModelId:           r.ModelID,
		ModelVersionId:    r.ModelVersionID,
		PredictionEventId: r.PredictionEventID,
		Labels:            labels,
	}
	if r.HasObservedAt {
		ev.ObservedAt = timestamppb.New(r.ObservedAt)
	}
	return ev, nil
}
