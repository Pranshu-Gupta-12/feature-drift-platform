package main

// Task 43: the in-memory repairs of fakeRepository (handlers tests).

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/google/uuid"
)

type fakeRepairs struct {
	mu       sync.Mutex
	on       map[string]bool // tenant -> training allowed
	jobs     []*Repair
	tenants  map[string]string // job -> tenant
	files    map[string][]byte
	expired  map[string]bool
	clock    time.Time
	failWith error
}

var fakeRepairState sync.Map // *fakeRepository -> *fakeRepairs

func (f *fakeRepository) repairs() *fakeRepairs {
	s, _ := fakeRepairState.LoadOrStore(f, &fakeRepairs{on: map[string]bool{}, tenants: map[string]string{},
		files: map[string][]byte{}, expired: map[string]bool{}, clock: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)})
	return s.(*fakeRepairs)
}

// finish ends a repair as the worker would.
func (s *fakeRepairs) finish(id, status string, result string, file []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if j.ID == id {
			j.Status = status
			if result != "" {
				j.Result = json.RawMessage(result)
			}
			if file != nil {
				s.files[id] = file
			}
		}
	}
}

func (s *fakeRepairs) find(tenantID, id string) *Repair {
	for _, j := range s.jobs {
		if j.ID == id && s.tenants[id] == tenantID {
			return j
		}
	}
	return nil
}

func (f *fakeRepository) CreateRepair(ctx context.Context, tenantID, modelID, versionID string, in repairInput) (*Repair, error) {
	if !f.versionVisible(tenantID, modelID, versionID) {
		return nil, ErrNotFound
	}
	s := f.repairs()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failWith != nil {
		return nil, s.failWith
	}
	if !s.on[tenantID] {
		return nil, errTrainingOff
	}
	target, invalid, err := resolveRepair(f.versions[versionID].PerformanceSpec, in)
	if err != nil {
		return nil, err
	}
	if len(invalid) > 0 {
		return nil, &specInvalidError{errs: invalid}
	}
	waiting := 0
	for _, j := range s.jobs {
		if s.tenants[j.ID] == tenantID && j.Status == jobPending {
			waiting++
		}
	}
	if waiting >= in.MaxWaiting {
		return nil, errTooManyRepairs
	}
	s.clock = s.clock.Add(time.Second)
	j := &Repair{ID: uuid.NewString(), ModelID: modelID, ModelVersionID: versionID, From: in.From, To: in.To, Target: target.Label,
		Status: jobPending, CreatedAt: s.clock}
	if in.Costs != nil {
		j.Costs, _ = json.Marshal(in.Costs)
	}
	s.jobs, s.tenants[j.ID] = append(s.jobs, j), tenantID
	c := *j
	return &c, nil
}

func (f *fakeRepository) ListRepairs(ctx context.Context, tenantID, modelID, versionID string, limit int, after *jobCursor) ([]Repair, *jobCursor, error) {
	if !f.versionVisible(tenantID, modelID, versionID) {
		return nil, nil, ErrNotFound
	}
	s := f.repairs()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Repair
	for i := len(s.jobs) - 1; i >= 0; i-- {
		j := *s.jobs[i]
		if j.ModelVersionID != versionID || (after != nil && !j.CreatedAt.Before(after.CreatedAt)) {
			continue
		}
		if len(out) == limit {
			return out, &jobCursor{CreatedAt: out[limit-1].CreatedAt, ID: out[limit-1].ID}, nil
		}
		j.Result = nil
		out = append(out, j)
	}
	return out, nil, nil
}

func (f *fakeRepository) GetRepair(ctx context.Context, tenantID, id string) (*Repair, error) {
	s := f.repairs()
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.find(tenantID, id); j != nil {
		c := *j
		return &c, nil
	}
	return nil, ErrNotFound
}

func (f *fakeRepository) ApproveRepair(ctx context.Context, tenantID, id, candidate, versionLabel string) (*Repair, error) {
	j, err := f.undecided(tenantID, id)
	if err != nil {
		return nil, err
	}
	old := f.versions[j.ModelVersionID]
	spec, err := approvedSpec(j.Result, old.PerformanceSpec, j.Target, candidate)
	if err != nil {
		return nil, err
	}
	v, err := f.CreateModelVersion(ctx, tenantID, old.ModelID, versionLabel, old.FeatureSchema, old.PredictionSchema, spec)
	if err != nil {
		return nil, err
	}
	j.Decision, j.Chosen, j.CreatedVersionID = decisionApproved, candidate, v.ID
	return j, nil
}

func (f *fakeRepository) undecided(tenantID, id string) (*Repair, error) {
	s := f.repairs()
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.find(tenantID, id)
	switch {
	case j == nil:
		return nil, ErrNotFound
	case j.Status != jobCompleted:
		return nil, errRepairNotFinished
	case j.Decision != "":
		return nil, errRepairDecided
	}
	return j, nil
}

func (f *fakeRepository) RejectRepair(ctx context.Context, tenantID, id string) (*Repair, error) {
	j, err := f.undecided(tenantID, id)
	if err != nil {
		return nil, err
	}
	j.Decision = decisionRejected
	return j, nil
}

func (f *fakeRepository) RepairModelFile(ctx context.Context, tenantID, id string) ([]byte, error) {
	s := f.repairs()
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.find(tenantID, id)
	switch {
	case j == nil:
		return nil, ErrNotFound
	case j.Chosen != candidateNewModel:
		return nil, errRepairNoFile
	case s.expired[id]:
		return nil, errRepairFileExpired
	}
	return s.files[id], nil
}

func (f *fakeRepository) GetTrainingSetting(ctx context.Context, tenantID string) (*TrainingSetting, error) {
	s := f.repairs()
	s.mu.Lock()
	defer s.mu.Unlock()
	return &TrainingSetting{Enabled: s.on[tenantID]}, nil
}

func (f *fakeRepository) SetTrainingSetting(ctx context.Context, tenantID string, enabled bool) (*TrainingSetting, error) {
	s := f.repairs()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.on[tenantID] = enabled
	return &TrainingSetting{Enabled: enabled}, nil
}
