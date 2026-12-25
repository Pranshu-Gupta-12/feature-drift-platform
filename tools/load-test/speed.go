package main

const (
	goalMS   = 150 // 99 of 100 predictions are accepted faster than this (EDD §6)
	brokenMS = 1000
)

// good: the goal is met, and at most 1 in 1,000 is not accepted.
func (r result) good() bool {
	return r.P99 < goalMS && float64(r.Accepted) >= 0.999*float64(r.Sent)
}

// broken: going faster would only show the same again.
func (r result) broken() bool {
	return r.P99 > brokenMS || float64(r.Accepted) < 0.99*float64(r.Sent)
}

// ladder is a run of rising rates.
type ladder struct {
	GoalMS     float64  `json:"goal_ms"`
	WithinGoal float64  `json:"within_goal"` // the fastest rate up to which every step was good
	Top        float64  `json:"top"`         // the fastest one that did not break
	Steps      []result `json:"steps"`
}

func speed(rates []float64, at func(rate float64) result) ladder {
	l := ladder{GoalMS: goalMS}
	good := true
	for _, rate := range rates {
		r := at(rate)
		l.Steps = append(l.Steps, r)
		if r.broken() {
			break
		}
		l.Top = rate
		if good = good && r.good(); good {
			l.WithinGoal = rate
		}
	}
	return l
}
