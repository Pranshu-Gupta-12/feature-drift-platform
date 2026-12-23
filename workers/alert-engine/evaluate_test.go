package main

import (
	"math"
	"testing"
	"time"
)

// AE-04: exact comparison semantics below, at and above the threshold.
func TestEvaluate_Comparisons(t *testing.T) {
	const th = 0.2
	for _, c := range []struct {
		cmp                 string
		below, equal, above bool
	}{
		{"gt", false, false, true}, {"gte", false, true, true}, {"lt", true, false, false}, {"lte", true, true, false},
	} {
		got := []bool{breaches(c.cmp, math.Nextafter(th, 0), th), breaches(c.cmp, th, th), breaches(c.cmp, math.Nextafter(th, 1), th)}
		if got[0] != c.below || got[1] != c.equal || got[2] != c.above {
			t.Fatalf("%s: below/equal/above = %v", c.cmp, got)
		}
	}
	if breaches("eq", 1, 1) || breaches("", 1, 0) {
		t.Fatal("unknown comparison must never breach")
	}
}

func TestEvaluate_SuppressionWindowGrammar(t *testing.T) {
	for raw, want := range map[string]time.Duration{"5m": 5 * time.Minute, "10080m": 10080 * time.Minute, "1h": time.Hour, "168h": 168 * time.Hour} {
		if got, err := parseSuppressionWindow(raw); err != nil || got != want {
			t.Fatalf("%s = %v, %v", raw, got, err)
		}
	}
	for _, raw := range []string{"", "0m", "3m", "6m", "10085m", "0h", "169h", "05m", "1d", "1H", " 1h", "1h "} {
		if _, err := parseSuppressionWindow(raw); err == nil {
			t.Fatalf("%q accepted", raw)
		}
	}
	def := 45 * time.Minute
	if ruleWindow(nil, def) != def || ruleWindow(strp("2h"), def) != 2*time.Hour || ruleWindow(strp("bogus"), def) != def {
		t.Fatal("ruleWindow")
	}
}

// AE-09, AE-10, AE-14, AE-16, AE-17, AE-60: the lifecycle decision,
// including the inclusive suppression boundary.
func TestEvaluate_Decide(t *testing.T) {
	ws := t0
	we := ws.Add(windowLen)
	open := func(status string, until time.Time) *openAlert {
		return &openAlert{ID: "a", Status: status, SuppressedUntil: until}
	}
	st := &evalState{LastWindowStart: ws.Add(-windowLen)}
	cases := map[string]struct {
		state    *evalState
		open     *openAlert
		breached bool
		want     outcome
	}{
		"first breach":                      {nil, nil, true, outcomeNewAlert},
		"first no breach":                   {nil, nil, false, outcomeNoBreach},
		"duplicate window":                  {&evalState{LastWindowStart: ws}, nil, true, outcomeStale},
		"older window":                      {&evalState{LastWindowStart: ws.Add(windowLen)}, nil, true, outcomeStale},
		"inside suppression":                {st, open("new", we.Add(time.Nanosecond)), true, outcomeEvidence},
		"exactly at expiry (inclusive)":     {st, open("new", we), true, outcomeReminder},
		"after expiry":                      {st, open("new", we.Add(-windowLen)), true, outcomeReminder},
		"escalated after expiry":            {st, open("escalated", we), true, outcomeReminder},
		"acknowledged after expiry":         {st, open("acknowledged", we.Add(-time.Hour)), true, outcomeEvidence},
		"recovery keeps alert open":         {st, open("new", we), false, outcomeNoBreach},
		"legacy open alert (NULL until)":    {st, open("new", time.Time{}), true, outcomeReminder},
		"resolved alert is not open → new":  {st, nil, true, outcomeNewAlert},
		"stale beats breach and open alert": {&evalState{LastWindowStart: ws}, open("new", time.Time{}), true, outcomeStale},
	}
	for name, c := range cases {
		if got := decide(c.state, c.open, ws, we, c.breached); got != c.want {
			t.Fatalf("%s: %s, want %s", name, got, c.want)
		}
	}
	// One window before the boundary vs. at it (5-minute windows, W = 1h).
	until := t0.Add(time.Hour)
	if decide(st, open("new", until), until.Add(-2*windowLen), until.Add(-windowLen), true) != outcomeEvidence ||
		decide(st, open("new", until), until.Add(-windowLen), until, true) != outcomeReminder {
		t.Fatal("boundary")
	}
}

func TestEvaluate_ConsecutiveCount(t *testing.T) {
	if nextConsecutive(nil, true) != 1 || nextConsecutive(nil, false) != 0 ||
		nextConsecutive(&evalState{ConsecutiveBreaches: 4}, true) != 5 || nextConsecutive(&evalState{ConsecutiveBreaches: 4}, false) != 0 {
		t.Fatal("consecutive")
	}
}

// Task 39A (ADR-0029): the critical decision, escalation once, and the count
// of prediction days.
func TestR39A_CriticalBreach(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	n := func(v int) *int { return &v }
	for name, c := range map[string]struct {
		set         criticalSettings
		cmp         string
		value       float64
		consecutive int
		want        bool
	}{
		"no settings":            {criticalSettings{}, "gt", 99, 9999, false},
		"value below":            {criticalSettings{Threshold: f(0.4)}, "gt", 0.3, 50, false},
		"gt at the value":        {criticalSettings{Threshold: f(0.4)}, "gt", 0.4, 1, false},
		"gte at the value":       {criticalSettings{Threshold: f(0.4)}, "gte", 0.4, 1, true},
		"value beyond":           {criticalSettings{Threshold: f(0.4)}, "gt", 0.41, 1, true},
		"accuracy falls further": {criticalSettings{Threshold: f(0.6)}, "lt", 0.5, 1, true},
		"accuracy not so low":    {criticalSettings{Threshold: f(0.6)}, "lt", 0.7, 1, false},
		"one short":              {criticalSettings{After: n(3)}, "gt", 0.3, 2, false},
		"third in a row":         {criticalSettings{After: n(3)}, "gt", 0.3, 3, true},
		"either is enough":       {criticalSettings{Threshold: f(0.4), After: n(3)}, "gt", 0.3, 3, true},
	} {
		if got := criticalBreach(c.set, c.cmp, c.value, c.consecutive); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestR39A_EscalateOnceAndOneWay(t *testing.T) {
	warning := &openAlert{Status: "new", Severity: severityWarning}
	acked := &openAlert{Status: "acknowledged", Severity: severityWarning}
	critical := &openAlert{Status: "escalated", Severity: severityCritical}
	for name, c := range map[string]struct {
		out      outcome
		open     *openAlert
		critical bool
		want     outcome
	}{
		"inside suppression":  {outcomeEvidence, warning, true, outcomeEscalated},
		"instead of reminder": {outcomeReminder, warning, true, outcomeEscalated},
		"acknowledged":        {outcomeEvidence, acked, true, outcomeEscalated},
		"not critical":        {outcomeReminder, warning, false, outcomeReminder},
		"already critical":    {outcomeEvidence, critical, true, outcomeEvidence},
		"critical reminder":   {outcomeReminder, critical, true, outcomeReminder},
		"new alert":           {outcomeNewAlert, nil, true, outcomeNewAlert},
		"no breach":           {outcomeNoBreach, nil, false, outcomeNoBreach},
	} {
		if got := escalate(c.out, c.open, c.critical); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
}

func TestR39A_ADayCountsOnce(t *testing.T) {
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	st := func(n int) *evalState { return &evalState{LastWindowStart: day, ConsecutiveBreaches: n} }
	for name, c := range map[string]struct {
		state    *evalState
		day      time.Time
		breached bool
		want     int
	}{
		"first day":                    {nil, day, true, 1},
		"next day":                     {st(2), day.AddDate(0, 0, 1), true, 3},
		"next day fine":                {st(2), day.AddDate(0, 0, 1), false, 0},
		"same day again":               {st(2), day, true, 2},
		"same day now breaches":        {st(0), day, true, 1},
		"same day no longer breaches":  {st(2), day, false, 0},
		"older day breaches":           {st(2), day.AddDate(0, 0, -1), true, 2},
		"older day no longer breaches": {st(2), day.AddDate(0, 0, -1), false, 2},
	} {
		if got := nextConsecutiveDay(c.state, c.day, c.breached); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}
}
