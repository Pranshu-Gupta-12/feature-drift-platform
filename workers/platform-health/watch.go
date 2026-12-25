package main

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

const (
	checkEvery  = 15 * time.Second
	late        = 10 * time.Minute // nothing should wait longer; drift results normally take up to 5½ minutes
	pointLength = 5 * time.Minute
	keepPoints  = int(24 * time.Hour / pointLength)
	nameLength  = 40 // of a workspace, which its owner chose
)

// jobNames are the kinds of migration 0043, as the operator sees them.
var jobNames = []struct{ kind, name string }{
	{"upload", "A file upload"},
	{"baseline", "A baseline"},
	{"repair", "A model repair"},
	{"reprocess", "A reprocess job"},
	{"drift_export", "A results download"},
	{"activity_export", "An activity log download"},
	{"alert", "An alert"},
	{"alert_email", "An alert e-mail"},
}

// report is what the Health page shows.
type report struct {
	CheckedAt time.Time      `json:"checked_at"`
	Warnings  []shownWarning `json:"warnings"`
	Programs  []shownProgram `json:"programs"` // empty when the queue does not answer
	Points    []point        `json:"points"`
	LateAfter int64          `json:"late_after_seconds"`
}

type shownWarning struct {
	Text  string    `json:"text"`
	Since time.Time `json:"since"`
}

type shownProgram struct {
	Name    string `json:"name"`
	Running bool   `json:"running"`
	Waiting int64  `json:"waiting"`
}

// point is five minutes of the graphs: the predictions that arrived, and the
// longest that a workspace's oldest one waited for the drift calculation.
type point struct {
	At       time.Time `json:"at"`
	Received int64     `json:"received"`
	Delay    int64     `json:"delay_seconds"`
}

// source is the part that has to answer before a warning can end.
type source int

const (
	itself source = iota
	theQueue
	theWaitingTimes // the queue, once it has been read
	theDatabase
)

// problem is something wrong right now. It becomes a warning after hold.
type problem struct {
	key, text string
	from      source
	hold      time.Duration
}

type warning struct {
	problem
	since  time.Time
	raised bool
}

// news is for the operator's e-mail: a warning that was raised or solved.
type news struct {
	text   string
	at     time.Time
	solved bool
}

// watcher compares every check with the ones before. The graphs' points are
// only in its memory.
type watcher struct {
	names  map[string]string // workspaces, as last read
	open   []*warning
	points []point
	part   *part // the five minutes that are running

	mu   sync.Mutex
	last *report
}

type part struct {
	at    time.Time
	total int64
	delay time.Duration
}

func newWatcher() *watcher { return &watcher{} }

// latest is the last check, nil before the first.
func (w *watcher) latest() *report {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.last
}

// check takes what the queue and the database said, or their errors.
func (w *watcher) check(now time.Time, q queueState, qErr error, t totals, tErr error) []news {
	if tErr == nil {
		w.names = t.Workspaces
	}
	answered := map[source]bool{itself: true, theQueue: qErr == nil, theWaitingTimes: qErr == nil && q.Ready, theDatabase: tErr == nil}
	out := w.compare(now, w.problems(q, t, answered), answered)
	w.measure(now, q, answered[theWaitingTimes])

	r := &report{CheckedAt: now.UTC().Truncate(time.Second), Warnings: []shownWarning{}, Programs: []shownProgram{},
		Points: append([]point{}, w.points...), LateAfter: int64(late / time.Second)}
	for _, o := range w.open {
		if o.raised {
			r.Warnings = append(r.Warnings, shownWarning{o.text, o.since.UTC().Truncate(time.Second)})
		}
	}
	if answered[theQueue] {
		for _, p := range q.Programs {
			r.Programs = append(r.Programs, shownProgram{p.Name, p.Running, p.Waiting})
		}
	}
	w.mu.Lock()
	w.last = r
	w.mu.Unlock()
	return out
}

func (w *watcher) problems(q queueState, t totals, answered map[source]bool) []problem {
	var out []problem
	limit := fmt.Sprintf("more than %d minutes", int(late.Minutes()))
	if !answered[theQueue] {
		out = append(out, problem{"queue", "The message queue does not answer.", itself, time.Minute})
	}
	if !answered[theDatabase] {
		out = append(out, problem{"database", "The database does not answer.", itself, time.Minute})
	}
	if answered[theQueue] {
		for _, p := range q.Programs {
			if !p.Running {
				out = append(out, problem{"stopped " + p.Name, p.Name + " is not running.", theQueue, 2 * time.Minute})
			}
		}
	}
	if answered[theWaitingTimes] {
		for _, p := range q.Programs {
			if p.Oldest > late && p.Name != driftName { // the drift calculation: per workspace, below
				out = append(out, problem{"behind " + p.Name, p.Name + " is " + limit + " behind.", theWaitingTimes, 0})
			}
		}
		if names := w.lateWorkspaces(q); len(names) > 0 {
			out = append(out, problem{"drift", "Drift results are " + limit + " late for " + enumerate(names) + ".", theWaitingTimes, 0})
		}
	}
	if answered[theDatabase] {
		for _, j := range jobNames {
			if t.Oldest[j.kind] > late {
				out = append(out, problem{"job " + j.kind, j.name + " has been waiting for " + limit + ".", theDatabase, 0})
			}
		}
	}
	return out
}

// compare raises what has lasted, and ends what is over. A number that is
// missing ends nothing.
func (w *watcher) compare(now time.Time, problems []problem, answered map[source]bool) []news {
	var out []news
	current := map[string]problem{}
	for _, p := range problems {
		current[p.key] = p
	}
	var still []*warning
	for _, o := range w.open {
		p, wrong := current[o.key]
		switch {
		case wrong:
			o.problem = p // the workspaces in it may have changed
			delete(current, o.key)
		case answered[o.from]:
			if o.raised {
				out = append(out, news{o.text, now, true})
			}
			continue
		}
		still = append(still, o)
	}
	for _, p := range problems {
		if _, new := current[p.key]; new {
			still = append(still, &warning{problem: p, since: now})
		}
	}
	w.open = still
	for _, o := range w.open {
		if !o.raised && answered[o.from] && now.Sub(o.since) >= o.hold {
			o.raised = true
			out = append(out, news{o.text, o.since, false})
		}
	}
	return out
}

// measure adds to the graphs. A time in which the queue did not answer, or
// this computer slept, has no point.
func (w *watcher) measure(now time.Time, q queueState, known bool) {
	if !known {
		w.part = nil
		return
	}
	var delay time.Duration
	for _, d := range q.Workspaces {
		delay = max(delay, d)
	}
	if w.part == nil || now.Sub(w.part.at) >= 2*pointLength {
		w.part = &part{at: now, total: q.Received}
	}
	w.part.delay = max(w.part.delay, delay)
	if now.Sub(w.part.at) < pointLength {
		return
	}
	w.points = append(w.points, point{w.part.at.UTC().Truncate(time.Second), max(q.Received-w.part.total, 0), int64(w.part.delay / time.Second)})
	if extra := len(w.points) - keepPoints; extra > 0 {
		w.points = append([]point(nil), w.points[extra:]...)
	}
	w.part = &part{at: now, total: q.Received, delay: delay}
}

func (w *watcher) lateWorkspaces(q queueState) []string {
	var out []string
	for id, waited := range q.Workspaces {
		if waited <= late {
			continue
		}
		name := []rune(delivery.SanitizeText(w.names[id]))
		if len(name) == 0 {
			name = []rune(id)
		}
		out = append(out, string(name[:min(len(name), nameLength)]))
	}
	sort.Strings(out)
	return out
}

// enumerate writes "A", "A and B", "A, B and C" or "A, B, C and 4 more".
func enumerate(names []string) string {
	if len(names) > 3 {
		names = append(append([]string{}, names[:3]...), fmt.Sprintf("%d more", len(names)-3))
	}
	if len(names) == 1 {
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}
