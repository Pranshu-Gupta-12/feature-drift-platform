package main

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func TestRepairSamples_AnHourADayBeforeTheNormalData(t *testing.T) {
	for _, now := range []time.Time{noon, time.Date(2026, 12, 24, 0, 0, 1, 0, time.UTC), time.Date(2026, 12, 24, 23, 59, 59, 0, time.UTC)} {
		for _, m := range repairSamples {
			rows, days := m.rows(now), map[string]int{}
			for i, x := range rows {
				days[x.At.Format(time.DateOnly)]++
				if i > 0 && !x.At.After(rows[i-1].At) {
					t.Fatalf("%s: row %d is not later than the one before", m.name, i)
				}
			}
			if len(days) != repairDays || len(rows) != repairDays*repairPerDay {
				t.Errorf("%s: %d rows on %d days", m.name, len(rows), len(days))
			}
			if last, normal := rows[len(rows)-1].At, normalData(now)[0].At; last.Format(time.DateOnly) >= normal.Format(time.DateOnly) {
				t.Errorf("%s ends at %s, the normal data begins at %s", m.name, last, normal)
			}
		}
	}
}

// Every field of a sample must fit the version's own schemas, and no two
// samples may share an id.
func TestRepairSamples_FitTheirModels(t *testing.T) {
	ids := map[string]bool{modelID: true, versionID: true, tenantID: true, userID: true, ruleID: true, channelID: true, keyID: true}
	kind := func(v any) string {
		switch v := v.(type) {
		case float64:
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return "not a number"
			}
			return "number"
		case string:
			return "string"
		case bool:
			return "boolean"
		}
		return "?"
	}
	for _, m := range repairSamples {
		if ids[m.modelID] || ids[m.versionID] {
			t.Errorf("%s: an id is used twice", m.name)
		}
		ids[m.modelID], ids[m.versionID] = true, true
		if !strings.HasPrefix(m.name, "sample-") {
			t.Errorf("%s is not named as a sample", m.name)
		}
		var features, outputs map[string]string
		var spec struct{ Targets []struct{ Label string } }
		for raw, into := range map[string]any{m.features: &features, m.outputs: &outputs, m.spec: &spec} {
			if err := json.Unmarshal([]byte(raw), into); err != nil {
				t.Fatalf("%s: %v", m.name, err)
			}
		}
		for i, x := range m.rows(noon) {
			if len(x.features) != len(features) || len(x.prediction) != len(outputs) || len(x.label) != 1 {
				t.Fatalf("%s row %d: %+v", m.name, i, x)
			}
			for name, want := range features {
				if kind(x.features[name]) != want {
					t.Fatalf("%s row %d: %s is a %s, want %s", m.name, i, name, kind(x.features[name]), want)
				}
			}
			for name, want := range outputs {
				if kind(x.prediction[name]) != want {
					t.Fatalf("%s row %d: %s is a %s, want %s", m.name, i, name, kind(x.prediction[name]), want)
				}
			}
			if label := spec.Targets[0].Label; kind(x.label[label]) != outputs[label] {
				t.Fatalf("%s row %d: no correct answer", m.name, i)
			}
			if e := event(m.name, i, x.At, m.modelID, m.versionID, x.example); len(e.Features) != len(features) || len(e.GroundTruth.Labels) != 1 || e.ModelId != m.modelID {
				t.Fatalf("%s row %d: the event lacks a field", m.name, i)
			}
		}
	}
}
