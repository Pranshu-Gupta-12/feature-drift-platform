package main

// Task 28: the in-memory reprocess jobs of fakeRepository (handlers tests).
// Baselines are seeded with seedBaseline; jobs keep insertion order.

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
)

type fakeBaseline struct {
	tenantID, versionID string
	ready, rolling      bool
}

type fakeJob struct {
	tenantID string
	job      ReprocessJob
}

type fakeReprocess struct {
	mu        sync.Mutex
	baselines map[string]fakeBaseline
	jobs      []*fakeJob
	clock     time.Time
}

var fakeReprocessState = map[*fakeRepository]*fakeReprocess{}
var fakeReprocessMu sync.Mutex

func (f *fakeRepository) reprocess() *fakeReprocess {
	fakeReprocessMu.Lock()
	defer fakeReprocessMu.Unlock()
	s, ok := fakeReprocessState[f]
	if !ok {
		s = &fakeReprocess{baselines: map[string]fakeBaseline{}, clock: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
		fakeReprocessState[f] = s
	}
	return s
}

func (f *fakeRepository) seedBaseline(tenantID, versionID string, ready bool) string {
	s := f.reprocess()
	s.mu.Lock()
	defer s.mu.Unlock()
	id := uuid.NewString()
	s.baselines[id] = fakeBaseline{tenantID: tenantID, versionID: versionID, ready: ready}
	return id
}

func (f *fakeRepository) setJobStatus(jobID, status string) {
	s := f.reprocess()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if j.job.ID == jobID {
			j.job.Status = status
		}
	}
}

func (f *fakeRepository) versionVisible(tenantID, modelID, versionID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.versions[versionID]
	if !ok || v.ModelID != modelID {
		return false
	}
	m, ok := f.models[modelID]
	return ok && m.TenantID == tenantID
}

func (f *fakeRepository) CreateReprocessJob(ctx context.Context, tenantID, modelID, versionID string, in reprocessInput) (*ReprocessJob, error) {
	if !f.versionVisible(tenantID, modelID, versionID) {
		return nil, ErrNotFound
	}
	s := f.reprocess()
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.baselines[in.BaselineID]
	if !ok || b.tenantID != tenantID || b.versionID != versionID {
		return nil, errBaselineNotFound
	}
	if b.rolling {
		return nil, errBaselineRolling
	}
	if !b.ready {
		return nil, errBaselineNotReady
	}
	waiting := 0
	for _, j := range s.jobs {
		if j.tenantID == tenantID && j.job.Status == jobPending {
			waiting++
		}
	}
	if waiting >= in.MaxWaiting {
		return nil, errTooManyWaiting
	}
	s.clock = s.clock.Add(time.Second)
	j := ReprocessJob{ID: uuid.NewString(), ModelVersionID: versionID, BaselineID: in.BaselineID, From: in.From, To: in.To,
		DetectorVersion: in.DetectorVersion, Status: jobPending, DaysTotal: in.Days, CreatedAt: s.clock}
	s.jobs = append(s.jobs, &fakeJob{tenantID: tenantID, job: j})
	return &j, nil
}

func (f *fakeRepository) ListReprocessJobs(ctx context.Context, tenantID, modelID, versionID string, limit int, after *jobCursor) ([]ReprocessJob, *jobCursor, error) {
	if !f.versionVisible(tenantID, modelID, versionID) {
		return nil, nil, ErrNotFound
	}
	s := f.reprocess()
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []ReprocessJob
	for _, j := range s.jobs {
		if j.tenantID == tenantID && j.job.ModelVersionID == versionID {
			all = append(all, j.job)
		}
	}
	sort.Slice(all, func(a, b int) bool {
		if !all[a].CreatedAt.Equal(all[b].CreatedAt) {
			return all[a].CreatedAt.After(all[b].CreatedAt)
		}
		return all[a].ID > all[b].ID
	})
	var page []ReprocessJob
	for _, j := range all {
		if after != nil && !(j.CreatedAt.Before(after.CreatedAt) || (j.CreatedAt.Equal(after.CreatedAt) && j.ID < after.ID)) {
			continue
		}
		page = append(page, j)
	}
	if len(page) > limit {
		page = page[:limit]
		return page, &jobCursor{CreatedAt: page[limit-1].CreatedAt, ID: page[limit-1].ID}, nil
	}
	return page, nil, nil
}

func (f *fakeRepository) GetReprocessJob(ctx context.Context, tenantID, jobID string) (*ReprocessJob, error) {
	s := f.reprocess()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if j.job.ID == jobID && j.tenantID == tenantID {
			out := j.job
			return &out, nil
		}
	}
	return nil, ErrNotFound
}

func (f *fakeRepository) CancelReprocessJob(ctx context.Context, tenantID, jobID string) (*ReprocessJob, error) {
	s := f.reprocess()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if j.job.ID != jobID || j.tenantID != tenantID {
			continue
		}
		switch j.job.Status {
		case jobPending:
			j.job.Status, j.job.CancelRequested = jobCancelled, true
		case jobRunning:
			j.job.CancelRequested = true
		default:
			return nil, errJobFinished
		}
		out := j.job
		return &out, nil
	}
	return nil, ErrNotFound
}
