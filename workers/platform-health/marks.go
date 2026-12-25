package main

import (
	"sort"
	"time"
)

const (
	// markLength is how much time one mark covers: a waiting time can be up
	// to this much too long, never too short.
	markLength = 10 * time.Second
	// maxMarks bounds what is kept per owner and partition. Beyond it,
	// neighbours are joined and cover twice the time.
	maxMarks = 1000
)

// mark stands for the records of one owner that arrived close together.
type mark struct {
	first time.Time // when the first of them arrived
	last  int64     // the offset of the last of them
}

// marks remembers, for one partition, when each owner's records arrived, so
// that the age of the oldest unconfirmed one is known without reading the
// queue again. The owner is a workspace, or "" in topics without one.
type marks struct {
	of map[string][]mark
}

func newMarks() *marks { return &marks{of: map[string][]mark{}} }

// add notes one record. Offsets only grow.
func (m *marks) add(owner string, offset int64, arrived time.Time) {
	list := m.of[owner]
	if n := len(list); n > 0 && arrived.Sub(list[n-1].first) < markLength {
		list[n-1].last = offset
		return
	}
	if len(list) == maxMarks {
		half := list[:0]
		for i := 0; i < len(list); i += 2 {
			half = append(half, mark{first: list[i].first, last: list[min(i+1, len(list)-1)].last})
		}
		list = half
	}
	m.of[owner] = append(list, mark{first: arrived, last: offset})
}

// oldest gives, for every owner seen, when its oldest record at or after
// confirmed arrived; the zero time when none waits.
func (m *marks) oldest(confirmed int64) map[string]time.Time {
	out := make(map[string]time.Time, len(m.of))
	for owner, list := range m.of {
		out[owner] = time.Time{}
		if i := firstWaiting(list, confirmed); i < len(list) {
			out[owner] = list[i].first
		}
	}
	return out
}

// forget drops what every reader has confirmed. The owners stay known.
func (m *marks) forget(confirmed int64) {
	for owner, list := range m.of {
		if i := firstWaiting(list, confirmed); i > 0 {
			m.of[owner] = append([]mark(nil), list[i:]...)
		}
	}
}

func firstWaiting(list []mark, confirmed int64) int {
	return sort.Search(len(list), func(i int) bool { return list[i].last >= confirmed })
}
