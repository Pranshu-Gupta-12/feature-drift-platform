package main

import (
	"errors"
	"regexp"
	"strconv"
	"time"
)

// Pure evaluation logic (ADR-0008 D4–D8): no I/O, fully unit-testable.

// breaches reports whether value breaches threshold under comparison. An
// unknown comparison never breaches (the Alert Rule Service only stores
// gt, gte, lt, lte).
func breaches(comparison string, value, threshold float64) bool {
	switch comparison {
	case "gt":
		return value > threshold
	case "gte":
		return value >= threshold
	case "lt":
		return value < threshold
	case "lte":
		return value <= threshold
	}
	return false
}

// suppressionPattern is the Alert Rule Service grammar (Task 18): a
// positive integer without leading zeros followed by m or h.
var suppressionPattern = regexp.MustCompile(`^([1-9][0-9]{0,4})(m|h)$`)

var errBadWindow = errors.New("invalid suppression window")

// parseSuppressionWindow parses <n>m (5-10080, multiple of 5) or <n>h
// (1-168), exactly as the Alert Rule Service validates it.
func parseSuppressionWindow(s string) (time.Duration, error) {
	m := suppressionPattern.FindStringSubmatch(s)
	if m == nil {
		return 0, errBadWindow
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, errBadWindow
	}
	if m[2] == "m" {
		if n < 5 || n > 10080 || n%5 != 0 {
			return 0, errBadWindow
		}
		return time.Duration(n) * time.Minute, nil
	}
	if n < 1 || n > 168 {
		return 0, errBadWindow
	}
	return time.Duration(n) * time.Hour, nil
}

// ruleWindow is a rule's suppression window: its own value, or the
// configured default when NULL. A stored value that does not parse (it can
// only come from outside the Alert Rule Service) also uses the default.
// conceptSuppressionPattern: concept rules take whole days, 1d-30d (Task 29,
// owner decision M5; the alert-rule service validates the same grammar).
var conceptSuppressionPattern = regexp.MustCompile(`^([1-9][0-9]?)d$`)

func parseConceptSuppressionWindow(s string) (time.Duration, error) {
	m := conceptSuppressionPattern.FindStringSubmatch(s)
	if m == nil {
		return 0, errBadWindow
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < 1 || n > 30 {
		return 0, errBadWindow
	}
	return time.Duration(n) * 24 * time.Hour, nil
}

// conceptRuleWindow is ruleWindow for concept rules.
func conceptRuleWindow(stored *string, def time.Duration) time.Duration {
	if stored == nil {
		return def
	}
	if w, err := parseConceptSuppressionWindow(*stored); err == nil {
		return w
	}
	return def
}

func ruleWindow(stored *string, def time.Duration) time.Duration {
	if stored == nil {
		return def
	}
	if w, err := parseSuppressionWindow(*stored); err == nil {
		return w
	}
	return def
}

// evalState is a rule's alert_rule_evaluations row (nil = never evaluated).
type evalState struct {
	LastWindowStart     time.Time
	ConsecutiveBreaches int
}

// openAlert is a rule's open alert (status new, escalated or acknowledged).
type openAlert struct {
	ID              string
	Status          string
	Severity        string
	SuppressedUntil time.Time
	LastNotifiedAt  time.Time
	BreachCount     int
}

type outcome int

const (
	// outcomeStale: window_start <= watermark — a duplicate, republish or
	// out-of-order window. Nothing changes.
	outcomeStale outcome = iota + 1
	// outcomeNoBreach: the watermark advances and the consecutive count
	// resets; an open alert stays open (no auto-resolve, D6).
	outcomeNoBreach
	// outcomeNewAlert: breach with no open alert — insert, notify, audit.
	outcomeNewAlert
	// outcomeEvidence: breach inside the suppression window, or on an
	// acknowledged alert — evidence only, no notification, no audit.
	outcomeEvidence
	// outcomeReminder: breach at or after suppressed_until on a new or
	// escalated alert — evidence, reminder notification, audit.
	outcomeReminder
	// outcomeEscalated: a critical breach on an open warning alert, inside
	// the suppression window or not, acknowledged or not — the alert becomes
	// critical and escalated, notification, audit (Task 39A, ADR-0029).
	outcomeEscalated
)

func (o outcome) String() string {
	switch o {
	case outcomeStale:
		return "stale"
	case outcomeNoBreach:
		return "no_breach"
	case outcomeNewAlert:
		return "new_alert"
	case outcomeEvidence:
		return "evidence"
	case outcomeReminder:
		return "reminder"
	case outcomeEscalated:
		return "escalated"
	}
	return "unknown"
}

// decide is the whole lifecycle decision for one rule and one measurement.
// windowEnd is event time; the suppression boundary is inclusive.
func decide(state *evalState, open *openAlert, windowStart, windowEnd time.Time, breached bool) outcome {
	if state != nil && !windowStart.After(state.LastWindowStart) {
		return outcomeStale
	}
	if !breached {
		return outcomeNoBreach
	}
	if open == nil {
		return outcomeNewAlert
	}
	if open.Status == "acknowledged" {
		return outcomeEvidence
	}
	if !windowEnd.Before(open.SuppressedUntil) {
		return outcomeReminder
	}
	return outcomeEvidence
}

// criticalSettings are a rule's optional escalation settings (Task 39A,
// ADR-0029): nil = not set. The Alert Rule Service only stores a threshold
// further out than the rule's own.
type criticalSettings struct {
	Threshold *float64
	After     *int
}

// criticalBreach reports whether a breach is critical: the value also
// breaches the critical threshold, or it is at least the After-th breach in
// a row.
func criticalBreach(c criticalSettings, comparison string, value float64, consecutive int) bool {
	return (c.Threshold != nil && breaches(comparison, value, *c.Threshold)) ||
		(c.After != nil && consecutive >= *c.After)
}

// escalate turns the decision for a critical breach of an open warning
// alert into outcomeEscalated. A critical alert never escalates again and
// never steps back; every other decision stands.
func escalate(out outcome, open *openAlert, critical bool) outcome {
	if critical && open != nil && open.Severity == severityWarning && (out == outcomeEvidence || out == outcomeReminder) {
		return outcomeEscalated
	}
	return out
}

// nextConsecutiveDay is nextConsecutive for a concept day, which may be
// evaluated again when labels arrive late: the newest day counts once, and an
// older day does not change the count (Task 39A).
func nextConsecutiveDay(state *evalState, day time.Time, breached bool) int {
	if state == nil || day.After(state.LastWindowStart) {
		return nextConsecutive(state, breached)
	}
	if day.Before(state.LastWindowStart) {
		return state.ConsecutiveBreaches
	}
	if !breached {
		return 0
	}
	return max(state.ConsecutiveBreaches, 1)
}

// nextConsecutive is the consecutive-breach count after this measurement.
func nextConsecutive(state *evalState, breached bool) int {
	if !breached {
		return 0
	}
	if state == nil {
		return 1
	}
	return state.ConsecutiveBreaches + 1
}
