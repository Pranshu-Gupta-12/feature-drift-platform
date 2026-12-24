package main

import (
	"encoding/json"
	"math/rand"
	"regexp"
	"strings"
	"testing"
	"time"

	eventsv1 "github.com/feature-drift-platform/tools/local-dev-stack/demo/seeder/gen/eventsv1"
)

var noon = time.Date(2026, 12, 24, 12, 3, 20, 0, time.UTC)

func TestSample_NormalDataHasItsOwnDay(t *testing.T) {
	for _, now := range []time.Time{noon, time.Date(2026, 12, 24, 0, 0, 1, 0, time.UTC), time.Date(2026, 12, 24, 23, 59, 59, 0, time.UTC)} {
		normal, earlier := normalData(now), earlierPredictions(now)
		if len(normal) != normalWindows*normalPerWindow || len(earlier) != (quietDays*quietWindows+historyWindows)*historyPerWindow {
			t.Fatalf("%d normal and %d earlier predictions", len(normal), len(earlier))
		}
		day := normal[0].At.Format(time.DateOnly)
		if last := normal[len(normal)-1].At.Format(time.DateOnly); last != day {
			t.Errorf("normal data lies on two days, %s and %s: a baseline reads one", day, last)
		}
		if first := earlier[0].At.Format(time.DateOnly); first <= day {
			t.Errorf("now %s: earlier predictions begin on %s, the normal data's day is %s", now, first, day)
		}
	}
}

// A repair needs answers from 5 days, and the batch run of the two nights
// before the first start (--profile full) something to measure on both.
func TestSample_AnswersFromEveryDayBefore(t *testing.T) {
	for _, now := range []time.Time{noon, time.Date(2026, 12, 24, 0, 0, 1, 0, time.UTC), time.Date(2026, 12, 24, 23, 59, 59, 0, time.UTC)} {
		days := map[string]bool{}
		for _, x := range earlierPredictions(now) {
			days[x.At.Format(time.DateOnly)] = true
		}
		for back := 1; back <= quietDays+1; back++ {
			if d := now.AddDate(0, 0, -back).Format(time.DateOnly); !days[d] {
				t.Errorf("now %s: nothing on %s", now, d)
			}
		}
	}
}

func TestSample_EarlierPredictionsFillWholeWindows(t *testing.T) {
	s := earlierPredictions(noon)
	perWindow := map[time.Time]int{}
	for i, x := range s {
		perWindow[x.At.Truncate(window)]++
		if i > 0 && !x.At.After(s[i-1].At) {
			t.Fatalf("prediction %d is not later than the one before", i)
		}
	}
	for w, n := range perWindow {
		if n != historyPerWindow {
			t.Errorf("window %s has %d predictions", w, n)
		}
	}
	if end := s[len(s)-1].At.Truncate(window).Add(window); !end.Equal(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)) {
		t.Errorf("the last window ends at %s, want the last full one", end)
	}
}

func TestSample_ChangeComesInTheLastSixHours(t *testing.T) {
	for _, c := range []struct {
		before time.Duration
		want   float64
	}{{24 * time.Hour, 0}, {6 * time.Hour, 0}, {5 * time.Hour, 0.5}, {4 * time.Hour, 1}, {0, 1}} {
		if got := changeAt(noon.Add(-c.before), noon); got != c.want {
			t.Errorf("%s before the end: %v, want %v", c.before, got, c.want)
		}
	}
}

func TestSample_IsTheSameEveryTime(t *testing.T) {
	a, b := normalData(noon), normalData(noon)
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("prediction %d differs between two runs", i)
		}
	}
	uuid := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	seen := map[string]bool{}
	for _, kind := range []string{stepNormal, stepEarlier} {
		for i := 0; i < 1000; i++ {
			id := eventUUID(kind, i)
			if !uuid.MatchString(id) || seen[id] {
				t.Fatalf("event id %q is not a UUID or not unique", id)
			}
			seen[id] = true
		}
	}
}

// The sample must fit the version's own schemas, on both of its ways in.
func TestSample_FitsTheModelsSchemas(t *testing.T) {
	var features, outputs map[string]string
	if json.Unmarshal([]byte(featureSchema), &features) != nil || json.Unmarshal([]byte(predictionSchema), &outputs) != nil {
		t.Fatal("the schemas are not JSON objects")
	}
	p := invent(rand.New(rand.NewSource(3)), 1, true)

	kindOf := func(v *eventsv1.FeatureValue) string {
		switch v.GetKind().(type) {
		case *eventsv1.FeatureValue_NumericValue:
			return "number"
		case *eventsv1.FeatureValue_CategoricalValue:
			return "string"
		case *eventsv1.FeatureValue_BooleanValue:
			return "boolean"
		}
		return "?"
	}
	e := event("x", 0, noon, modelID, versionID, p.example())
	for want, got := range map[*map[string]string]map[string]*eventsv1.FeatureValue{&features: e.Features, &outputs: e.Prediction} {
		if len(*want) != len(got) {
			t.Errorf("event has %d fields, the schema %d", len(got), len(*want))
		}
		for name, kind := range *want {
			if kindOf(got[name]) != kind {
				t.Errorf("event field %s is a %s, want %s", name, kindOf(got[name]), kind)
			}
		}
	}

	raw, err := predictionRequest(p)
	if err != nil {
		t.Fatal(err)
	}
	var req struct {
		Events []struct {
			Features   map[string]any `json:"features"`
			Prediction map[string]any `json:"prediction"`
			Truth      map[string]any `json:"ground_truth"`
		} `json:"events"`
	}
	if err := json.Unmarshal(raw, &req); err != nil || len(req.Events) != 1 {
		t.Fatalf("request: %v, %d events", err, len(req.Events))
	}
	jsonKind := func(v any) string {
		switch v.(type) {
		case float64:
			return "number"
		case string:
			return "string"
		case bool:
			return "boolean"
		}
		return "?"
	}
	for name, kind := range features {
		if got := jsonKind(req.Events[0].Features[name]); got != kind {
			t.Errorf("request field %s is a %s, want %s", name, got, kind)
		}
	}
	for name, kind := range outputs {
		if got := jsonKind(req.Events[0].Prediction[name]); got != kind {
			t.Errorf("request output %s is a %s, want %s", name, got, kind)
		}
	}
	if jsonKind(req.Events[0].Truth["is_fraud"]) != "boolean" {
		t.Error("the request has no true answer")
	}
}

func TestSample_ModelIsRightLessOftenAfterEachChange(t *testing.T) {
	right := func(change float64, newFraud bool) (share, flagged float64) {
		r := rand.New(rand.NewSource(4))
		const n = 20000
		ok, fraud := 0, 0
		for i := 0; i < n; i++ {
			p := invent(r, change, newFraud)
			if p.FraudScore < 0 || p.FraudScore > 1 || p.Amount <= 0 || p.AccountAgeDays < 0 {
				t.Fatalf("impossible prediction %+v", p)
			}
			if p.IsFraud == p.WasFraud {
				ok++
			}
			if p.IsFraud {
				fraud++
			}
		}
		return float64(ok) / n, float64(fraud) / n
	}
	before, flagged := right(0, false)
	quiet, _ := right(0, true)
	after, _ := right(1, true)
	if before < 0.94 || before > 0.98 || quiet < 0.89 || quiet > 0.93 || after < 0.82 || after > 0.87 {
		t.Errorf("right %.3f before, %.3f with the new fraud, %.3f when the inputs have changed too", before, quiet, after)
	}
	if flagged < 0.02 || flagged > 0.2 {
		t.Errorf("%.3f of normal traffic is flagged as fraud", flagged)
	}
}

func TestStore_RowsUsed(t *testing.T) {
	for stats, want := range map[string]int{
		`{"features":{"amount":{"counts":[1,2,3]}}}`:              6,
		`{"features":{"merchant_type":{"counts":{"a":4,"b":5}}}}`: 9,
		`{}`: 0, `null`: 0,
	} {
		if got := rowsUsed([]byte(stats)); got != want {
			t.Errorf("%s: %d, want %d", stats, got, want)
		}
	}
}

func TestWelcome_SaysWhereAndWho(t *testing.T) {
	w := welcome(config{site: "http://localhost:8000", mail: "http://localhost:8025", email: "demo@fddp.localhost", passwordToShow: "pw"})
	for _, want := range []string{"The demo is ready.", "http://localhost:8000", "http://localhost:8025", "demo@fddp.localhost", modelName, "invented", "not for production"} {
		if !strings.Contains(w, want) {
			t.Errorf("the welcome text lacks %q", want)
		}
	}
}
