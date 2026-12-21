package main

import (
	"math"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/feature-drift-platform/workers/stream-worker/gen/eventsv1"
)

func TestDecode_ValidEventMapsEveryKind(t *testing.T) {
	occurred := t0.Add(90*time.Second + 123*time.Millisecond)
	ev := predEvent(strings.ToUpper(tenantA), versionA, occurred, map[string]*eventsv1.FeatureValue{
		"age":     num(42.5),
		"country": cat("SE"),
		"active":  boolean(true),
		"vec":     emb(1, 2, 3),
		"unset":   {},
	})
	got, err := decodeEvent(mustMarshal(t, ev), "")
	if err != nil {
		t.Fatal(err)
	}
	if got.TenantID != tenantA || got.ModelVersionID != versionA || !got.OccurredAt.Equal(occurred) ||
		got.OccurredAt.Location() != time.UTC || got.TraceID != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("decoded = %+v", got)
	}
	byName := map[string]namedValue{}
	for _, f := range got.Features {
		byName[f.name] = f
	}
	if f := byName["age"]; !f.supported || f.value.kind != kindNumeric || f.value.num != 42.5 {
		t.Errorf("age = %+v", f)
	}
	if f := byName["country"]; !f.supported || f.value.kind != kindCategorical || f.value.str != "SE" {
		t.Errorf("country = %+v", f)
	}
	if f := byName["active"]; !f.supported || f.value.kind != kindBoolean || !f.value.b {
		t.Errorf("active = %+v", f)
	}
	if byName["vec"].supported || byName["unset"].supported {
		t.Errorf("embedding/unset must be unsupported: %+v %+v", byName["vec"], byName["unset"])
	}
	if len(got.Features) != 5 {
		t.Errorf("features = %d (prediction outputs must not be included)", len(got.Features))
	}
}

func TestDecode_NonFiniteNumericValuesAreKept(t *testing.T) {
	got, err := decodeEvent(mustMarshal(t, predEvent(tenantA, versionA, t0, map[string]*eventsv1.FeatureValue{
		"x": num(math.NaN()), "y": num(math.Inf(1)),
	})), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range got.Features {
		if !f.supported || f.value.kind != kindNumeric {
			t.Fatalf("%+v", f)
		}
	}
}

func TestDecode_TraceIDPrefersHeader(t *testing.T) {
	b := mustMarshal(t, predEvent(tenantA, versionA, t0, nil))
	got, err := decodeEvent(b, "header-trace")
	if err != nil || got.TraceID != "header-trace" {
		t.Fatalf("got %+v, %v", got, err)
	}
	got, err = decodeEvent(b, strings.Repeat("x", 500))
	if err != nil || len(got.TraceID) != maxTraceIDLen {
		t.Fatalf("trace not truncated: %d", len(got.TraceID))
	}
}

func TestDecode_PoisonReasons(t *testing.T) {
	valid := func() *eventsv1.PredictionEvent { return predEvent(tenantA, versionA, t0, nil) }
	cases := map[string]func() []byte{
		"protobuf_decode_failed": func() []byte { return []byte{0xff, 0xff, 0xff} },
		"missing_metadata": func() []byte {
			e := valid()
			e.Metadata = nil
			return mustMarshal(t, e)
		},
		"missing_tenant_id": func() []byte {
			e := valid()
			e.Metadata.TenantId = ""
			return mustMarshal(t, e)
		},
		"invalid_tenant_id": func() []byte {
			e := valid()
			e.Metadata.TenantId = "tenant-1"
			return mustMarshal(t, e)
		},
		"missing_model_version_id": func() []byte {
			e := valid()
			e.ModelVersionId = ""
			return mustMarshal(t, e)
		},
		"invalid_model_version_id": func() []byte {
			e := valid()
			e.ModelVersionId = "v1'; DROP TABLE x;--"
			return mustMarshal(t, e)
		},
		"missing_occurred_at": func() []byte {
			e := valid()
			e.Metadata.OccurredAt = nil
			return mustMarshal(t, e)
		},
		"invalid_occurred_at": func() []byte {
			e := valid()
			e.Metadata.OccurredAt = &timestamppb.Timestamp{Seconds: 1, Nanos: 2_000_000_000}
			return mustMarshal(t, e)
		},
	}
	for want, build := range cases {
		t.Run(want, func(t *testing.T) {
			_, err := decodeEvent(build(), "")
			reason, ok := isPoison(err)
			if !ok || reason != want {
				t.Fatalf("err = %v, want poison %q", err, want)
			}
			if strings.Contains(err.Error(), "DROP TABLE") {
				t.Fatal("poison error echoes payload")
			}
		})
	}
	if _, ok := isPoison(nil); ok {
		t.Fatal("nil is not poison")
	}
}

func TestWindowStartFor_Boundaries(t *testing.T) {
	cases := []struct {
		in   time.Time
		want time.Time
	}{
		{t0, t0}, // exact :00
		{t0.Add(4*time.Minute + 59*time.Second + 999*time.Millisecond), t0}, // :04:59.999
		{t0.Add(5 * time.Minute), t0.Add(5 * time.Minute)},                  // :05:00 opens the next window
		{t0.Add(-time.Nanosecond), t0.Add(-5 * time.Minute)},
		{time.Date(2026, 10, 7, 14, 3, 0, 0, time.FixedZone("UTC+2", 7200)), time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)}, // UTC alignment
		{time.Unix(-1, 0), time.Unix(-300, 0)},
	}
	for _, c := range cases {
		got := windowStartFor(c.in)
		if !got.Equal(c.want) || got.Location() != time.UTC {
			t.Errorf("windowStartFor(%s) = %s, want %s", c.in, got, c.want)
		}
	}
}
