package main

// In-memory tenant settings and API keys for the unit tests (same rules as
// tenant_pgx.go). fakeRepo embeds *fakeTenants through newFakeRepo.

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

type fakeKey struct {
	tenant, hash string
	scopes       []string
	revokedAt    *time.Time
}

type fakeTenants struct {
	mu      sync.Mutex
	tenants map[string]*Tenant
	keys    map[string]*fakeKey
	events  []string
	now     func() time.Time
}

func newFakeTenants() *fakeTenants {
	return &fakeTenants{tenants: map[string]*Tenant{}, keys: map[string]*fakeKey{}, now: time.Now}
}

func (f *fakeTenants) tenant(id string) *Tenant {
	t, ok := f.tenants[id]
	if !ok {
		t = &Tenant{ID: id, Name: "ws-" + id[:4], Tier: "free", Region: "local", RetentionPolicy: json.RawMessage(`{}`)}
		f.tenants[id] = t
	}
	return t
}

func (f *fakeTenants) GetTenant(_ context.Context, p *authmiddleware.Principal) (*Tenant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := *f.tenant(p.TenantID)
	return &c, nil
}

func (f *fakeTenants) UpdateTenant(_ context.Context, p *authmiddleware.Principal, c TenantChange) (*Tenant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.tenant(p.TenantID)
	changed := false
	if c.Name != nil && *c.Name != t.Name {
		t.Name, changed = *c.Name, true
	}
	if c.RetentionPolicy != nil && !sameJSON(c.RetentionPolicy, t.RetentionPolicy) {
		t.RetentionPolicy, changed = c.RetentionPolicy, true
	}
	if changed {
		f.events = append(f.events, "tenant.updated")
	}
	cp := *t
	return &cp, nil
}

func (f *fakeTenants) add(p *authmiddleware.Principal, k newKey) string {
	id := fmt.Sprintf("00000000-0000-4000-8000-%012d", len(f.keys)+1)
	f.keys[id] = &fakeKey{tenant: p.TenantID, hash: k.Hash, scopes: k.Scopes}
	f.events = append(f.events, "api_key.created:"+id)
	return id
}

func (f *fakeTenants) CreateApiKey(_ context.Context, p *authmiddleware.Principal, k newKey) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.add(p, k), nil
}

func (f *fakeTenants) RotateApiKey(_ context.Context, p *authmiddleware.Principal, old string, k newKey, window time.Duration) (string, []string, time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.keys[old]
	if !ok || o.tenant != p.TenantID {
		return "", nil, time.Time{}, ErrKeyNotFound
	}
	if o.revokedAt != nil {
		return "", nil, time.Time{}, ErrKeyNotActive
	}
	k.Scopes = o.scopes
	id := f.add(p, k)
	until := f.now().Add(window)
	o.revokedAt = &until
	f.events = append(f.events, "api_key.rotated:"+old)
	return id, o.scopes, until, nil
}

func (f *fakeTenants) RevokeApiKey(_ context.Context, p *authmiddleware.Principal, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	k, ok := f.keys[id]
	if !ok || k.tenant != p.TenantID {
		return ErrKeyNotFound
	}
	now := f.now()
	if k.revokedAt != nil && !now.Before(*k.revokedAt) {
		return nil
	}
	k.revokedAt = &now
	f.events = append(f.events, "api_key.revoked:"+id)
	return nil
}
