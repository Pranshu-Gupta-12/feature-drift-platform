package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"

	"github.com/google/uuid"
)

// fakeRepository is a TEST-ONLY, in-memory Repository implementation.
// It exists so handlers_test.go can exercise validation, RBAC gating,
// and HTTP status-code mapping without a live PostgreSQL connection —
// mirroring the same fake-for-unit-tests / real-for-integration-tests
// split packages/auth-middleware/apikey_lookup.go already establishes
// (apiKeyLookup's fake vs pgxAPIKeyLookup). It deliberately does NOT
// implement RLS, SET LOCAL, or any of the transaction-local tenant
// scoping repository_pgx.go implements — those are exercised for real
// against actual PostgreSQL in repository_pgx_test.go. This fake only
// needs to be tenant-filtering-correct enough to unit-test handlers.go's
// own logic in isolation.
type fakeRepository struct {
	mu       sync.Mutex
	models   map[string]Model        // id -> Model
	versions map[string]ModelVersion // id -> ModelVersion
}

func newFakeRepository() *fakeRepository {
	return &fakeRepository{
		models:   make(map[string]Model),
		versions: make(map[string]ModelVersion),
	}
}

func (f *fakeRepository) CreateModel(ctx context.Context, tenantID, name, description, ownerTeam string) (*Model, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.models {
		if m.TenantID == tenantID && m.Name == name {
			return nil, ErrConflict
		}
	}
	m := Model{
		ID:          uuid.NewString(),
		TenantID:    tenantID,
		Name:        name,
		Description: description,
		OwnerTeam:   ownerTeam,
	}
	f.models[m.ID] = m
	return &m, nil
}

func (f *fakeRepository) ListModels(ctx context.Context, tenantID string) ([]Model, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Model, 0)
	for _, m := range f.models {
		if m.TenantID == tenantID {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *fakeRepository) GetModel(ctx context.Context, tenantID, id string) (*Model, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.models[id]
	if !ok || m.TenantID != tenantID {
		return nil, ErrNotFound
	}
	return &m, nil
}

func (f *fakeRepository) CreateModelVersion(ctx context.Context, tenantID, modelID, versionLabel string, featureSchema, predictionSchema, performanceSpec json.RawMessage) (*ModelVersion, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.models[modelID]
	if !ok || m.TenantID != tenantID {
		return nil, ErrParentNotFound
	}
	for _, v := range f.versions {
		if v.ModelID == modelID && v.VersionLabel == versionLabel {
			return nil, ErrConflict
		}
	}
	v := ModelVersion{
		ID:               uuid.NewString(),
		ModelID:          modelID,
		VersionLabel:     versionLabel,
		FeatureSchema:    featureSchema,
		PredictionSchema: predictionSchema,
		Status:           StatusActive,
		PerformanceSpec:  performanceSpec,
	}
	f.versions[v.ID] = v
	return &v, nil
}

func (f *fakeRepository) ListModelVersions(ctx context.Context, tenantID, modelID string) ([]ModelVersion, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.models[modelID]
	if !ok || m.TenantID != tenantID {
		return nil, ErrParentNotFound
	}
	out := make([]ModelVersion, 0)
	for _, v := range f.versions {
		if v.ModelID == modelID {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].VersionLabel < out[j].VersionLabel })
	return out, nil
}

func (f *fakeRepository) UpdateModelVersionStatus(ctx context.Context, tenantID, modelID, versionID, status string) (*ModelVersion, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.versions[versionID]
	if !ok || v.ModelID != modelID {
		return nil, ErrNotFound
	}
	m, ok := f.models[modelID]
	if !ok || m.TenantID != tenantID {
		return nil, ErrNotFound
	}
	v.Status = status
	f.versions[v.ID] = v
	return &v, nil
}

func (f *fakeRepository) SetModelVersionPerformanceSpec(ctx context.Context, tenantID, modelID, versionID string, spec json.RawMessage) (*ModelVersion, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.versions[versionID]
	if !ok || v.ModelID != modelID {
		return nil, ErrNotFound
	}
	m, ok := f.models[modelID]
	if !ok || m.TenantID != tenantID {
		return nil, ErrNotFound
	}
	if isJSONNull(spec) {
		v.PerformanceSpec = nil
	} else {
		norm, errs := normalizePerformanceSpec(spec, v.PredictionSchema, "performance_spec")
		if len(errs) > 0 {
			return nil, &specInvalidError{errs: errs}
		}
		v.PerformanceSpec = norm
	}
	f.versions[v.ID] = v
	return &v, nil
}

// fakeAuthorizer is a TEST-ONLY authorizer with a simple allow-list,
// so handlers_test.go can test RBAC-denied paths without depending on
// packages/rbac-policy's real policy.yaml content (that content is
// tested independently in packages/rbac-policy/policy_test.go).
type fakeAuthorizer struct {
	allow map[string]bool // "role/resource/action" -> allowed
}

func newFakeAuthorizer() *fakeAuthorizer {
	return &fakeAuthorizer{allow: make(map[string]bool)}
}

func (f *fakeAuthorizer) permit(role, resource, action string) {
	f.allow[fmt.Sprintf("%s/%s/%s", role, resource, action)] = true
}

func (f *fakeAuthorizer) Authorize(role, resource, action string) bool {
	return f.allow[fmt.Sprintf("%s/%s/%s", role, resource, action)]
}
