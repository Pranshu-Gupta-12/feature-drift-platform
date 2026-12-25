package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

var (
	start = time.Date(2026, 12, 25, 12, 34, 0, 0, time.UTC) // 6:04 pm in India
	gone  = errors.New("gone")
)

func goodQueue() queueState {
	return queueState{Ready: true, Received: 100,
		Programs:   []programState{{Name: "Drift calculation", Running: true, Waiting: 7, Oldest: 90 * time.Second}, {Name: "Alert routing", Running: true}},
		Workspaces: map[string]time.Duration{wsB: 0, wsA: 90 * time.Second}}
}

func goodTotals() totals {
	return totals{Oldest: map[string]time.Duration{"upload": time.Minute, "repair": 0}, Workspaces: map[string]string{wsA: "Sample bank", wsB: "Sample shop"}}
}

func texts(w *watcher) string {
	var out []string
	for _, x := range w.latest().Warnings {
		out = append(out, x.Text)
	}
	return strings.Join(out, "\n")
}

// Every warning, word for word, once its trouble has lasted.
func TestCheck_Warnings(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(q *queueState, d *totals, qErr, dErr *error)
		want   string
	}{
		{"nothing", func(*queueState, *totals, *error, *error) {}, ""},
		{"queue", func(_ *queueState, _ *totals, qErr, _ *error) { *qErr = gone }, "The message queue does not answer."},
		{"database", func(_ *queueState, _ *totals, _, dErr *error) { *dErr = gone }, "The database does not answer."},
		{"stopped", func(q *queueState, _ *totals, _, _ *error) { q.Programs[1].Running = false }, "Alert routing is not running."},
		{"behind", func(q *queueState, _ *totals, _, _ *error) { q.Programs[1].Oldest = 11 * time.Minute }, "Alert routing is more than 10 minutes behind."},
		{"exactly the limit", func(q *queueState, _ *totals, _, _ *error) { q.Programs[1].Oldest = 10 * time.Minute }, ""},
		{"late, one workspace", func(q *queueState, _ *totals, _, _ *error) {
			q.Programs[0].Oldest, q.Workspaces[wsA] = 11*time.Minute, 11*time.Minute
		}, "Drift results are more than 10 minutes late for Sample bank."},
		{"late, two workspaces", func(q *queueState, _ *totals, _, _ *error) {
			q.Workspaces[wsA], q.Workspaces[wsB] = 11*time.Minute, 12*time.Minute
		}, "Drift results are more than 10 minutes late for Sample bank and Sample shop."},
		{"late, many workspaces", func(q *queueState, d *totals, _, _ *error) {
			for i, name := range []string{"E", "D", "C\r\nBcc: x", "A"} {
				id := strings.Repeat(string(rune('1'+i)), 8) + "-0000-4000-8000-000000000001"
				q.Workspaces[id], d.Workspaces[id] = 11*time.Minute, name
			}
		}, "Drift results are more than 10 minutes late for A, CBcc: x, D and 1 more."},
		{"late, without a name", func(q *queueState, d *totals, _, _ *error) {
			q.Workspaces[wsA] = 11 * time.Minute
			delete(d.Workspaces, wsA)
		}, "Drift results are more than 10 minutes late for " + wsA + "."},
		{"jobs", func(_ *queueState, d *totals, _, _ *error) {
			for _, j := range jobNames {
				d.Oldest[j.kind] = 11 * time.Minute
			}
		}, "A file upload has been waiting for more than 10 minutes.\n" +
			"A baseline has been waiting for more than 10 minutes.\n" +
			"A model repair has been waiting for more than 10 minutes.\n" +
			"A reprocess job has been waiting for more than 10 minutes.\n" +
			"A results download has been waiting for more than 10 minutes.\n" +
			"An activity log download has been waiting for more than 10 minutes.\n" +
			"An alert has been waiting for more than 10 minutes.\n" +
			"An alert e-mail has been waiting for more than 10 minutes."},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWatcher()
			for at := time.Duration(0); at <= 2*time.Minute; at += checkEvery {
				q, d := goodQueue(), goodTotals()
				var qErr, dErr error
				c.change(&q, &d, &qErr, &dErr)
				w.check(start.Add(at), q, qErr, d, dErr)
			}
			if got := texts(w); got != c.want {
				t.Errorf("got\n%s\nwant\n%s", got, c.want)
			}
		})
	}
}

// A program that restarts is not a warning; two minutes without it is, and
// the warning begins when the program stopped.
func TestCheck_ShortStopIsNoWarning(t *testing.T) {
	w := newWatcher()
	stopped := goodQueue()
	stopped.Programs[0].Running = false
	w.check(start, stopped, nil, goodTotals(), nil)
	w.check(start.Add(119*time.Second), stopped, nil, goodTotals(), nil)
	if got := texts(w); got != "" {
		t.Fatalf("after 119 seconds: %s", got)
	}
	w.check(start.Add(2*time.Minute), stopped, nil, goodTotals(), nil)
	if got := w.latest().Warnings; len(got) != 1 || !got[0].Since.Equal(start) {
		t.Fatalf("after two minutes: %+v", got)
	}
	w.check(start.Add(3*time.Minute), goodQueue(), nil, goodTotals(), nil)
	w.check(start.Add(4*time.Minute), stopped, nil, goodTotals(), nil)
	if got := texts(w); got != "" {
		t.Errorf("stopped again just now: %s", got)
	}
}

// A number that is missing is not good news: a warning stays until the part
// that raised it answers again.
func TestCheck_MissingNumbersSolveNothing(t *testing.T) {
	w := newWatcher()
	q, d := goodQueue(), goodTotals()
	q.Programs[1].Running, q.Workspaces[wsA], d.Oldest["upload"] = false, 11*time.Minute, 11*time.Minute
	w.check(start, q, nil, d, nil)
	w.check(start.Add(2*time.Minute), q, nil, d, nil)
	const all = "Alert routing is not running.\nDrift results are more than 10 minutes late for Sample bank.\nA file upload has been waiting for more than 10 minutes."
	if got := texts(w); got != all {
		t.Fatalf("got\n%s", got)
	}
	w.check(start.Add(3*time.Minute), queueState{}, gone, totals{}, gone)
	if got := texts(w); got != all {
		t.Errorf("without any answer:\n%s", got)
	}
	early := goodQueue() // the program restarted: waiting times are not known yet
	early.Ready, early.Workspaces = false, map[string]time.Duration{}
	w.check(start.Add(4*time.Minute), early, nil, goodTotals(), nil)
	if got := texts(w); got != "Drift results are more than 10 minutes late for Sample bank." {
		t.Errorf("before the waiting times are known:\n%s", got)
	}
	w.check(start.Add(5*time.Minute), goodQueue(), nil, goodTotals(), nil)
	if got := texts(w); got != "" {
		t.Errorf("all well:\n%s", got)
	}
}

type sent struct{ to, subject, body string }

type outbox struct {
	mails []sent
	fails map[string]delivery.Outcome
}

func (o *outbox) send(_ context.Context, to, subject, body string) delivery.Result {
	if outcome, fails := o.fails[to]; fails {
		return delivery.Result{Outcome: outcome, Code: "smtp_x"}
	}
	o.mails = append(o.mails, sent{to, subject, body})
	return delivery.Result{Outcome: delivery.Delivered}
}

// One e-mail when it begins, one when it is solved, none in between.
func TestMail_OnceEach(t *testing.T) {
	w, o := newWatcher(), &outbox{}
	m := newMailer([]string{"op@example.test"}, "https://drift.example.test", o.send)
	stopped := goodQueue()
	stopped.Programs[0].Running = false
	for at := time.Duration(0); at < 10*time.Minute; at += checkEvery {
		m.deliver(context.Background(), w.check(start.Add(at), stopped, nil, goodTotals(), nil))
	}
	for at := 10 * time.Minute; at < 12*time.Minute; at += checkEvery {
		m.deliver(context.Background(), w.check(start.Add(at), goodQueue(), nil, goodTotals(), nil))
	}
	want := []sent{
		{"op@example.test", "Feature Drift: Drift calculation is not running.",
			"Drift calculation is not running.\nSince 25 Dec 2026, 6:04 pm.\n\nHealth page: https://drift.example.test\nTimes are in Indian Standard Time (IST).\n"},
		{"op@example.test", "Feature Drift: Solved: Drift calculation is not running.",
			"Solved: Drift calculation is not running.\nAt 25 Dec 2026, 6:14 pm.\n\nHealth page: https://drift.example.test\nTimes are in Indian Standard Time (IST).\n"},
	}
	if len(o.mails) != 2 || o.mails[0] != want[0] || o.mails[1] != want[1] {
		t.Errorf("got %q\nwant %q", o.mails, want)
	}
}

// Trouble that comes together is one e-mail. One that cannot be sent is tried
// again, and the operator who already has it does not get it twice.
func TestMail_TogetherAndAgain(t *testing.T) {
	o := &outbox{fails: map[string]delivery.Outcome{"b@example.test": delivery.Transient}}
	m := newMailer([]string{"a@example.test", "b@example.test"}, "https://drift.example.test", o.send)
	if errs := m.deliver(context.Background(), []news{{text: "One.", at: start}, {text: "Two.", at: start, solved: true}}); len(errs) != 1 {
		t.Errorf("errors: %v", errs)
	}
	if len(o.mails) != 1 || o.mails[0].to != "a@example.test" || o.mails[0].subject != "Feature Drift: 2 health messages" ||
		!strings.HasPrefix(o.mails[0].body, "One.\nSince 25 Dec 2026, 6:04 pm.\n\nSolved: Two.\nAt 25 Dec 2026, 6:04 pm.\n\n") {
		t.Fatalf("%q", o.mails)
	}
	o.fails = nil
	m.deliver(context.Background(), nil)
	if len(o.mails) != 2 || o.mails[1].to != "b@example.test" || o.mails[1].body != o.mails[0].body {
		t.Errorf("%q", o.mails)
	}
	m.deliver(context.Background(), nil)
	if len(o.mails) != 2 {
		t.Errorf("sent again: %q", o.mails)
	}
	// Refused for good: said once in the log, and not tried for ever.
	o.fails = map[string]delivery.Outcome{"a@example.test": delivery.Permanent}
	if errs := m.deliver(context.Background(), []news{{text: "Three.", at: start}}); len(errs) != 1 || strings.Contains(errs[0].Error(), "@") {
		t.Errorf("errors: %v", errs)
	}
	if errs := m.deliver(context.Background(), nil); len(errs) != 0 || len(o.mails) != 3 {
		t.Errorf("tried again: %v %q", errs, o.mails)
	}
}

// A subject line carries plain letters only; the name is in the text.
func TestMail_NameInAnotherScript(t *testing.T) {
	o := &outbox{}
	m := newMailer([]string{"a@example.test"}, "https://drift.example.test", o.send)
	m.deliver(context.Background(), []news{{text: "Drift results are late for \u092c\u0948\u0902\u0915.", at: start}})
	if len(o.mails) != 1 || o.mails[0].subject != "Feature Drift: 1 health message" || !strings.HasPrefix(o.mails[0].body, "Drift results are late for \u092c\u0948\u0902\u0915.\n") {
		t.Errorf("%q", o.mails)
	}
}

// Before a warning is raised nobody is told, so its end is no news either.
func TestMail_NothingForAShortStop(t *testing.T) {
	w := newWatcher()
	stopped := goodQueue()
	stopped.Programs[0].Running = false
	n := append(w.check(start, stopped, nil, goodTotals(), nil), w.check(start.Add(time.Minute), goodQueue(), nil, goodTotals(), nil)...)
	if len(n) != 0 {
		t.Errorf("news: %+v", n)
	}
}

// The graphs: one point for every five minutes, the last 24 hours, and none
// for a time in which the queue did not answer.
func TestPoints(t *testing.T) {
	w := newWatcher()
	q := goodQueue()
	at := start
	run := func(d time.Duration, err error, delay time.Duration) {
		for end := at.Add(d); at.Before(end); at = at.Add(checkEvery) {
			q.Received += 2
			q.Workspaces = map[string]time.Duration{wsA: delay, wsB: delay / 2}
			w.check(at, q, err, goodTotals(), nil)
		}
	}
	run(5*time.Minute, nil, 30*time.Second)
	run(5*time.Minute, nil, 200*time.Second)
	run(checkEvery, nil, 0)
	p := w.latest().Points
	if len(p) != 2 || !p[0].At.Equal(start) || !p[1].At.Equal(start.Add(5*time.Minute)) || p[0].Received != 40 || p[1].Received != 40 {
		t.Fatalf("%+v", p)
	}
	if p[0].Delay < 30 || p[1].Delay != 200 {
		t.Errorf("delays %v and %v, want the longest of each five minutes", p[0].Delay, p[1].Delay)
	}
	run(12*time.Minute, gone, 0)
	run(5*time.Minute+checkEvery, nil, 0)
	if p = w.latest().Points; len(p) != 3 || p[2].Received != 40 || p[2].At.Before(start.Add(22*time.Minute)) {
		t.Errorf("after 12 minutes without the queue: %+v", p)
	}
	at = at.Add(3 * time.Hour) // the computer slept
	run(5*time.Minute+checkEvery, nil, 0)
	if p = w.latest().Points; len(p) != 4 || p[3].Received != 40 {
		t.Errorf("after a sleep of three hours: %+v", p)
	}
	run(26*time.Hour, nil, 0)
	if p = w.latest().Points; len(p) != 288 || p[287].At.Sub(p[0].At) > 24*time.Hour {
		t.Errorf("%d points from %v to %v", len(p), p[0].At, p[len(p)-1].At)
	}
}

// A queue that was made anew counts from zero again: no negative numbers.
func TestPoints_QueueMadeAnew(t *testing.T) {
	w := newWatcher()
	q := goodQueue()
	w.check(start, q, nil, goodTotals(), nil)
	q.Received = 3
	w.check(start.Add(5*time.Minute), q, nil, goodTotals(), nil)
	if p := w.latest().Points; len(p) != 1 || p[0].Received != 0 {
		t.Errorf("%+v", p)
	}
}
