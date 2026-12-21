package main

// Task 29 (ADR-0019): the concept-evaluation loop without a database: day
// suppression grammar, the event built from a queue row, the lookback, and
// what is finished, retried or refused.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestConcept_SuppressionGrammar(t *testing.T) {
	for s, want := range map[string]time.Duration{"1d": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour} {
		if got, err := parseConceptSuppressionWindow(s); err != nil || got != want {
			t.Errorf("%s: %v %v", s, got, err)
		}
	}
	for _, s := range []string{"0d", "31d", "07d", "1h", "7", "d", ""} {
		if _, err := parseConceptSuppressionWindow(s); err == nil {
			t.Errorf("%s accepted", s)
		}
	}
	def := 7 * 24 * time.Hour
	if conceptRuleWindow(nil, def) != def || conceptRuleWindow(strp("2d"), def) != 48*time.Hour || conceptRuleWindow(strp("1h"), def) != def {
		t.Error("conceptRuleWindow")
	}
}

func TestConcept_DecideIgnoresTheWatermarkForConceptDays(t *testing.T) {
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	state := &evalState{LastWindowStart: day.Add(72 * time.Hour)}
	if got := decide(state, nil, day, day.Add(24*time.Hour), true); got != outcomeStale {
		t.Fatalf("stream semantics: %s", got)
	}
	// process passes no state for concept days: a breach of an older day is a new alert
	if got := decide(nil, nil, day, day.Add(24*time.Hour), true); got != outcomeNewAlert {
		t.Fatalf("concept day: %s", got)
	}
	// a revised older day before the open alert's suppressed_until is evidence only
	open := &openAlert{Status: "new", SuppressedUntil: day.Add(10 * 24 * time.Hour)}
	if got := decide(nil, open, day, day.Add(24*time.Hour), true); got != outcomeEvidence {
		t.Fatalf("revised day: %s", got)
	}
}

func TestConcept_EventFromRow(t *testing.T) {
	it := conceptItem{ID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", TenantID: "11111111-1111-4111-8111-111111111111",
		ModelVersionID: "22222222-2222-4222-8222-222222222222", Label: "is_fraud",
		Day: time.Date(2026, 12, 18, 0, 0, 0, 0, time.FixedZone("x", 3600)), Metrics: map[string]float64{"accuracy": 0.5, "cusum_accuracy": 6}}
	ev, err := conceptEvent(it)
	if err != nil || !ev.Concept || ev.WindowStart != time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC) ||
		ev.WindowEnd.Sub(ev.WindowStart) != 24*time.Hour || len(ev.Measurements) != 2 ||
		ev.Measurements[measurementKey{"is_fraud", "accuracy"}].Value != 0.5 {
		t.Fatalf("event: %+v %v", ev, err)
	}
	for _, bad := range []conceptItem{{TenantID: "x", ModelVersionID: it.ModelVersionID, Label: "y", Metrics: it.Metrics},
		{TenantID: it.TenantID, ModelVersionID: it.ModelVersionID, Label: "", Metrics: it.Metrics},
		{TenantID: it.TenantID, ModelVersionID: it.ModelVersionID, Label: "y"}} {
		if _, err := conceptEvent(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if errorCode("data_exception 22003") != "data_exception" || errorCode("") != "failed" {
		t.Error("errorCode")
	}
}

type fakeConceptDB struct {
	items    []conceptItem
	finished map[string]*string
	evs      []*measurementEvent
	err      error
}

func (f *fakeConceptDB) claimConcept(context.Context, int) ([]conceptItem, error) {
	out := f.items
	f.items = nil
	return out, nil
}

func (f *fakeConceptDB) finishConcept(_ context.Context, id string, code *string) error {
	f.finished[id] = code
	return nil
}

func (f *fakeConceptDB) process(_ context.Context, ev *measurementEvent) (processResult, error) {
	f.evs = append(f.evs, ev)
	return processResult{Rules: 1}, f.err
}

func TestConcept_LoopFinishesRetriesAndRefuses(t *testing.T) {
	now := time.Date(2026, 12, 19, 5, 0, 0, 0, time.UTC)
	row := func(id string, daysAgo int) conceptItem {
		return conceptItem{ID: id, TenantID: "11111111-1111-4111-8111-111111111111", ModelVersionID: "22222222-2222-4222-8222-222222222222",
			Label: "y", Day: now.AddDate(0, 0, -daysAgo), Metrics: map[string]float64{"accuracy": 0.5}}
	}
	db := &fakeConceptDB{finished: map[string]*string{}, items: []conceptItem{row("ok", 1), row("old", 31), {ID: "bad"}}}
	l := &conceptLoop{db: db, log: newTestLogger(&logBuffer{}), lookback: 30, batch: 16, now: func() time.Time { return now }}
	if n, err := l.once(context.Background()); n != 3 || err != nil {
		t.Fatalf("once: %d %v", n, err)
	}
	if c, ok := db.finished["ok"]; !ok || c != nil || len(db.evs) != 1 {
		t.Fatalf("evaluated row: %v %v", c, db.evs)
	}
	if c := db.finished["old"]; c == nil || *c != "outside_revision_window" {
		t.Fatalf("old row: %v", c)
	}
	if c := db.finished["bad"]; c == nil || *c != "invalid_row" {
		t.Fatalf("bad row: %v", c)
	}
	// retryable: left claimed (not finished); permanent: finished with its reason
	db = &fakeConceptDB{finished: map[string]*string{}, items: []conceptItem{row("r", 1)}, err: errors.New("connection reset")}
	l.db = db
	l.once(context.Background())
	if _, ok := db.finished["r"]; ok {
		t.Fatal("a retryable failure was finished")
	}
	db = &fakeConceptDB{finished: map[string]*string{}, items: []conceptItem{row("p", 1)}, err: &pgconn.PgError{Code: "23514"}}
	l.db = db
	l.once(context.Background())
	if c := db.finished["p"]; c == nil || *c != "check_violation" {
		t.Fatalf("permanent failure: %v", c)
	}
}
