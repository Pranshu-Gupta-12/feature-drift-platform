package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/feature-drift-platform/workers/stream-worker/gen/eventsv1"
)

const (
	tenantA  = "11111111-1111-4111-8111-111111111111"
	tenantB  = "22222222-2222-4222-8222-222222222222"
	modelA   = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	versionA = "a1a1a1a1-a1a1-4a1a-8a1a-a1a1a1a1a1a1"
	versionB = "b1b1b1b1-b1b1-4b1b-8b1b-b1b1b1b1b1b1"
)

// t0 is a 5-minute boundary used as a reference window start.
var t0 = time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)

func num(v float64) *eventsv1.FeatureValue {
	return &eventsv1.FeatureValue{Kind: &eventsv1.FeatureValue_NumericValue{NumericValue: v}}
}
func cat(v string) *eventsv1.FeatureValue {
	return &eventsv1.FeatureValue{Kind: &eventsv1.FeatureValue_CategoricalValue{CategoricalValue: v}}
}
func boolean(v bool) *eventsv1.FeatureValue {
	return &eventsv1.FeatureValue{Kind: &eventsv1.FeatureValue_BooleanValue{BooleanValue: v}}
}
func emb(v ...float64) *eventsv1.FeatureValue {
	return &eventsv1.FeatureValue{Kind: &eventsv1.FeatureValue_EmbeddingValue{EmbeddingValue: &eventsv1.EmbeddingValue{Values: v}}}
}

// predEvent builds a PredictionEvent like Task 12 produces.
func predEvent(tenant, version string, occurred time.Time, features map[string]*eventsv1.FeatureValue) *eventsv1.PredictionEvent {
	return &eventsv1.PredictionEvent{
		Metadata: &eventsv1.EventMetadata{
			EventId:    "evt-" + occurred.Format(time.RFC3339Nano),
			TenantId:   tenant,
			TraceId:    "4bf92f3577b34da6a3ce929d0e0e4736",
			OccurredAt: timestamppb.New(occurred),
		},
		ModelId:        modelA,
		ModelVersionId: version,
		Features:       features,
		Prediction:     map[string]*eventsv1.FeatureValue{"score": num(0.5)},
	}
}

func mustMarshal(t testing.TB, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// decoded returns a decodedEvent for tracker tests.
func decoded(t testing.TB, tenant, version string, occurred time.Time, features map[string]*eventsv1.FeatureValue) *decodedEvent {
	t.Helper()
	ev, err := decodeEvent(mustMarshal(t, predEvent(tenant, version, occurred, features)), "")
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

// logBuffer collects JSON slog output for assertions.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// entries returns the decoded log lines whose "event" equals name.
func (l *logBuffer) entries(name string) []map[string]any {
	var out []map[string]any
	for _, line := range strings.Split(l.String(), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil && m["event"] == name {
			out = append(out, m)
		}
	}
	return out
}

func newTestLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
}
