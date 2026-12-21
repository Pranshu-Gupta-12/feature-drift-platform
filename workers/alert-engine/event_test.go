package main

import (
	"errors"
	"math"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
)

const (
	tA = "11111111-1111-4111-8111-111111111111"
	vA = "a1a1a1a1-a1a1-4a1a-8a1a-a1a1a1a1a1a1"
)

func okSpec() eventSpec {
	return eventSpec{tenant: tA, version: vA, start: t0, trace: "4bf92f3577b34da6a3ce929d0e0e4736",
		ms: []m{{"age", "psi", 0.3}, {"age", "ks", 0.5}, {"city", "chi_squared", 12.5}, {"city", "js_divergence", 0.1}}}
}

func expectInvalid(t *testing.T, name string, b []byte) {
	t.Helper()
	_, err := decodeEvent(b)
	var inv *invalidRecordError
	if !errors.As(err, &inv) {
		t.Fatalf("%s: err = %v, want invalidRecordError", name, err)
	}
	if retry, reason := classify(err); retry || reason == "" {
		t.Fatalf("%s: classified retry=%v reason=%q", name, retry, reason)
	}
}

func TestEvent_ValidDecodes(t *testing.T) {
	ev := okSpec().decoded(t)
	if ev.TenantID != tA || ev.ModelVersionID != vA || !ev.WindowStart.Equal(t0) || !ev.WindowEnd.Equal(t0.Add(windowLen)) ||
		ev.ComputedBy != "stream" || ev.ChunkCount != 1 || len(ev.Measurements) != 4 || ev.TraceID == "" {
		t.Fatalf("decoded %+v", ev)
	}
	if got := ev.Measurements[measurementKey{"city", "chi_squared"}]; got.Value != 12.5 {
		t.Fatalf("measurement %+v", got)
	}
	up := okSpec()
	up.tenant, up.version = strings.ToUpper(tA), strings.ToUpper(vA)
	if ev := up.decoded(t); ev.TenantID != tA || ev.ModelVersionID != vA {
		t.Fatal("ids not canonicalized to lowercase")
	}
	bad := okSpec()
	bad.trace = "has spaces and ; quotes'"
	if ev := bad.decoded(t); ev.TraceID != "" {
		t.Fatal("invalid trace id kept")
	}
}

// AE-05, AE-06, AE-18, AE-27: every structural, identity, metric and
// domain violation is a permanent, quarantinable record error.
func TestEvent_InvalidRecordsRejected(t *testing.T) {
	mod := func(f func(s *eventSpec)) []byte {
		s := okSpec()
		f(&s)
		return s.bytes(t)
	}
	cases := map[string][]byte{
		"undecodable":            []byte{0xff, 0xff, 0xff},
		"oversize":               make([]byte, MaxRecordBytes+1),
		"tenant not uuid":        mod(func(s *eventSpec) { s.tenant = "tenant-a'; DROP TABLE alerts; --" }),
		"empty tenant":           mod(func(s *eventSpec) { s.tenant = "" }),
		"version not uuid":       mod(func(s *eventSpec) { s.version = "v1" }),
		"unknown computed_by":    mod(func(s *eventSpec) { s.computedBy = "streaming" }),
		"chunk index past count": mod(func(s *eventSpec) { s.chunk, s.chunks = 2, 2 }),
		"negative chunk":         mod(func(s *eventSpec) { s.chunk = -1 }),
		"no measurements":        mod(func(s *eventSpec) { s.ms = nil }),
		"unsupported metric":     mod(func(s *eventSpec) { s.ms = []m{{"age", "wasserstein", 0.1}} }),
		"p-value metric":         mod(func(s *eventSpec) { s.ms = []m{{"age", "p_value", 0.1}} }),
		"NaN":                    mod(func(s *eventSpec) { s.ms = []m{{"age", "psi", math.NaN()}} }),
		"+Inf":                   mod(func(s *eventSpec) { s.ms = []m{{"age", "psi", math.Inf(1)}} }),
		"-Inf":                   mod(func(s *eventSpec) { s.ms = []m{{"age", "chi_squared", math.Inf(-1)}} }),
		"negative psi":           mod(func(s *eventSpec) { s.ms = []m{{"age", "psi", -0.01}} }),
		"ks above 1":             mod(func(s *eventSpec) { s.ms = []m{{"age", "ks", 1.0001}} }),
		"js above 1":             mod(func(s *eventSpec) { s.ms = []m{{"city", "js_divergence", 2}} }),
		"negative chi":           mod(func(s *eventSpec) { s.ms = []m{{"city", "chi_squared", -3}} }),
		"empty feature":          mod(func(s *eventSpec) { s.ms = []m{{"", "psi", 0.1}} }),
		"NUL in feature":         mod(func(s *eventSpec) { s.ms = []m{{"a\x00b", "psi", 0.1}} }),
		"duplicate pair":         mod(func(s *eventSpec) { s.ms = []m{{"age", "psi", 0.1}, {"age", "psi", 0.2}} }),
	}
	for name, b := range cases {
		expectInvalid(t, name, b)
	}
	noMeta := okSpec().proto()
	noMeta.Metadata = nil
	expectInvalid(t, "no metadata", mustProto(t, noMeta))
	noStart := okSpec().proto()
	noStart.WindowStart = nil
	expectInvalid(t, "no window_start", mustProto(t, noStart))
	reversed := okSpec().proto()
	reversed.WindowEnd = reversed.WindowStart
	expectInvalid(t, "empty window", mustProto(t, reversed))
	big := okSpec()
	big.ms = nil
	for i := 0; i <= MaxMeasurementsPerEvent; i++ {
		big.ms = append(big.ms, m{strings.Repeat("f", 5) + string(rune('a'+i%26)) + strings.Repeat("x", i/26), "psi", 0.1})
	}
	expectInvalid(t, "1001 measurements", big.bytes(t))
}

// Boundary values of every domain are valid; batch is valid input.
func TestEvent_DomainBoundariesAndBatch(t *testing.T) {
	s := okSpec()
	s.ms = []m{{"a", "psi", 0}, {"b", "ks", 0}, {"c", "ks", 1}, {"d", "js_divergence", 1}, {"e", "chi_squared", 1e300}, {"f", "psi", 1e300}}
	s.decoded(t)
	s.computedBy = "batch"
	if ev := s.decoded(t); ev.ComputedBy != "batch" {
		t.Fatal("batch must decode (and is ignored by the evaluator)")
	}
}

// Feature names longer than the Alert Rule Service limit are valid input
// but can never match a rule.
func TestEvent_LongFeatureNamesNotMatchable(t *testing.T) {
	s := okSpec()
	long := strings.Repeat("n", maxFeatureNameBytes+1)
	s.ms = []m{{long, "psi", 0.9}, {"age", "psi", 0.9}}
	f, mm := s.decoded(t).matchable()
	if len(f) != 1 || f[0] != "age" || mm[0] != "psi" {
		t.Fatalf("matchable = %v %v", f, mm)
	}
}

func TestEvent_DecodedIDsForQuarantine(t *testing.T) {
	if e, tn := decodedIDs(okSpec().bytes(t)); !isUUID(e) || tn != tA {
		t.Fatalf("ids %q %q", e, tn)
	}
	if e, tn := decodedIDs([]byte{0xff}); e != "" || tn != "" {
		t.Fatal("ids from garbage")
	}
	s := okSpec()
	s.tenant = strings.Repeat("x", 100)
	if _, tn := decodedIDs(s.bytes(t)); tn != "" {
		t.Fatal("over-long id kept")
	}
}

func mustProto(t *testing.T, msg proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
