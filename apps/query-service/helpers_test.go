package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

// Test UUIDs (canonical lowercase).
const (
	tenantA  = "11111111-1111-4111-8111-111111111111"
	modelA   = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	versionA = "a1a1a1a1-a1a1-4a1a-8a1a-a1a1a1a1a1a1"
)

// fixedNow is the injected clock of the handler tests.
var fixedNow = time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)

// fakeVersions records every domain call (D8: none may happen before
// authorization and validation succeed).
type fakeVersions struct {
	mu     sync.Mutex
	calls  int
	exists bool
	err    error
	args   []string
	jobs   map[string]bool
}

func (f *fakeVersions) VersionExists(_ context.Context, tenantID, modelID, versionID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.args = []string{tenantID, modelID, versionID}
	return f.exists, f.err
}

// JobExists (Task 28): f.jobs lists the visible job ids.
func (f *fakeVersions) JobExists(_ context.Context, tenantID, versionID, jobID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.jobs[jobID], f.err
}

type metricsCall struct {
	resolution          string // "" for QueryMetrics (5m)
	tenantID, versionID string
	from, to            time.Time
	features, metrics   []string
	limit               int
}

type fakeMetrics struct {
	mu    sync.Mutex
	calls []metricsCall
	rows  []metricRow
	err   error
	delay time.Duration
}

func (f *fakeMetrics) QueryMetrics(ctx context.Context, tenantID, versionID string, from, to time.Time, features, metrics []string, limit int) ([]metricRow, error) {
	f.mu.Lock()
	f.calls = append(f.calls, metricsCall{"", tenantID, versionID, from, to, features, metrics, limit})
	rows, err, delay := f.rows, f.err, f.delay
	f.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func (f *fakeMetrics) QueryRollups(ctx context.Context, tenantID, versionID, resolution string, from, to time.Time, features, metrics []string, limit int) ([]metricRow, error) {
	f.mu.Lock()
	f.calls = append(f.calls, metricsCall{resolution, tenantID, versionID, from, to, features, metrics, limit})
	rows, err := f.rows, f.err
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func (f *fakeMetrics) QueryReprocess(ctx context.Context, tenantID, versionID, jobID, resolution string, features, metrics []string, limit int) ([]metricRow, error) {
	f.mu.Lock()
	f.calls = append(f.calls, metricsCall{"reprocess:" + jobID + ":" + resolution, tenantID, versionID, time.Time{}, time.Time{}, features, metrics, limit})
	rows, err := f.rows, f.err
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func (f *fakeMetrics) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// stubAuth is an Authenticator returning a fixed principal (or failing).
type stubAuth struct{ p *authmiddleware.Principal }

func (s stubAuth) Authenticate(*http.Request) (*authmiddleware.Principal, error) {
	if s.p == nil {
		return nil, errors.New("no credentials")
	}
	return s.p, nil
}

func oidcPrincipal(role string) *authmiddleware.Principal {
	return &authmiddleware.Principal{TenantID: tenantA, Subject: "u", Role: role, AuthMethod: authMethodOIDC}
}

func keyPrincipal(scopes ...string) *authmiddleware.Principal {
	return &authmiddleware.Principal{TenantID: tenantA, Subject: "k", Scopes: scopes, AuthMethod: authMethodAPIKey}
}

type harness struct {
	versions *fakeVersions
	metrics  *fakeMetrics
	srv      *httptest.Server
}

func newHarness(t *testing.T, p *authmiddleware.Principal) *harness {
	t.Helper()
	h := &harness{versions: &fakeVersions{exists: true}, metrics: &fakeMetrics{}}
	hd := newHandlers(h.versions, h.metrics, rbacpolicy.MustLoad())
	hd.now = func() time.Time { return fixedNow }
	h.srv = httptest.NewServer(newServer(hd, stubAuth{p}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *harness) domainCalls() int {
	h.versions.mu.Lock()
	defer h.versions.mu.Unlock()
	return h.versions.calls + h.metrics.callCount()
}

func driftPath(model, version string) string {
	return "/v1/models/" + model + "/versions/" + version + "/drift"
}

func distPath(model, version, feature string) string {
	return "/v1/models/" + model + "/versions/" + version + "/features/" + feature + "/distribution"
}

var testClient = &http.Client{Timeout: 30 * time.Second}

// do sends a request; rawPath is used verbatim (including its raw query).
func do(t *testing.T, base, method, rawPath string, hdr http.Header) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(method, base+rawPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, vs := range hdr {
		req.Header[k] = vs
	}
	resp, err := testClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

// row builds a stream row of versionA.
func row(feature, metric, by string, start time.Time, value float64, n int64) metricRow {
	return metricRow{ModelVersionID: versionA, FeatureName: feature, MetricType: metric, ComputedBy: by,
		WindowStart: start, WindowEnd: start.Add(5 * time.Minute), Value: value, SampleCount: n}
}

func policyForTests() authorizer { return rbacpolicy.MustLoad() }

func newTestServer(t *testing.T, hd *handlers, p *authmiddleware.Principal) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(newServer(hd, stubAuth{p}))
	t.Cleanup(srv.Close)
	return srv
}
