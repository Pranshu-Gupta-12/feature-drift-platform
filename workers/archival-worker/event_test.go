package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/feature-drift-platform/workers/archival-worker/gen/eventsv1"
)

func TestDecodeEvent_TenantAndDateFromEventOnly(t *testing.T) {
	ev := fullEvent(strings.ToUpper(tenantA), time.Date(2026, 10, 4, 23, 59, 59, 0, time.FixedZone("IST", 5*3600+1800)), "e1")
	de, err := decodeEvent(mustMarshal(t, ev))
	if err != nil {
		t.Fatal(err)
	}
	if de.TenantID != tenantA {
		t.Fatalf("tenant = %q (must be canonical lowercase from metadata.tenant_id)", de.TenantID)
	}
	// 23:59:59 IST on Oct 4 is 18:29:59 UTC on Oct 4 → date in UTC.
	if de.Date != "2026-10-04" {
		t.Fatalf("date = %q", de.Date)
	}
	// Late UTC evening rolls to the correct UTC date.
	ev2 := fullEvent(tenantA, time.Date(2026, 10, 5, 2, 0, 0, 0, time.FixedZone("IST", 5*3600+1800)), "e2")
	de2, _ := decodeEvent(mustMarshal(t, ev2))
	if de2.Date != "2026-10-04" {
		t.Fatalf("date from occurred_at (UTC) = %q, want 2026-10-04", de2.Date)
	}
}

func TestDecodeEvent_Invalid(t *testing.T) {
	noTenant := fullEvent("", day1, "x")
	badTenant := fullEvent("../../etc", day1, "x")
	noTime := fullEvent(tenantA, day1, "x")
	noTime.Metadata.OccurredAt = nil
	farFuture := fullEvent(tenantA, day1, "x")
	farFuture.Metadata.OccurredAt = timestamppb.New(time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC))
	badGT := fullEvent(tenantA, day1, "x")
	badGT.GroundTruth.ObservedAt = &timestamppb.Timestamp{Seconds: 1, Nanos: 2_000_000_000}
	noMeta := fullEvent(tenantA, day1, "x")
	noMeta.Metadata = nil

	cases := map[string][]byte{
		"malformed protobuf": {0xff, 0xff, 0xff, 0xff, 0x0f},
		"truncated protobuf": mustMarshal(t, fullEvent(tenantA, day1, "x"))[:20],
		"empty value":        {},
		"no metadata":        mustMarshal(t, noMeta),
		"no tenant":          mustMarshal(t, noTenant),
		"traversal tenant":   mustMarshal(t, badTenant),
		"no occurred_at":     mustMarshal(t, noTime),
		"unarchivable time":  mustMarshal(t, farFuture),
		"invalid gt time":    mustMarshal(t, badGT),
	}
	for name, raw := range cases {
		if _, err := decodeEvent(raw); !errors.Is(err, errInvalidEvent) {
			t.Errorf("%s: err = %v, want errInvalidEvent", name, err)
		}
	}
}

func TestPathComponentsAndObjectKey(t *testing.T) {
	k, err := objectKey(bufferKey{TenantID: tenantA, Date: "2026-10-04", Partition: 3}, PredictionsRawTopic, 10, 19)
	if err != nil {
		t.Fatal(err)
	}
	want := "tenant_id=" + tenantA + "/date=2026-10-04/predictions.raw-p00003-00000000000000000010-00000000000000000019.parquet"
	if k != want {
		t.Fatalf("key = %q\nwant  %q", k, want)
	}
	again, _ := objectKey(bufferKey{TenantID: tenantA, Date: "2026-10-04", Partition: 3}, PredictionsRawTopic, 10, 19)
	if again != k {
		t.Fatal("object key not deterministic")
	}
	bad := []bufferKey{
		{TenantID: "../" + tenantA, Date: "2026-10-04"},
		{TenantID: "/" + tenantA, Date: "2026-10-04"},
		{TenantID: "not-a-uuid", Date: "2026-10-04"},
		{TenantID: strings.ToUpper(modelA), Date: "2026-10-04"}, // has letters, so ToUpper really changes it
		{TenantID: tenantA, Date: "2026-13-40"},
		{TenantID: tenantA, Date: "2026-10-04/../x"},
		{TenantID: tenantA, Date: ""},
	}
	for _, b := range bad {
		if _, err := objectKey(b, PredictionsRawTopic, 0, 0); err == nil {
			t.Errorf("accepted invalid path components %+v", b)
		}
	}
	if _, err := objectKey(bufferKey{TenantID: tenantA, Date: "2026-10-04"}, "other.topic", 0, 0); err == nil {
		t.Error("accepted foreign topic")
	}
	if _, err := objectKey(bufferKey{TenantID: tenantA, Date: "2026-10-04"}, PredictionsRawTopic, 5, 4); err == nil {
		t.Error("accepted inverted offsets")
	}
}

// Round trip proof: PredictionEvent → Parquet → read back → the
// structured columns ALONE rebuild an equal PredictionEvent, and the
// event_protobuf column holds the exact original bytes.
func TestParquetRoundTrip_AllVariants(t *testing.T) {
	full := fullEvent(tenantA, day1, "e-full")
	noGT := fullEvent(tenantA, day1.Add(time.Second), "e-nogt")
	noGT.GroundTruth = nil
	emptyFeatures := fullEvent(tenantA, day1, "e-empty")
	emptyFeatures.Features = nil
	gtNoTime := fullEvent(tenantA, day1, "e-gt-notime")
	gtNoTime.GroundTruth.ObservedAt = nil
	gtEmptyLabels := fullEvent(tenantA, day1, "e-gt-empty")
	gtEmptyLabels.GroundTruth.Labels = nil
	unset := fullEvent(tenantA, day1, "e-unset")
	unset.Features["mystery"] = &eventsv1.FeatureValue{}
	emptyEmb := fullEvent(tenantA, day1, "e-emptyemb")
	emptyEmb.Features["embedding"] = femb()
	many := fullEvent(tenantA, day1, "e-many")
	for i := 0; i < 25; i++ {
		many.Features[string(rune('a'+i))+"_f"] = fnum(float64(i) * 1.5)
		many.Prediction[string(rune('a'+i))+"_p"] = fcat(strings.Repeat("x", i))
	}

	events := []*eventsv1.PredictionEvent{full, noGT, emptyFeatures, gtNoTime, gtEmptyLabels, unset, emptyEmb, many}
	var rows []archiveRow
	raws := map[string][]byte{}
	for i, ev := range events {
		raw := mustMarshal(t, ev)
		raws[ev.Metadata.EventId] = raw
		rows = append(rows, toRow(ev, raw, PredictionsRawTopic, 2, int64(100+i)))
	}
	body, err := encodeParquet(rows, tenantA)
	if err != nil {
		t.Fatal(err)
	}
	got := readObject(t, body)
	if len(got) != len(events) {
		t.Fatalf("rows = %d, want %d", len(got), len(events))
	}
	for i, r := range got {
		want := events[i]
		rebuilt, err := rowToEvent(r)
		if err != nil {
			t.Fatalf("%s: %v", want.Metadata.EventId, err)
		}
		if !proto.Equal(rebuilt, want) {
			t.Fatalf("%s: structured columns lost information\n got: %v\nwant: %v", want.Metadata.EventId, rebuilt, want)
		}
		if string(r.EventProtobuf) != string(raws[want.Metadata.EventId]) {
			t.Fatalf("%s: event_protobuf is not the exact original bytes", want.Metadata.EventId)
		}
		var fromBytes eventsv1.PredictionEvent
		if err := proto.Unmarshal(r.EventProtobuf, &fromBytes); err != nil || !proto.Equal(&fromBytes, want) {
			t.Fatalf("%s: event_protobuf does not decode to the original", want.Metadata.EventId)
		}
		if r.KafkaTopic != PredictionsRawTopic || r.KafkaPartition != 2 || r.KafkaOffset != int64(100+i) {
			t.Fatalf("kafka coordinates = %s/%d/%d", r.KafkaTopic, r.KafkaPartition, r.KafkaOffset)
		}
	}
	// Top-level columns hold the expected values with full nanosecond precision.
	r0 := got[0]
	if r0.EventID != "e-full" || r0.TenantID != tenantA || r0.ModelID != modelA || r0.ModelVersionID != verA ||
		r0.TraceID != "4bf92f3577b34da6a3ce929d0e0e4736" || !r0.OccurredAt.Equal(day1) || r0.OccurredAt.Nanosecond() != 123456789 ||
		!r0.HasGroundTruth || !r0.GroundTruthHasObserved || !r0.GroundTruthObservedAt.Equal(day1.Add(time.Hour)) {
		t.Fatalf("top-level columns = %+v", r0)
	}
	if got[1].HasGroundTruth || got[1].GroundTruthHasObserved || len(got[1].GroundTruthLabels) != 0 {
		t.Fatal("absent ground truth not preserved as absent")
	}
	if !got[3].HasGroundTruth || got[3].GroundTruthHasObserved {
		t.Fatal("ground truth without observed_at must be present with observed_at absent")
	}
	if !got[4].HasGroundTruth {
		t.Fatal("ground truth with empty labels must still be present")
	}
	kinds := map[string]string{}
	for _, nv := range r0.Features {
		kinds[nv.Name] = nv.Kind
	}
	if kinds["age"] != "numeric" || kinds["country"] != "categorical" || kinds["is_member"] != "boolean" || kinds["embedding"] != "embedding" {
		t.Fatalf("feature kinds = %v", kinds)
	}
}

func TestParquet_RefusesMixedTenants(t *testing.T) {
	a := fullEvent(tenantA, day1, "a")
	b := fullEvent(tenantB, day1, "b")
	rows := []archiveRow{toRow(a, mustMarshal(t, a), PredictionsRawTopic, 0, 1), toRow(b, mustMarshal(t, b), PredictionsRawTopic, 0, 2)}
	if _, err := encodeParquet(rows, tenantA); err == nil || !strings.Contains(err.Error(), "tenant isolation") {
		t.Fatalf("mixed-tenant file was not refused: %v", err)
	}
	if _, err := encodeParquet(nil, tenantA); err == nil {
		t.Fatal("empty file was not refused")
	}
}
