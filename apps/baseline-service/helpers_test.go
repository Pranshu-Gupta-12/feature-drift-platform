package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

const (
	tenantA  = "aaaaaaaa-0000-4000-8000-00000000000a"
	tenantB  = "bbbbbbbb-0000-4000-8000-00000000000b"
	modelA   = "a0000000-0000-4000-8000-0000000000a1"
	versionA = "a0000000-0000-4000-8000-0000000000a2"
	modelB   = "b0000000-0000-4000-8000-0000000000b1"
	versionB = "b0000000-0000-4000-8000-0000000000b2"
	missing  = "99999999-9999-4999-8999-999999999999"
	pointerA = "s3://tenant-a-datasets/baselines/2026-q3/train.parquet"
)

// fakeRepo emulates RLS: rows are keyed by tenant, so a lookup under the
// wrong tenant behaves exactly like a missing row.
type fakeRepo struct {
	mu         sync.Mutex
	versions   map[string]map[string]string    // tenant → version → model
	baselines  map[string]map[string]*Baseline // tenant → baseline id → row
	calls      int
	lastTenant string
	err        error
	seq        int
	created    map[string]time.Time // baseline id → creation time (Task 32 list order)
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{
		versions: map[string]map[string]string{
			tenantA: {versionA: modelA},
			tenantB: {versionB: modelB},
		},
		baselines: map[string]map[string]*Baseline{tenantA: {}, tenantB: {}},
		created:   map[string]time.Time{},
	}
}

func (f *fakeRepo) CreateStaticBaseline(_ context.Context, tenantID, modelID, versionID, ptr string) (*Baseline, error) {
	return f.create(tenantID, modelID, versionID, Baseline{Type: "static", ReferencePointer: &ptr})
}

func (f *fakeRepo) CreateRollingBaseline(_ context.Context, tenantID, modelID, versionID string, days int) (*Baseline, error) {
	return f.create(tenantID, modelID, versionID, Baseline{Type: "rolling", RollingWindowConfig: &RollingWindowConfig{Days: days}})
}

func (f *fakeRepo) create(tenantID, modelID, versionID string, row Baseline) (*Baseline, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastTenant = tenantID
	if f.err != nil {
		return nil, f.err
	}
	if m, ok := f.versions[tenantID][versionID]; !ok || m != modelID {
		return nil, ErrNotFound
	}
	f.seq++
	b := &row
	b.ID, b.ModelVersionID = "c0000000-0000-4000-8000-00000000000"+string(rune('0'+f.seq)), versionID
	f.baselines[tenantID][b.ID] = b
	f.created[b.ID] = time.Date(2026, 12, 1, 0, 0, f.seq, 0, time.UTC)
	return b, nil
}

func (f *fakeRepo) GetBaseline(_ context.Context, tenantID, modelID, versionID, baselineID string) (*Baseline, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastTenant = tenantID
	if f.err != nil {
		return nil, f.err
	}
	b, ok := f.baselines[tenantID][baselineID]
	if !ok || b.ModelVersionID != versionID || f.versions[tenantID][versionID] != modelID {
		return nil, ErrNotFound
	}
	return b, nil
}

// ListBaselines (Task 32) emulates the repository: the version must be the
// tenant's and belong to modelID; newest first by (created, id), where a
// baseline's created time is its creation sequence number.
func (f *fakeRepo) ListBaselines(_ context.Context, tenantID, modelID, versionID string, limit int, after *baselineCursor) ([]BaselineSummary, *baselineCursor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastTenant = tenantID
	if f.err != nil {
		return nil, nil, f.err
	}
	if m, ok := f.versions[tenantID][versionID]; !ok || m != modelID {
		return nil, nil, ErrNotFound
	}
	var all []BaselineSummary
	for _, b := range f.baselines[tenantID] {
		if b.ModelVersionID != versionID {
			continue
		}
		st := b.StatsStatus
		if st == "" {
			st = "pending"
		}
		all = append(all, BaselineSummary{ID: b.ID, ModelVersionID: b.ModelVersionID, Type: b.Type, StatsStatus: st, StatsError: b.StatsError, CreatedAt: f.created[b.ID], RollingWindowConfig: b.RollingWindowConfig})
	}
	sort.Slice(all, func(i, j int) bool {
		if !all[i].CreatedAt.Equal(all[j].CreatedAt) {
			return all[i].CreatedAt.After(all[j].CreatedAt)
		}
		return all[i].ID > all[j].ID
	})
	var page []BaselineSummary
	for _, s := range all {
		if after != nil && !(s.CreatedAt.Before(after.CreatedAt) || (s.CreatedAt.Equal(after.CreatedAt) && s.ID < after.ID)) {
			continue
		}
		page = append(page, s)
	}
	var next *baselineCursor
	if len(page) > limit {
		page = page[:limit]
		next = &baselineCursor{CreatedAt: page[limit-1].CreatedAt, ID: page[limit-1].ID}
	}
	return page, next, nil
}

// stubAuth makes the REAL authmiddleware.Middleware produce the given
// principal (or fail authentication when nil).
type stubAuth struct{ p *authmiddleware.Principal }

func (s stubAuth) Authenticate(*http.Request) (*authmiddleware.Principal, error) {
	if s.p == nil {
		return nil, errors.New("no credentials")
	}
	return s.p, nil
}

func human(tenant, role string) *authmiddleware.Principal {
	return &authmiddleware.Principal{TenantID: tenant, Subject: "user-1", Role: role, AuthMethod: "oidc"}
}

// newTestServer wires the production server with the REAL embedded RBAC
// policy (packages/rbac-policy/policy.yaml).
func newTestServer(repo Repository, p *authmiddleware.Principal) http.Handler {
	return newServer(newHandlers(repo, rbacpolicy.MustLoad()), stubAuth{p: p})
}

func do(t *testing.T, h http.Handler, method, path string, body interface{}, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	var r *bytes.Reader
	switch b := body.(type) {
	case nil:
		r = bytes.NewReader(nil)
	case string:
		r = bytes.NewReader([]byte(b))
	default:
		raw, _ := json.Marshal(b)
		r = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, r)
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func createPath(model, version string) string {
	return "/v1/models/" + model + "/versions/" + version + "/baselines"
}

func getPath(model, version, id string) string {
	return createPath(model, version) + "/" + id
}

func staticBody(ptr string) map[string]interface{} {
	return map[string]interface{}{"type": "static", "reference_pointer": ptr}
}

func fieldErrors(t *testing.T, rec *httptest.ResponseRecorder) []fieldError {
	t.Helper()
	var b validationErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		t.Fatalf("not a ValidationError body: %q", rec.Body.String())
	}
	return b.Errors
}

func hasField(errs []fieldError, field, substr string) bool {
	for _, e := range errs {
		if e.Field == field && strings.Contains(e.Message, substr) {
			return true
		}
	}
	return false
}
